package api

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yldm-tech/ci-status/internal/metrics"
	"github.com/yldm-tech/ci-status/internal/model"
)

type observatoryReadouts struct {
	RunsPerDay         float64 `json:"runs_per_day"`
	HoursPerDay        float64 `json:"hours_per_day"`
	AverageConcurrency float64 `json:"average_concurrency"`
	PeakConcurrency    int     `json:"peak_concurrency"`
}

type observatoryEntry struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Name           string   `json:"name"`
	Project        string   `json:"project"`
	Sub            string   `json:"sub"`
	RunsPerDay     float64  `json:"runs_per_day"`
	HoursPerDay    float64  `json:"hours_per_day"`
	AverageMinutes *float64 `json:"average_minutes"`
	SuccessRate    *float64 `json:"success_rate"`
	ShareHours     float64  `json:"share_hours"`
	ShareRuns      *float64 `json:"share_runs"`

	// agg is the aggregation behind a repo or flow entry; it is not serialized.
	agg *aggregation
}

type laneRun struct {
	Start      float64 `json:"start"`
	Duration   float64 `json:"duration"`
	Conclusion string  `json:"conclusion"`
}

type observatoryLane struct {
	Name        string    `json:"name"`
	Project     string    `json:"project"`
	RunsPerDay  float64   `json:"runs_per_day"`
	HoursPerDay float64   `json:"hours_per_day"`
	Fail        bool      `json:"fail"`
	Runs        []laneRun `json:"runs"`
}

type observatoryPulse struct {
	Points []float64         `json:"points"`
	Max    float64           `json:"max"`
	Lanes  []observatoryLane `json:"lanes"`
}

type observatoryFinding struct {
	Severity        string `json:"severity"`
	Title           string `json:"title"`
	Body            string `json:"body"`
	Evidence        string `json:"evidence"`
	EvidenceCaption string `json:"evidence_caption"`
	Check           string `json:"check"`
	Target          string `json:"target"`
}

type observatoryLever struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Project        string  `json:"project"`
	RunsPerDay     float64 `json:"runs_per_day"`
	AverageMinutes float64 `json:"average_minutes"`
	HoursPerDay    float64 `json:"hours_per_day"`
}

type observatoryWhatIf struct {
	TotalHoursPerDay float64            `json:"total_hours_per_day"`
	Levers           []observatoryLever `json:"levers"`
}

type observatory struct {
	WindowDays  int                           `json:"window_days"`
	From        time.Time                     `json:"from"`
	To          time.Time                     `json:"to"`
	Org         string                        `json:"org"`
	ReposTotal  int                           `json:"repos_total"`
	ReposActive int                           `json:"repos_active"`
	Readouts    observatoryReadouts           `json:"readouts"`
	Pulse       observatoryPulse              `json:"pulse"`
	Anatomy     map[string][]observatoryEntry `json:"anatomy"`
	Findings    []observatoryFinding          `json:"findings"`
	WhatIf      observatoryWhatIf             `json:"what_if"`
	Ledger      []observatoryEntry            `json:"ledger"`
	Game        observatoryGame               `json:"game"`
	Notes       string                        `json:"notes"`
}

type aggregation struct {
	projectID  int64
	fullName   string
	project    string
	workflowID int64
	workflow   string
	// namedAt is the creation time of the run the workflow name was taken from; the newest run names a renamed workflow.
	namedAt   time.Time
	runs      int
	seconds   int64
	success   int
	failure   int
	cancelled int
	other     int
}

// maxLaneRuns caps the runs drawn per pulse lane.
const maxLaneRuns = 60

// minPeakFinding is the smallest peak concurrency worth a peak-to-average finding.
const minPeakFinding = 3

// minShareOverEven is how many times its even share of the time a group of workflows must hold before a concentration finding fires.
const minShareOverEven = 1.5

func (s *Server) handleObservatory(w http.ResponseWriter, r *http.Request) {
	days := queryInt(r, "days", 7, 1, 30)
	now := s.now()
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	rows, err := s.st.ListMetricRows(r.Context(), nil, since)
	if err != nil {
		s.serverError(w, "observatory metric rows", err)
		return
	}
	jobs, err := s.st.JobPlatformRows(r.Context(), since)
	if err != nil {
		s.serverError(w, "observatory jobs", err)
		return
	}
	projects, err := s.st.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, "observatory projects", err)
		return
	}
	// The game's feed follows completion, so a re-run of an old run that finishes now is in it; the org is applied before the limit, and every repository card gets its own latest runs.
	recent, err := s.st.ListLatestCompletedRuns(r.Context(), observatoryOrg(s.org, projects), 1200, gameRepoEvents)
	if err != nil {
		s.serverError(w, "observatory recent runs", err)
		return
	}
	all, err := s.st.ListAllMetricRows(r.Context())
	if err != nil {
		s.serverError(w, "observatory all metric rows", err)
		return
	}
	active, err := s.st.ListActiveRuns(r.Context(), now.Add(-gameActiveWindow))
	if err != nil {
		s.serverError(w, "observatory active runs", err)
		return
	}
	response := buildObservatory(now, days, s.org, projects, rows, jobs, recent, all, active)
	writeJSON(w, http.StatusOK, response)
}

// buildObservatory aggregates rows created inside the window; the 24h pulse and peak come from all rows, since a re-run keeps its run's creation time but runs again now. Only the projects of the observatory's org count.
func buildObservatory(now time.Time, days int, org string, projects []model.Project, rows []model.MetricRow,
	jobs []model.JobPlatformRow, recent []model.RunRow, all []model.MetricRow,
	activeRuns []model.RunRow) observatory {
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	org = observatoryOrg(org, projects)
	projects, rows, jobs, recent, all, activeRuns = scopeToOrg(org, projects, rows, jobs, recent, all, activeRuns)
	activeRuns = runningRuns(activeRuns, projects)
	windowRows := make([]model.MetricRow, 0, len(rows))
	for _, row := range rows {
		if !row.CreatedAt.Before(since) {
			windowRows = append(windowRows, row)
		}
	}

	repoAggs := map[int64]*aggregation{}
	flowAggs := map[string]*aggregation{}
	active := map[int64]bool{}
	var totalSeconds int64
	totalRuns := 0
	for _, row := range windowRows {
		if row.Status != "completed" {
			continue
		}
		active[row.ProjectID] = true
		totalRuns++
		if row.DurationSec > 0 {
			totalSeconds += row.DurationSec
		}
		project := projectsByID(projects, row.ProjectID)
		fullName, short := project.FullName, shortRepo(project.FullName)
		repo := repoAggs[row.ProjectID]
		if repo == nil {
			repo = &aggregation{projectID: row.ProjectID, fullName: fullName, project: short}
			repoAggs[row.ProjectID] = repo
		}
		flowKey := fmt.Sprintf("%d/%d", row.ProjectID, row.WorkflowID)
		flow := flowAggs[flowKey]
		if flow == nil {
			flow = &aggregation{projectID: row.ProjectID, fullName: fullName, project: short,
				workflowID: row.WorkflowID, workflow: row.Workflow, namedAt: row.CreatedAt}
			flowAggs[flowKey] = flow
		}
		if row.CreatedAt.After(flow.namedAt) {
			flow.workflow, flow.namedAt = row.Workflow, row.CreatedAt
		}
		for _, agg := range []*aggregation{repo, flow} {
			agg.runs++
			if row.DurationSec > 0 {
				agg.seconds += row.DurationSec
			}
			switch {
			case metrics.IsSuccess(row.Conclusion):
				agg.success++
			case metrics.IsFailure(row.Conclusion):
				agg.failure++
			case row.Conclusion == "cancelled":
				agg.cancelled++
			default:
				agg.other++
			}
		}
	}

	totalHours := float64(totalSeconds) / 3600
	hoursPerDay := totalHours / float64(days)
	pulseRows := runningRows(all, projects)
	pulse, average24 := buildPulse(pulseRows, flowAggs, now, days)
	peak24 := peakConcurrency(pulseRows, now.Add(-24*time.Hour), now)

	repos := make([]observatoryEntry, 0, len(repoAggs))
	for _, agg := range repoAggs {
		repos = append(repos, entryFromAgg(agg, days, totalHours, totalRuns))
	}
	flows := make([]observatoryEntry, 0, len(flowAggs))
	for _, agg := range flowAggs {
		flows = append(flows, entryFromAgg(agg, days, totalHours, totalRuns))
	}
	sortEntries(repos)
	sortEntries(flows)

	platforms := platformEntries(jobs, days)
	ledger := append(append(append([]observatoryEntry{}, repos...), flows...), platforms...)
	sortEntries(ledger)

	whatIf := buildWhatIf(flows, hoursPerDay)
	findings := buildFindings(repos, flowAggs, flows, windowRows, now, days, peak24, average24)

	return observatory{
		WindowDays:  days,
		From:        since.UTC(),
		To:          now.UTC(),
		Org:         org,
		ReposTotal:  len(projects),
		ReposActive: len(active),
		Readouts: observatoryReadouts{
			RunsPerDay:         float64(totalRuns) / float64(days),
			HoursPerDay:        hoursPerDay,
			AverageConcurrency: average24,
			PeakConcurrency:    peak24,
		},
		Pulse:    pulse,
		Anatomy:  map[string][]observatoryEntry{"repos": repos, "flows": flows},
		Findings: findings,
		WhatIf:   whatIf,
		Ledger:   ledger,
		Game:     buildGame(now, days, org, projects, all, activeRuns, recent),
		Notes: "窗口内 run 时长来自已同步的 GitHub Actions 运行；" +
			"job 平台占比由 job 名称与 runner 名称推断，未标注平台的 job 归入 Linux；" +
			"TA 与排序基于已完成 run。已读取 job 的 run 时长从首个 job 开始计、不含排队，其余 run 从 run 开始计、含排队；artifact 存储与日志流量未计入。",
	}
}

// observatoryOrg returns the configured org, or the first project's org when none is configured.
func observatoryOrg(org string, projects []model.Project) string {
	if org == "" && len(projects) > 0 {
		return projects[0].OrgLogin
	}
	return org
}

// scopeToOrg keeps the projects of org, compared in any letter case, and the rows, jobs and runs of those projects.
func scopeToOrg(org string, projects []model.Project, rows []model.MetricRow, jobs []model.JobPlatformRow,
	recent []model.RunRow, all []model.MetricRow, activeRuns []model.RunRow) ([]model.Project, []model.MetricRow,
	[]model.JobPlatformRow, []model.RunRow, []model.MetricRow, []model.RunRow) {
	keep := map[int64]bool{}
	scoped := make([]model.Project, 0, len(projects))
	for _, project := range projects {
		if strings.EqualFold(project.OrgLogin, org) {
			keep[project.ID] = true
			scoped = append(scoped, project)
		}
	}
	metricRows := func(in []model.MetricRow) []model.MetricRow {
		out := make([]model.MetricRow, 0, len(in))
		for _, row := range in {
			if keep[row.ProjectID] {
				out = append(out, row)
			}
		}
		return out
	}
	runRows := func(in []model.RunRow) []model.RunRow {
		out := make([]model.RunRow, 0, len(in))
		for _, run := range in {
			if keep[run.ProjectID] {
				out = append(out, run)
			}
		}
		return out
	}
	scopedJobs := make([]model.JobPlatformRow, 0, len(jobs))
	for _, job := range jobs {
		if keep[job.ProjectID] {
			scopedJobs = append(scopedJobs, job)
		}
	}
	return scoped, metricRows(rows), scopedJobs, runRows(recent), metricRows(all), runRows(activeRuns)
}

// runningRows drops the unfinished rows of archived and disabled projects: those projects are no longer synced, so their rows never finish.
func runningRows(rows []model.MetricRow, projects []model.Project) []model.MetricRow {
	stale := map[int64]bool{}
	for _, project := range projects {
		if project.Archived || !project.Enabled {
			stale[project.ID] = true
		}
	}
	out := make([]model.MetricRow, 0, len(rows))
	for _, row := range rows {
		if row.Status != "completed" && stale[row.ProjectID] {
			continue
		}
		out = append(out, row)
	}
	return out
}

// runningRuns drops the runs in progress of archived and disabled projects, which are no longer synced and so never finish; the game then agrees with the pulse and peak.
func runningRuns(runs []model.RunRow, projects []model.Project) []model.RunRow {
	stale := map[int64]bool{}
	for _, project := range projects {
		if project.Archived || !project.Enabled {
			stale[project.ID] = true
		}
	}
	out := make([]model.RunRow, 0, len(runs))
	for _, run := range runs {
		if !stale[run.ProjectID] {
			out = append(out, run)
		}
	}
	return out
}

// flowLabel names a workflow together with its repository, since workflow names repeat across repositories.
func flowLabel(flow observatoryEntry) string {
	return flow.Project + " · " + flow.Name
}

func entryFromAgg(agg *aggregation, days int, totalHours float64, totalRuns int) observatoryEntry {
	hours := float64(agg.seconds) / 3600 / float64(days)
	var avg *float64
	if agg.runs > 0 {
		value := float64(agg.seconds) / float64(agg.runs) / 60
		avg = &value
	}
	var rate *float64
	if denom := agg.success + agg.failure; denom > 0 {
		value := float64(agg.success) / float64(denom)
		rate = &value
	}
	shareHours := 0.0
	if totalHours > 0 {
		shareHours = hours / (totalHours / float64(days)) * 100
	}
	shareRuns := 0.0
	if totalRuns > 0 {
		shareRuns = float64(agg.runs) / float64(totalRuns) * 100
	}
	// A workflow's ID is built from GitHub's workflow id, so it stays the same when the workflow is renamed and differs between workflows sharing a name.
	kind, id, name := "flow", "flow:"+agg.fullName+"/"+strconv.FormatInt(agg.workflowID, 10), agg.workflow
	if agg.workflow == "" {
		kind, id, name = "repo", "repo:"+agg.fullName, agg.project
	}
	return observatoryEntry{
		ID: id, Kind: kind, Name: name, Project: agg.project,
		RunsPerDay: float64(agg.runs) / float64(days), HoursPerDay: hours,
		AverageMinutes: avg, SuccessRate: rate, ShareHours: shareHours, ShareRuns: &shareRuns, agg: agg,
	}
}

// platformEntries splits sampled job time by platform; shares are of the sampled job time, not of all run time.
func platformEntries(jobs []model.JobPlatformRow, days int) []observatoryEntry {
	hours := map[string]float64{}
	totalHours := 0.0
	for _, job := range jobs {
		value := float64(job.DurationSec) / 3600
		hours[platformOf(job.Name, job.RunnerName)] += value
		totalHours += value
	}
	entries := make([]observatoryEntry, 0, len(hours))
	for name, value := range hours {
		hoursPerDay := value / float64(days)
		share := 0.0
		if totalHours > 0 {
			share = value / totalHours * 100
		}
		entries = append(entries, observatoryEntry{
			ID: "plat:" + name, Kind: "plat", Name: name, Sub: "抽样 job 时长",
			HoursPerDay: hoursPerDay, ShareHours: share,
		})
	}
	sortEntries(entries)
	return entries
}

func platformOf(name, runner string) string {
	text := strings.ToLower(name + " " + runner)
	switch {
	case strings.Contains(text, "intel"):
		return "Intel macOS"
	case strings.Contains(text, "macos"), strings.Contains(text, "apple"),
		strings.Contains(text, "ios"), strings.Contains(text, "xcode"),
		strings.Contains(text, "iphone"), strings.Contains(text, "ipad"):
		return "macOS"
	case strings.Contains(text, "windows"):
		return "Windows"
	case strings.Contains(text, "android"):
		return "Android"
	case strings.Contains(text, "linux"), strings.Contains(text, "ubuntu"),
		strings.Contains(text, "gtk"), strings.Contains(text, "gstreamer"),
		strings.Contains(text, "wayland"):
		return "Linux"
	default:
		// Generic job names carry no OS token; most of them run on ubuntu.
		return "Linux"
	}
}

func sortEntries(entries []observatoryEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].HoursPerDay != entries[j].HoursPerDay {
			return entries[i].HoursPerDay > entries[j].HoursPerDay
		}
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].ID < entries[j].ID
	})
}

func projectsByID(projects []model.Project, id int64) model.Project {
	for _, project := range projects {
		if project.ID == id {
			return project
		}
	}
	return model.Project{}
}

func shortRepo(fullName string) string {
	if index := strings.LastIndex(fullName, "/"); index >= 0 {
		return fullName[index+1:]
	}
	return fullName
}

// runSpan returns when a run occupied runners: completed runs end at completion, in-progress runs are still running at now.
func runSpan(row model.MetricRow, now time.Time) (time.Time, time.Time, bool) {
	if row.StartedAt == nil {
		return time.Time{}, time.Time{}, false
	}
	switch {
	case row.Status == "completed" && row.CompletedAt != nil:
		return *row.StartedAt, *row.CompletedAt, true
	case row.Status == "in_progress":
		return *row.StartedAt, now, true
	}
	return time.Time{}, time.Time{}, false
}

func peakConcurrency(rows []model.MetricRow, since, until time.Time) int {
	type event struct {
		at    time.Time
		delta int
	}
	var events []event
	for _, row := range rows {
		start, end, ok := runSpan(row, until)
		if !ok {
			continue
		}
		if start.Before(since) {
			start = since
		}
		if end.After(until) {
			end = until
		}
		if !end.After(start) {
			continue
		}
		events = append(events, event{start, 1}, event{end, -1})
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].at.Equal(events[j].at) {
			return events[i].delta < events[j].delta
		}
		return events[i].at.Before(events[j].at)
	})
	active, peak := 0, 0
	for _, event := range events {
		active += event.delta
		if active > peak {
			peak = active
		}
	}
	return peak
}

// buildPulse returns the 24h pulse and the unrounded average concurrency over those 24 hours.
func buildPulse(rows []model.MetricRow, flowAggs map[string]*aggregation, now time.Time, days int) (observatoryPulse, float64) {
	const buckets = 144
	start := now.Add(-24 * time.Hour)
	bucketSeconds := 24 * 3600.0 / buckets
	active := make([]float64, buckets)
	for _, row := range rows {
		s, e, ok := runSpan(row, now)
		if !ok {
			continue
		}
		if s.Before(start) {
			s = start
		}
		if e.After(now) {
			e = now
		}
		if !e.After(s) {
			continue
		}
		for t := s; t.Before(e); {
			index := int(t.Sub(start).Seconds() / bucketSeconds)
			if index < 0 {
				index = 0
			}
			if index >= buckets {
				break
			}
			bucketEnd := start.Add(time.Duration(float64(index+1) * bucketSeconds * float64(time.Second)))
			segmentEnd := e
			if bucketEnd.Before(segmentEnd) {
				segmentEnd = bucketEnd
			}
			active[index] += segmentEnd.Sub(t).Seconds()
			t = segmentEnd
		}
	}
	points := make([]float64, buckets)
	maxPoint := 0.0
	activeSeconds := 0.0
	for i := range active {
		activeSeconds += active[i]
		points[i] = math.Round(active[i]/bucketSeconds*10) / 10
		if points[i] > maxPoint {
			maxPoint = points[i]
		}
	}

	flowList := make([]*aggregation, 0, len(flowAggs))
	for _, agg := range flowAggs {
		flowList = append(flowList, agg)
	}
	sort.Slice(flowList, func(i, j int) bool {
		if flowList[i].seconds != flowList[j].seconds {
			return flowList[i].seconds > flowList[j].seconds
		}
		if flowList[i].projectID != flowList[j].projectID {
			return flowList[i].projectID < flowList[j].projectID
		}
		return flowList[i].workflowID < flowList[j].workflowID
	})
	lanes := make([]observatoryLane, 0, 4)
	for _, agg := range flowList {
		if len(lanes) >= 4 {
			break
		}
		var runs []laneRun
		for _, row := range rows {
			if row.ProjectID != agg.projectID || row.WorkflowID != agg.workflowID ||
				row.Status != "completed" || row.StartedAt == nil || row.CompletedAt == nil {
				continue
			}
			if row.StartedAt.Before(start) || row.StartedAt.After(now) {
				continue
			}
			duration := row.CompletedAt.Sub(*row.StartedAt).Seconds()
			if duration <= 0 {
				continue
			}
			runs = append(runs, laneRun{
				Start:      row.StartedAt.Sub(start).Seconds() / (24 * 3600),
				Duration:   duration / (24 * 3600),
				Conclusion: row.Conclusion,
			})
		}
		// Rows come in creation order, which puts re-runs of older runs ahead of runs created today, so order by start time before sampling.
		sort.SliceStable(runs, func(i, j int) bool { return runs[i].Start < runs[j].Start })
		if len(runs) > maxLaneRuns {
			// Spread the samples from the oldest to the newest run so the lane covers the whole day.
			sampled := make([]laneRun, maxLaneRuns)
			for i := range sampled {
				sampled[i] = runs[i*(len(runs)-1)/(maxLaneRuns-1)]
			}
			runs = sampled
		}
		lanes = append(lanes, observatoryLane{
			Name: agg.workflow, Project: agg.project,
			RunsPerDay: float64(agg.runs) / float64(days), HoursPerDay: float64(agg.seconds) / 3600 / float64(days),
			Fail: agg.success == 0 && agg.failure > 0, Runs: runs,
		})
	}
	return observatoryPulse{Points: points, Max: maxPoint, Lanes: lanes}, activeSeconds / (24 * 3600)
}

func buildWhatIf(flows []observatoryEntry, hoursPerDay float64) observatoryWhatIf {
	levers := make([]observatoryLever, 0, 3)
	for _, flow := range flows {
		if len(levers) >= 3 || flow.HoursPerDay <= 0 {
			continue
		}
		avg := 0.0
		if flow.AverageMinutes != nil {
			avg = *flow.AverageMinutes
		}
		levers = append(levers, observatoryLever{
			ID: flow.ID, Name: flow.Name, Project: flow.Project,
			RunsPerDay: flow.RunsPerDay, AverageMinutes: avg, HoursPerDay: flow.HoursPerDay,
		})
	}
	return observatoryWhatIf{TotalHoursPerDay: hoursPerDay, Levers: levers}
}

func buildFindings(repos []observatoryEntry, flowAggs map[string]*aggregation,
	flows []observatoryEntry, rows []model.MetricRow, now time.Time, days int,
	peak int, average float64) []observatoryFinding {
	var findings []observatoryFinding
	totalSeconds := int64(0)
	for _, agg := range flowAggs {
		totalSeconds += agg.seconds
	}
	topShare := 0.0
	if totalSeconds > 0 && len(flows) > 0 {
		topShare = flows[0].HoursPerDay / (float64(totalSeconds) / 3600 / float64(days)) * 100
	}
	// The largest of n workflows always holds at least 1/n of the time, so the share must stand out from an even split.
	if len(flows) > 0 && topShare >= 20 && topShare >= minShareOverEven*100/float64(len(flows)) {
		flow := flows[0]
		findings = append(findings, observatoryFinding{
			Severity: "high",
			Title:    fmt.Sprintf("%s 一项占全组织约 %.0f%% 的时长", flowLabel(flow), topShare),
			Body: fmt.Sprintf("每天约 %.0f 次、%.1f 小时。它的触发策略决定总账。",
				flow.RunsPerDay, flow.HoursPerDay),
			Evidence: fmt.Sprintf("%.1f h", flow.HoursPerDay), EvidenceCaption: "/ 天",
			Check: "→ 查触发条件与增量扫描配置", Target: flow.ID,
		})
	}

	for _, flow := range flows {
		agg := flow.agg
		if agg.success == 0 && agg.failure > 0 && agg.runs >= 3 {
			findings = append(findings, observatoryFinding{
				Severity: "crit",
				Title:    fmt.Sprintf("%s 在窗口内从未成功", flowLabel(flow)),
				Body: fmt.Sprintf("%s：%d 次失败、%d 次取消、0 次成功。",
					agg.project, agg.failure, agg.cancelled),
				Evidence: fmt.Sprintf("0 / %d", agg.failure), EvidenceCaption: "成功 / 失败",
				Check: "→ 先查失败原因：配置、权限还是代码", Target: flow.ID,
			})
			break
		}
	}

	// The top three of n workflows always hold at least 3/n of the time, so with few workflows concentration says nothing unless it stands out from an even split.
	if len(flows) > 3 {
		sum := flows[0].HoursPerDay + flows[1].HoursPerDay + flows[2].HoursPerDay
		total := float64(totalSeconds) / 3600 / float64(days)
		if total > 0 {
			share := sum / total * 100
			if share >= 60 && share >= minShareOverEven*300/float64(len(flows)) {
				findings = append(findings, observatoryFinding{
					Severity: "high",
					Title:    fmt.Sprintf("前三项工作流占 %.0f%% 的时长", share),
					Body:     "优化杠杆集中在少数 workflow；其余合计只是零头。",
					Evidence: fmt.Sprintf("%.0f%%", share), EvidenceCaption: "集中度",
					Check: "→ 审计资源优先投这三项", Target: flows[0].ID,
				})
			}
		}
	}

	// Duration regression for the busiest flows: last two days against earlier.
	type dayAgg struct {
		seconds int64
		runs    int
	}
	perFlowDays := map[string]map[string]dayAgg{}
	for _, row := range rows {
		if row.Status != "completed" || row.DurationSec <= 0 {
			continue
		}
		if !metrics.IsSuccess(row.Conclusion) && !metrics.IsFailure(row.Conclusion) {
			continue
		}
		key := fmt.Sprintf("%d/%d", row.ProjectID, row.WorkflowID)
		if perFlowDays[key] == nil {
			perFlowDays[key] = map[string]dayAgg{}
		}
		date := row.CreatedAt.UTC().Format("2006-01-02")
		value := perFlowDays[key][date]
		value.seconds += row.DurationSec
		value.runs++
		perFlowDays[key][date] = value
	}
	for _, flow := range flows {
		if len(findings) >= 5 || flow.HoursPerDay <= 0 {
			continue
		}
		daysMap := perFlowDays[fmt.Sprintf("%d/%d", flow.agg.projectID, flow.agg.workflowID)]
		recentSeconds, recentRuns, earlySeconds, earlyRuns := int64(0), 0, int64(0), 0
		today := now.UTC()
		for date, value := range daysMap {
			parsed, err := time.Parse("2006-01-02", date)
			if err != nil {
				continue
			}
			if today.Sub(parsed) <= 48*time.Hour {
				recentSeconds += value.seconds
				recentRuns += value.runs
			} else {
				earlySeconds += value.seconds
				earlyRuns += value.runs
			}
		}
		if recentRuns >= 3 && earlyRuns >= 3 && earlySeconds > 0 {
			recentAvg := float64(recentSeconds) / float64(recentRuns)
			earlyAvg := float64(earlySeconds) / float64(earlyRuns)
			change := (recentAvg - earlyAvg) / earlyAvg * 100
			if change >= 15 {
				findings = append(findings, observatoryFinding{
					Severity: "med",
					Title:    fmt.Sprintf("%s 近两天单次时长上升 %.0f%%", flowLabel(flow), change),
					Body: fmt.Sprintf("近期平均 %.0f 分钟，之前 %.0f 分钟；检查缓存与运行环境变化。",
						recentAvg/60, earlyAvg/60),
					Evidence: fmt.Sprintf("+%.0f%%", change), EvidenceCaption: "单次时长",
					Check: "→ 查缓存命中率与 runner 变化", Target: flow.ID,
				})
			}
		}
	}

	if average > 0 && peak >= minPeakFinding && float64(peak)/average >= 2.5 && len(repos) > 0 {
		findings = append(findings, observatoryFinding{
			Severity: "med",
			Title:    "峰值并发显著高于平均",
			Body: fmt.Sprintf("平均并发约 %.1f，峰值 %d（%.1f 倍）。按均值估容量会在高峰排队。",
				average, peak, float64(peak)/average),
			Evidence: fmt.Sprintf("%d", peak), EvidenceCaption: "峰值并发",
			Check: "→ 查峰值时刻的触发来源是否扎堆", Target: repos[0].ID,
		})
	}

	for _, flow := range flows {
		agg := flow.agg
		if agg.runs >= 10 && float64(agg.cancelled)/float64(agg.runs) >= 0.4 {
			findings = append(findings, observatoryFinding{
				Severity:        "low",
				Title:           fmt.Sprintf("%s 的取消比例较高", flowLabel(flow)),
				Body:            fmt.Sprintf("%d 次运行中 %d 次被取消；检查并发组与重复触发。", agg.runs, agg.cancelled),
				Evidence:        fmt.Sprintf("%.0f%%", float64(agg.cancelled)/float64(agg.runs)*100),
				EvidenceCaption: "取消占比",
				Check:           "→ 查 concurrency 设置与触发频率",
				Target:          flow.ID,
			})
			break
		}
	}

	order := map[string]int{"crit": 0, "high": 1, "med": 2, "low": 3}
	sort.SliceStable(findings, func(i, j int) bool { return order[findings[i].Severity] < order[findings[j].Severity] })
	if len(findings) > 6 {
		findings = findings[:6]
	}
	return findings
}
