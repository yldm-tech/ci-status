package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yldm-tech/ci-status/internal/api"
	"github.com/yldm-tech/ci-status/internal/github"
	"github.com/yldm-tech/ci-status/internal/ingest"
	"github.com/yldm-tech/ci-status/internal/model"
)

var baseTime = time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)

func quietLog(string, ...any) {}

func makeRun(id int64, conclusion string, created time.Time) github.RunPayload {
	value := conclusion
	started := created
	updated := created.Add(time.Minute)
	return github.RunPayload{
		ID:           id,
		Name:         "Test",
		Event:        "pull_request",
		HeadBranch:   "feature",
		Status:       "completed",
		Conclusion:   &value,
		CreatedAt:    created,
		RunStartedAt: &started,
		UpdatedAt:    updated,
		HTMLURL:      fmt.Sprintf("https://example.invalid/%d", id),
		Raw:          []byte(fmt.Sprintf(`{"id":%d}`, id)),
	}
}

func pageRuns(startID int64, count int) []github.RunPayload {
	runs := make([]github.RunPayload, count)
	for i := range runs {
		runs[i] = makeRun(startID-int64(i), "success", baseTime.Add(time.Duration(i)*time.Second))
	}
	return runs
}

var (
	testWorkflow  = github.Workflow{ID: 42, Name: "Test", Path: ".github/workflows/test.yml", State: "active"}
	checkWorkflow = github.Workflow{ID: 43, Name: "Check", Path: ".github/workflows/check.yml", State: "active"}
	triage        = github.Workflow{ID: 44, Name: "Pull request triage", Path: ".github/workflows/pr-triage.yml", State: "active"}
)

type fakeGitHub struct {
	repos      []github.Repo
	repoInfo   github.RepoInfo
	workflows  []github.Workflow
	pages      map[int64][][]github.RunPayload
	jobs       map[int64]*github.JobsPage
	sleep      time.Duration
	started    chan struct{}
	startOnce  sync.Once
	failPage   map[int64]int
	failRepo   error
	failWFList error
	// honorETag answers 304 when page 1 is requested with its current ETag.
	honorETag bool
	// hang blocks the runs listing of these workflows until the context ends.
	hang map[int64]bool
	// hangRepo blocks GetRepo and ListOrgRepos until the context ends.
	hangRepo bool
	// pageErr returns this error for the runs listing of a workflow.
	pageErr map[int64]error
	// jobsErr returns this error for the jobs of a run.
	jobsErr map[int64]error
	// reposByName answers GetRepo for these owner/repo names instead of repoInfo; repoErrs fails it.
	reposByName map[string]github.RepoInfo
	repoErrs    map[string]error
	// reposByID answers GetRepoByID; an id missing from it answers 404.
	reposByID map[int64]github.RepoInfo

	mu        sync.Mutex
	repoCalls int
	// listedPrivate records includePrivate of every ListOrgRepos call.
	listedPrivate    []bool
	workflowCalls    int
	runRequests      map[int64][]int
	jobRequests      int
	workflowRequests int
	jobsByRun        map[int64]int
	// runs answers GetRun; running is the repository's in_progress listing.
	runs    map[int64]github.RunPayload
	running []github.RunPayload
	queued  []github.RunPayload
	getRuns []int64
	// attempts answers GetRunAttempt by run id and attempt number; a missing one answers 404.
	attempts    map[int64]map[int]github.RunPayload
	attemptErrs map[int64]error
	getAttempts []string
	repoRunReqs int
}

func (f *fakeGitHub) ListRepoRuns(_ context.Context, _, _ string, opts github.ListRunsOptions) (*github.RunsPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repoRunReqs++
	switch opts.Status {
	case "in_progress":
		return &github.RunsPage{Runs: f.running}, nil
	case "queued":
		return &github.RunsPage{Runs: f.queued}, nil
	}
	return nil, fmt.Errorf("unexpected status filter %q", opts.Status)
}

func (f *fakeGitHub) GetRunAttempt(_ context.Context, _, _ string, runID int64, attempt int) (*github.RunPayload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getAttempts = append(f.getAttempts, fmt.Sprintf("%d/%d", runID, attempt))
	if err := f.attemptErrs[runID]; err != nil {
		return nil, err
	}
	run, ok := f.attempts[runID][attempt]
	if !ok {
		return nil, &github.APIError{Status: 404, Message: "Not Found"}
	}
	return &run, nil
}

func (f *fakeGitHub) GetRun(_ context.Context, _, _ string, runID int64) (*github.RunPayload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getRuns = append(f.getRuns, runID)
	run, ok := f.runs[runID]
	if !ok {
		return nil, &github.APIError{Status: 404, Message: "Not Found"}
	}
	return &run, nil
}

func (f *fakeGitHub) ListOrgRepos(ctx context.Context, _ string, includePrivate bool) ([]github.Repo, error) {
	f.mu.Lock()
	f.listedPrivate = append(f.listedPrivate, includePrivate)
	f.mu.Unlock()
	if f.hangRepo {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.failRepo != nil {
		return nil, f.failRepo
	}
	return f.repos, nil
}

func (f *fakeGitHub) GetRepo(ctx context.Context, owner, repo string) (*github.RepoInfo, error) {
	f.mu.Lock()
	f.repoCalls++
	f.mu.Unlock()
	if f.hangRepo {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.failRepo != nil {
		return nil, f.failRepo
	}
	if err := f.repoErrs[owner+"/"+repo]; err != nil {
		return nil, err
	}
	info := f.repoInfo
	if named, ok := f.reposByName[owner+"/"+repo]; ok {
		info = named
	}
	if info.DefaultBranch == "" {
		info.DefaultBranch = "main"
	}
	return &info, nil
}

func (f *fakeGitHub) GetRepoByID(_ context.Context, id int64) (*github.RepoInfo, error) {
	f.mu.Lock()
	f.repoCalls++
	f.mu.Unlock()
	info, ok := f.reposByID[id]
	if !ok {
		return nil, &github.APIError{Status: 404, Message: "Not Found"}
	}
	if info.DefaultBranch == "" {
		info.DefaultBranch = "main"
	}
	return &info, nil
}

func (f *fakeGitHub) ListWorkflows(context.Context, string, string) ([]github.Workflow, error) {
	f.mu.Lock()
	f.workflowCalls++
	f.mu.Unlock()
	if f.failWFList != nil {
		return nil, f.failWFList
	}
	return f.workflows, nil
}

func (f *fakeGitHub) ListWorkflowRuns(ctx context.Context, _, _ string, workflowID int64, opts github.ListRunsOptions) (*github.RunsPage, error) {
	if f.started != nil {
		f.startOnce.Do(func() { close(f.started) })
	}
	if f.sleep > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.sleep):
		}
	}
	f.mu.Lock()
	f.workflowRequests++
	if f.runRequests == nil {
		f.runRequests = map[int64][]int{}
	}
	f.runRequests[workflowID] = append(f.runRequests[workflowID], opts.Page)
	f.mu.Unlock()
	if f.hang[workflowID] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.pageErr[workflowID]; err != nil {
		return nil, err
	}
	if f.failPage[workflowID] == opts.Page {
		return nil, errors.New("simulated page failure")
	}
	pages := f.pages[workflowID]
	if opts.Page > len(pages) {
		return &github.RunsPage{}, nil
	}
	etag := fmt.Sprintf("etag-%d-%d", workflowID, opts.Page)
	if len(pages[opts.Page-1]) > 0 {
		etag = fmt.Sprintf("%s-%d", etag, pages[opts.Page-1][0].ID)
	}
	if f.honorETag && opts.ETag != "" && opts.ETag == etag {
		return &github.RunsPage{NotModified: true, ETag: etag}, nil
	}
	return &github.RunsPage{
		TotalCount: 1000,
		Runs:       pages[opts.Page-1],
		ETag:       etag,
	}, nil
}

func (f *fakeGitHub) ListJobs(_ context.Context, _, _ string, runID int64) (*github.JobsPage, error) {
	f.mu.Lock()
	f.jobRequests++
	if f.jobsByRun == nil {
		f.jobsByRun = map[int64]int{}
	}
	f.jobsByRun[runID]++
	f.mu.Unlock()
	if err := f.jobsErr[runID]; err != nil {
		return nil, err
	}
	if jobs, ok := f.jobs[runID]; ok {
		return jobs, nil
	}
	return &github.JobsPage{}, nil
}

type memMetric struct {
	projectID int64
	metric    model.Metric
	// priorWanted, wantedSeq, failedSeq, priorConclusion, priorAt and earlier mirror attempts_wanted, attempts_wanted_at, attempts_failed_at, prior_conclusion, prior_completed_at and earlier_attempts; the sequences stand in for timestamps, 0 for NULL.
	priorWanted     []int
	wantedSeq       int
	failedSeq       int
	priorConclusion string
	priorAt         *time.Time
	earlier         []model.AttemptResult
}

// memAttemptsHorizon mirrors the store's attemptsHorizon.
const memAttemptsHorizon = 7 * 24 * time.Hour

func attemptRange(from, to int) []int {
	var attempts []int
	for attempt := from; attempt <= to; attempt++ {
		attempts = append(attempts, attempt)
	}
	return attempts
}

type memStore struct {
	mu          sync.Mutex
	nextOrg     int64
	nextProject int64
	nextSync    int64

	organizations map[string]int64
	orgLogins     map[int64]string
	projects      map[int64]*model.Project
	byName        map[string]int64
	workflows     map[int64]map[int64]*model.Workflow
	metrics       map[string]memMetric
	jobs          map[string][]model.Job
	jobsFetched   map[string]bool
	syncs         map[int64]*model.SyncRun
	results       map[int64]model.SyncResult
	locked        map[int64]bool
	jobTotals     map[string]int
	githubIDs     map[int64]int64
	autoSelected  map[string]bool
	fetchedSeq    map[string]int
	nextFetch     int
	// failUpsert fails UpsertRun for this run id, with upsertErr when set.
	failUpsert int64
	upsertErr  error
}

func newMemStore() *memStore {
	return &memStore{
		organizations: map[string]int64{},
		orgLogins:     map[int64]string{},
		projects:      map[int64]*model.Project{},
		byName:        map[string]int64{},
		workflows:     map[int64]map[int64]*model.Workflow{},
		metrics:       map[string]memMetric{},
		jobs:          map[string][]model.Job{},
		jobsFetched:   map[string]bool{},
		syncs:         map[int64]*model.SyncRun{},
		results:       map[int64]model.SyncResult{},
		locked:        map[int64]bool{},
		jobTotals:     map[string]int{},
		githubIDs:     map[int64]int64{},
		autoSelected:  map[string]bool{},
		fetchedSeq:    map[string]int{},
	}
}

func (m *memStore) AcquireProjectLock(_ context.Context, projectID int64) (bool, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked[projectID] {
		return false, func() {}, nil
	}
	m.locked[projectID] = true
	return true, func() {
		m.mu.Lock()
		delete(m.locked, projectID)
		m.mu.Unlock()
	}, nil
}

func (m *memStore) UpsertOrg(_ context.Context, login string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.organizations[login]; ok {
		return id, nil
	}
	m.nextOrg++
	m.organizations[login] = m.nextOrg
	m.orgLogins[m.nextOrg] = login
	return m.nextOrg, nil
}

func (m *memStore) FindOrgLogin(_ context.Context, login string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hasProjects := map[int64]bool{}
	for _, project := range m.projects {
		hasProjects[project.OrgID] = true
	}
	best, bestID := "", int64(0)
	rank := func(stored string, id int64) [3]int64 {
		var projects, exact int64
		if hasProjects[id] {
			projects = 1
		}
		if stored == login {
			exact = 1
		}
		return [3]int64{-projects, -exact, id}
	}
	for stored, id := range m.organizations {
		if !strings.EqualFold(stored, login) {
			continue
		}
		if best == "" {
			best, bestID = stored, id
			continue
		}
		a, b := rank(stored, id), rank(best, bestID)
		if a[0] < b[0] || a[0] == b[0] && (a[1] < b[1] || a[1] == b[1] && a[2] < b[2]) {
			best, bestID = stored, id
		}
	}
	return best, nil
}

func (m *memStore) UpsertProject(_ context.Context, orgID, githubID int64, fullName string, archived bool) (model.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if githubID != 0 {
		var id int64
		for pid, gid := range m.githubIDs {
			if gid == githubID {
				id = pid
				break
			}
		}
		// Mirror the SQL upsert: a row holding the name for another repository id is moved aside, and one without an id takes this id.
		if holder, taken := m.byName[fullName]; taken && holder != id {
			if _, identified := m.githubIDs[holder]; identified {
				moved := m.projects[holder]
				delete(m.byName, fullName)
				moved.FullName = fmt.Sprintf("%s#%d", fullName, holder)
				m.byName[moved.FullName] = holder
			} else if id != 0 {
				delete(m.githubIDs, id)
				m.projects[id].GitHubID = 0
				id = 0
			}
		}
		if id != 0 {
			project := m.projects[id]
			if project.FullName != fullName {
				delete(m.byName, project.FullName)
				project.FullName = fullName
				m.byName[fullName] = id
			}
			project.OrgID = orgID
			project.Archived = archived
			return *project, nil
		}
	}
	if id, ok := m.byName[fullName]; ok {
		if githubID != 0 {
			m.githubIDs[id] = githubID
			m.projects[id].GitHubID = githubID
		}
		project := m.projects[id]
		project.OrgID = orgID
		project.Archived = archived
		return *project, nil
	}
	m.nextProject++
	project := &model.Project{
		ID:       m.nextProject,
		OrgID:    orgID,
		OrgLogin: m.orgLogins[orgID],
		FullName: fullName,
		GitHubID: githubID,
		Enabled:  true,
		Archived: archived,
	}
	m.projects[project.ID] = project
	m.byName[fullName] = project.ID
	if githubID != 0 {
		m.githubIDs[project.ID] = githubID
	}
	return *project, nil
}

func (m *memStore) ListProjectsForSync(_ context.Context, limit int) ([]model.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var projects []model.Project
	for _, project := range m.projects {
		if project.Enabled && !project.Archived {
			projects = append(projects, *project)
		}
	}
	sort.Slice(projects, func(i, j int) bool {
		si, sj := projects[i].LastSyncedAt, projects[j].LastSyncedAt
		if si == nil && sj != nil {
			return true
		}
		if si != nil && sj == nil {
			return false
		}
		return projects[i].ID < projects[j].ID
	})
	if limit > 0 && len(projects) > limit {
		projects = projects[:limit]
	}
	return projects, nil
}

func (m *memStore) ListOrgProjects(_ context.Context, orgID int64) ([]model.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var projects []model.Project
	for _, project := range m.projects {
		if project.OrgID == orgID {
			projects = append(projects, *project)
		}
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })
	return projects, nil
}

// DeleteProject mirrors the SQL store, whose foreign keys cascade to every row of the project.
func (m *memStore) DeleteProject(_ context.Context, projectID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	project, ok := m.projects[projectID]
	if !ok {
		return nil
	}
	delete(m.byName, project.FullName)
	delete(m.projects, projectID)
	delete(m.githubIDs, projectID)
	delete(m.workflows, projectID)
	prefix := fmt.Sprintf("%d/", projectID)
	for key, metric := range m.metrics {
		if metric.projectID == projectID {
			delete(m.metrics, key)
		}
	}
	for _, keyed := range []map[string]bool{m.jobsFetched, m.autoSelected} {
		for key := range keyed {
			if strings.HasPrefix(key, prefix) {
				delete(keyed, key)
			}
		}
	}
	for key := range m.jobs {
		if strings.HasPrefix(key, prefix) {
			delete(m.jobs, key)
		}
	}
	for _, keyed := range []map[string]int{m.jobTotals, m.fetchedSeq} {
		for key := range keyed {
			if strings.HasPrefix(key, prefix) {
				delete(keyed, key)
			}
		}
	}
	for id, run := range m.syncs {
		if run.ProjectID != nil && *run.ProjectID == projectID {
			delete(m.syncs, id)
			delete(m.results, id)
		}
	}
	return nil
}

func (m *memStore) ListProjectsForTick(_ context.Context, neverSynced, synced int) ([]model.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var never, done []model.Project
	for _, project := range m.projects {
		if !project.Enabled || project.Archived {
			continue
		}
		if project.LastSyncedAt == nil {
			never = append(never, *project)
		} else {
			done = append(done, *project)
		}
	}
	sort.Slice(never, func(i, j int) bool { return never[i].ID < never[j].ID })
	sort.Slice(done, func(i, j int) bool {
		if !done[i].LastSyncedAt.Equal(*done[j].LastSyncedAt) {
			return done[i].LastSyncedAt.Before(*done[j].LastSyncedAt)
		}
		return done[i].ID < done[j].ID
	})
	return append(never[:min(len(never), neverSynced)], done[:min(len(done), synced)]...), nil
}

func (m *memStore) SetProjectRepo(_ context.Context, projectID int64, defaultBranch string, syncedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	project, ok := m.projects[projectID]
	if !ok {
		return errors.New("project not found")
	}
	project.DefaultBranch = defaultBranch
	project.WorkflowsSyncedAt = &syncedAt
	return nil
}

func (m *memStore) UpsertWorkflow(_ context.Context, projectID, workflowID int64, name, workflowPath string, selected bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.workflows[projectID] == nil {
		m.workflows[projectID] = map[int64]*model.Workflow{}
	}
	key := fmt.Sprintf("%d/%d", projectID, workflowID)
	workflow, ok := m.workflows[projectID][workflowID]
	if !ok {
		workflow = &model.Workflow{WorkflowID: workflowID, Selected: selected}
		m.workflows[projectID][workflowID] = workflow
	} else if workflow.Selected == m.autoSelected[key] {
		// Like the SQL store, a selection changed by hand survives the refresh.
		workflow.Selected = selected
	}
	m.autoSelected[key] = selected
	workflow.Name = name
	workflow.Path = workflowPath
	return nil
}

func (m *memStore) DeselectUnlistedWorkflows(_ context.Context, projectID int64, listed []int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	keep := map[int64]bool{}
	for _, id := range listed {
		keep[id] = true
	}
	for id, workflow := range m.workflows[projectID] {
		if !keep[id] {
			workflow.Selected = false
			m.autoSelected[fmt.Sprintf("%d/%d", projectID, id)] = false
		}
	}
	return nil
}

func (m *memStore) ListSelectedWorkflows(_ context.Context, projectID int64) ([]model.Workflow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var workflows []model.Workflow
	for _, workflow := range m.workflows[projectID] {
		if workflow.Selected {
			workflows = append(workflows, *workflow)
		}
	}
	sort.Slice(workflows, func(i, j int) bool { return workflows[i].Name < workflows[j].Name })
	return workflows, nil
}

func (m *memStore) AllSelectedWorkflows(context.Context) (map[int64][]model.Workflow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := map[int64][]model.Workflow{}
	for projectID, workflows := range m.workflows {
		for _, workflow := range workflows {
			if workflow.Selected {
				result[projectID] = append(result[projectID], *workflow)
			}
		}
		sort.Slice(result[projectID], func(i, j int) bool {
			return result[projectID][i].Name < result[projectID][j].Name
		})
	}
	return result, nil
}

func (m *memStore) UpsertRun(_ context.Context, projectID int64, rawRun, _ []byte, metric model.Metric) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failUpsert != 0 && metric.RunID == m.failUpsert {
		if m.upsertErr != nil {
			return false, m.upsertErr
		}
		return false, errors.New("simulated upsert failure")
	}
	key := fmt.Sprintf("%d/%d", projectID, metric.RunID)
	previous, exists := m.metrics[key]
	m.nextFetch++
	recent := metric.StartedAt != nil && !metric.StartedAt.Before(time.Now().Add(-memAttemptsHorizon))
	entry := memMetric{projectID: projectID, metric: metric}
	if metric.RunAttempt > 1 && recent {
		entry.priorWanted, entry.wantedSeq = attemptRange(1, metric.RunAttempt-1), m.nextFetch
	}
	if exists {
		// Mirror the COALESCE in the SQL upsert.
		if metric.JobsTotal == nil {
			entry.metric.JobsTotal = previous.metric.JobsTotal
		}
		if metric.JobsFailed == nil {
			entry.metric.JobsFailed = previous.metric.JobsFailed
		}
		// Mirror the attempt columns.
		entry.priorWanted, entry.wantedSeq, entry.failedSeq = previous.priorWanted, previous.wantedSeq, previous.failedSeq
		entry.priorConclusion, entry.priorAt, entry.earlier = previous.priorConclusion, previous.priorAt, previous.earlier
		stored, storedDone := previous.metric.RunAttempt, previous.metric.Status == "completed"
		if metric.RunAttempt > max(stored, 1) {
			if storedDone {
				if entry.priorConclusion != "" {
					entry.earlier = append(append([]model.AttemptResult{}, entry.earlier...),
						model.AttemptResult{Conclusion: entry.priorConclusion, CompletedAt: entry.priorAt})
				}
				entry.priorConclusion, entry.priorAt = previous.metric.Conclusion, previous.metric.CompletedAt
			}
			from := stored
			switch {
			case stored == 0 && storedDone:
				from = metric.RunAttempt
			case stored == 0:
				from = metric.RunAttempt - 1
			case storedDone:
				from = stored + 1
			}
			if recent && from <= metric.RunAttempt-1 {
				wanted := map[int]bool{}
				for _, attempt := range append(append([]int{}, entry.priorWanted...), attemptRange(from, metric.RunAttempt-1)...) {
					wanted[attempt] = true
				}
				entry.priorWanted = nil
				for attempt := range wanted {
					entry.priorWanted = append(entry.priorWanted, attempt)
				}
				sort.Ints(entry.priorWanted)
				entry.wantedSeq, entry.failedSeq = m.nextFetch, 0
			}
		}
	}
	m.metrics[key] = entry
	m.fetchedSeq[key] = m.nextFetch
	return !exists, nil
}

func (m *memStore) PriorAttemptsWanted(_ context.Context, projectID int64, limit int) ([]model.PriorAttempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var entries []memMetric
	for _, entry := range m.metrics {
		if entry.projectID == projectID && len(entry.priorWanted) > 0 {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if (a.failedSeq == 0) != (b.failedSeq == 0) {
			return a.failedSeq == 0
		}
		if a.failedSeq != b.failedSeq {
			return a.failedSeq < b.failedSeq
		}
		if a.wantedSeq != b.wantedSeq {
			return a.wantedSeq > b.wantedSeq
		}
		return a.metric.RunID > b.metric.RunID
	})
	var wanted []model.PriorAttempt
	for _, entry := range entries {
		for _, attempt := range entry.priorWanted {
			if len(wanted) == limit {
				return wanted, nil
			}
			wanted = append(wanted, model.PriorAttempt{RunID: entry.metric.RunID, Attempt: attempt})
		}
	}
	return wanted, nil
}

func (m *memStore) SetPriorAttempt(_ context.Context, projectID, runID int64, attempt int, conclusion string, completedAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%d/%d", projectID, runID)
	entry, ok := m.metrics[key]
	if !ok || !slices.Contains(entry.priorWanted, attempt) {
		return nil
	}
	entry.priorWanted = slices.DeleteFunc(slices.Clone(entry.priorWanted), func(a int) bool { return a == attempt })
	if conclusion != "" {
		results := append([]model.AttemptResult{}, entry.earlier...)
		if entry.priorConclusion != "" {
			results = append(results, model.AttemptResult{Conclusion: entry.priorConclusion, CompletedAt: entry.priorAt})
		}
		results = append(results, model.AttemptResult{Conclusion: conclusion, CompletedAt: completedAt})
		sort.SliceStable(results, func(i, j int) bool {
			a, b := results[i].CompletedAt, results[j].CompletedAt
			return b != nil && (a == nil || a.Before(*b))
		})
		last := results[len(results)-1]
		entry.priorConclusion, entry.priorAt, entry.earlier = last.Conclusion, last.CompletedAt, results[:len(results)-1]
	}
	m.metrics[key] = entry
	return nil
}

func (m *memStore) DeferPriorAttempts(_ context.Context, projectID, runID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%d/%d", projectID, runID)
	entry, ok := m.metrics[key]
	if !ok || len(entry.priorWanted) == 0 {
		return nil
	}
	m.nextFetch++
	entry.failedSeq = m.nextFetch
	m.metrics[key] = entry
	return nil
}

func (m *memStore) JobCandidates(_ context.Context, projectID, workflowID int64, since time.Time, limit int) ([]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	type candidate struct {
		runID   int64
		created time.Time
	}
	var candidates []candidate
	for key, entry := range m.metrics {
		if entry.projectID != projectID || entry.metric.WorkflowID != workflowID {
			continue
		}
		if entry.metric.CreatedAt.Before(since) {
			continue
		}
		if m.jobsFetched[key] {
			continue
		}
		candidates = append(candidates, candidate{runID: entry.metric.RunID, created: entry.metric.CreatedAt})
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].created.After(candidates[j].created) })
	var ids []int64
	for _, candidate := range candidates {
		if len(ids) >= limit {
			break
		}
		ids = append(ids, candidate.runID)
	}
	return ids, nil
}

func (m *memStore) JobsFetched(_ context.Context, projectID int64, runIDs []int64) (map[int64]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fetched := map[int64]bool{}
	for _, id := range runIDs {
		if m.jobsFetched[fmt.Sprintf("%d/%d", projectID, id)] {
			fetched[id] = true
		}
	}
	return fetched, nil
}

func (m *memStore) UnfinishedRuns(_ context.Context, projectID, workflowID, skipFrom, skipTo int64, limit int) ([]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for key, entry := range m.metrics {
		id := entry.metric.RunID
		if entry.projectID != projectID || entry.metric.WorkflowID != workflowID || entry.metric.Status == "completed" {
			continue
		}
		if id >= skipFrom && id <= skipTo {
			continue
		}
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return m.fetchedSeq[keys[i]] < m.fetchedSeq[keys[j]] })
	var ids []int64
	for _, key := range keys {
		if len(ids) < limit {
			ids = append(ids, m.metrics[key].metric.RunID)
		}
	}
	return ids, nil
}

func (m *memStore) DeleteRun(_ context.Context, projectID, runID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%d/%d", projectID, runID)
	delete(m.metrics, key)
	delete(m.jobs, key)
	delete(m.jobsFetched, key)
	delete(m.jobTotals, key)
	delete(m.fetchedSeq, key)
	return nil
}

func (m *memStore) TouchRun(_ context.Context, projectID, runID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%d/%d", projectID, runID)
	if _, ok := m.metrics[key]; ok {
		m.nextFetch++
		m.fetchedSeq[key] = m.nextFetch
	}
	return nil
}

func (m *memStore) SetWorkflowBackfill(_ context.Context, projectID, workflowID, topRunID int64, page int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	workflow, ok := m.workflows[projectID][workflowID]
	if !ok {
		return errors.New("workflow not found")
	}
	workflow.BackfillTopRunID, workflow.BackfillPage = topRunID, page
	return nil
}

func (m *memStore) SaveJobs(_ context.Context, projectID, runID int64, total, _ int, _ []byte, jobs []model.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%d/%d", projectID, runID)
	m.jobs[key] = jobs
	m.jobTotals[key] = total
	m.jobsFetched[key] = true
	return nil
}

func (m *memStore) UpdateProjectSync(_ context.Context, projectID, watermark int64, syncedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	project, ok := m.projects[projectID]
	if !ok {
		return errors.New("project not found")
	}
	if watermark > project.WatermarkRunID {
		project.WatermarkRunID = watermark
	}
	project.LastSyncedAt = &syncedAt
	return nil
}

func (m *memStore) UpdateWorkflowSync(_ context.Context, projectID, workflowID, watermark int64, syncedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	workflow, ok := m.workflows[projectID][workflowID]
	if !ok {
		return errors.New("workflow not found")
	}
	if watermark > workflow.WatermarkRunID {
		workflow.WatermarkRunID = watermark
	}
	workflow.LastSyncedAt = &syncedAt
	return nil
}

func (m *memStore) SaveWorkflowETag(_ context.Context, projectID, workflowID int64, etag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if workflow, ok := m.workflows[projectID][workflowID]; ok {
		workflow.RunsETag = etag
	}
	return nil
}

func (m *memStore) StartSyncRun(_ context.Context, projectID *int64, kind, workflow string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextSync++
	run := &model.SyncRun{
		ID:        m.nextSync,
		ProjectID: projectID,
		Kind:      kind,
		Workflow:  workflow,
		Status:    "running",
		StartedAt: time.Now().UTC(),
	}
	if projectID != nil {
		if project, ok := m.projects[*projectID]; ok {
			run.Project = project.FullName
		}
	}
	m.syncs[run.ID] = run
	return run.ID, nil
}

func (m *memStore) FinishSyncRun(ctx context.Context, id int64, result model.SyncResult) error {
	// Like the SQL store, a cancelled context fails the write.
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if run, ok := m.syncs[id]; ok {
		run.Status = result.Status
		run.Pages = result.Pages
		run.Requests = result.Requests
		run.RunsSeen = result.RunsSeen
		run.RunsInserted = result.RunsInserted
		run.RunsUpdated = result.RunsUpdated
		run.Error = result.Error
	}
	m.results[id] = result
	return nil
}

func (m *memStore) Ping(context.Context) error { return nil }

func (m *memStore) AllJobComponents(_ context.Context, since time.Time) (map[int64]map[int64][]model.JobComponent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := map[int64]map[int64][]model.JobComponent{}
	type agg struct {
		total   int64
		samples int
		values  []int64
	}
	groups := map[string]*agg{}
	keys := map[string][3]int64{}
	for key, jobs := range m.jobs {
		var projectID, runID int64
		fmt.Sscanf(key, "%d/%d", &projectID, &runID)
		for _, job := range jobs {
			if job.StartedAt == nil || job.StartedAt.Before(since) || job.DurationSec <= 0 {
				continue
			}
			groupKey := fmt.Sprintf("%d/%d/%s", projectID, job.WorkflowID, job.Name)
			if groups[groupKey] == nil {
				groups[groupKey] = &agg{}
				keys[groupKey] = [3]int64{projectID, job.WorkflowID, 0}
			}
			groups[groupKey].total += job.DurationSec
			groups[groupKey].samples++
			groups[groupKey].values = append(groups[groupKey].values, job.DurationSec)
		}
	}
	for groupKey, group := range groups {
		ids := keys[groupKey]
		average := group.total / int64(group.samples)
		sort.Slice(group.values, func(i, j int) bool { return group.values[i] < group.values[j] })
		p50 := group.values[len(group.values)/2]
		if result[ids[0]] == nil {
			result[ids[0]] = map[int64][]model.JobComponent{}
		}
		result[ids[0]][ids[1]] = append(result[ids[0]][ids[1]], model.JobComponent{
			Name: groupKey[len(fmt.Sprintf("%d/%d/", ids[0], ids[1])):], WorkflowID: ids[1],
			Samples: group.samples, AverageSeconds: &average, P50Seconds: &p50})
	}
	return result, nil
}

func (m *memStore) AllLatestJobs(context.Context) (map[int64]map[int64][]model.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := map[int64]map[int64][]model.Job{}
	for key, jobs := range m.jobs {
		var projectID, runID int64
		fmt.Sscanf(key, "%d/%d", &projectID, &runID)
		if len(jobs) == 0 {
			continue
		}
		workflowID := jobs[0].WorkflowID
		if result[projectID] == nil {
			result[projectID] = map[int64][]model.Job{}
		}
		result[projectID][workflowID] = jobs
	}
	return result, nil
}

func (m *memStore) JobPlatformRows(context.Context, time.Time) ([]model.JobPlatformRow, error) {
	return nil, nil
}

func (m *memStore) CountMetrics(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, entry := range m.metrics {
		if m.selected(entry.projectID, entry.metric.WorkflowID) {
			count++
		}
	}
	return count, nil
}

func (m *memStore) ListProjects(context.Context) ([]model.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var projects []model.Project
	for _, project := range m.projects {
		projects = append(projects, *project)
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].FullName < projects[j].FullName })
	return projects, nil
}

func (m *memStore) ProjectByID(_ context.Context, id int64) (model.Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	project, ok := m.projects[id]
	if !ok {
		return model.Project{}, pgx.ErrNoRows
	}
	return *project, nil
}

func (m *memStore) selected(projectID, workflowID int64) bool {
	workflow, ok := m.workflows[projectID][workflowID]
	return ok && workflow.Selected
}

func (m *memStore) ListMetricRows(_ context.Context, projectID *int64, since time.Time) ([]model.MetricRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []model.MetricRow
	for _, entry := range m.metrics {
		if projectID != nil && entry.projectID != *projectID {
			continue
		}
		if entry.metric.CreatedAt.Before(since) {
			continue
		}
		if !m.selected(entry.projectID, entry.metric.WorkflowID) {
			continue
		}
		rows = append(rows, model.MetricRow{
			ProjectID:   entry.projectID,
			WorkflowID:  entry.metric.WorkflowID,
			Workflow:    entry.metric.Workflow,
			Conclusion:  entry.metric.Conclusion,
			Status:      entry.metric.Status,
			DurationSec: entry.metric.DurationSec,
			CreatedAt:   entry.metric.CreatedAt,
		})
	}
	return rows, nil
}

func (m *memStore) runRows() []model.RunRow {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []model.RunRow
	for _, entry := range m.metrics {
		if !m.selected(entry.projectID, entry.metric.WorkflowID) {
			continue
		}
		projectName := ""
		if project, ok := m.projects[entry.projectID]; ok {
			projectName = project.FullName
		}
		rows = append(rows, model.RunRow{
			RunID:       entry.metric.RunID,
			ProjectID:   entry.projectID,
			WorkflowID:  entry.metric.WorkflowID,
			Project:     projectName,
			Workflow:    entry.metric.Workflow,
			Event:       entry.metric.Event,
			Branch:      entry.metric.Branch,
			Status:      entry.metric.Status,
			Conclusion:  entry.metric.Conclusion,
			CreatedAt:   entry.metric.CreatedAt,
			DurationSec: entry.metric.DurationSec,
			HTMLURL:     entry.metric.HTMLURL,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt.After(rows[j].CreatedAt) })
	return rows
}

func (m *memStore) ListRuns(_ context.Context, projectID int64, limit, offset int) ([]model.RunRow, error) {
	var filtered []model.RunRow
	for _, row := range m.runRows() {
		if row.ProjectID == projectID {
			filtered = append(filtered, row)
		}
	}
	if offset >= len(filtered) {
		return nil, nil
	}
	filtered = filtered[offset:]
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered, nil
}

func (m *memStore) ListRecentRuns(_ context.Context, limit int) ([]model.RunRow, error) {
	rows := m.runRows()
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (m *memStore) ListLatestCompletedRuns(_ context.Context, org string, limit, perProject int) ([]model.RunRow, error) {
	m.mu.Lock()
	inOrg := map[int64]bool{}
	for id, project := range m.projects {
		if strings.EqualFold(m.orgLogins[project.OrgID], org) {
			inOrg[id] = true
		}
	}
	m.mu.Unlock()
	var rows []model.RunRow
	perProjectSeen := map[int64]int{}
	for _, row := range m.runRows() {
		if row.Status != "completed" || !inOrg[row.ProjectID] {
			continue
		}
		decided := row.Conclusion == "success" || row.Conclusion == "failure" || row.Conclusion == "timed_out" ||
			row.Conclusion == "startup_failure" || row.Conclusion == "action_required"
		if decided {
			perProjectSeen[row.ProjectID]++
		}
		if len(rows) < limit || (decided && perProjectSeen[row.ProjectID] <= perProject) {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (m *memStore) ListAllMetricRows(ctx context.Context) ([]model.MetricRow, error) {
	return m.ListMetricRows(ctx, nil, time.Time{})
}

func (m *memStore) ListActiveRuns(_ context.Context, since time.Time) ([]model.RunRow, error) {
	var active []model.RunRow
	for _, row := range m.runRows() {
		if row.Status != "completed" && !row.CreatedAt.Before(since) {
			active = append(active, row)
		}
	}
	return active, nil
}

func (m *memStore) ListSyncs(_ context.Context, limit int) ([]model.SyncRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var syncs []model.SyncRun
	for _, run := range m.syncs {
		syncs = append(syncs, *run)
	}
	sort.Slice(syncs, func(i, j int) bool { return syncs[i].StartedAt.After(syncs[j].StartedAt) })
	if limit > 0 && len(syncs) > limit {
		syncs = syncs[:limit]
	}
	return syncs, nil
}

func (m *memStore) LatestSyncs(context.Context) (map[int64]model.SyncRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := map[int64]model.SyncRun{}
	for _, run := range m.syncs {
		if run.ProjectID == nil {
			continue
		}
		current, ok := result[*run.ProjectID]
		if !ok || run.StartedAt.After(current.StartedAt) {
			result[*run.ProjectID] = *run
		}
	}
	return result, nil
}

func (m *memStore) LastRuns(context.Context) (map[int64]model.RunRow, error) {
	result := map[int64]model.RunRow{}
	for _, row := range m.runRows() {
		current, ok := result[row.ProjectID]
		if !ok || row.CreatedAt.After(current.CreatedAt) {
			result[row.ProjectID] = row
		}
	}
	return result, nil
}

func (m *memStore) LastRunsByWorkflow(context.Context) (map[int64]map[int64]model.RunRow, error) {
	result := map[int64]map[int64]model.RunRow{}
	for _, row := range m.runRows() {
		if result[row.ProjectID] == nil {
			result[row.ProjectID] = map[int64]model.RunRow{}
		}
		current, ok := result[row.ProjectID][row.WorkflowID]
		if !ok || row.CreatedAt.After(current.CreatedAt) {
			result[row.ProjectID][row.WorkflowID] = row
		}
	}
	return result, nil
}

func (m *memStore) projectByName(t *testing.T, name string) model.Project {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byName[name]
	if !ok {
		t.Fatalf("project %s not found", name)
	}
	return *m.projects[id]
}

func (m *memStore) workflow(t *testing.T, projectID, workflowID int64) model.Workflow {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	workflow, ok := m.workflows[projectID][workflowID]
	if !ok {
		t.Fatalf("workflow %d not found", workflowID)
	}
	return *workflow
}

func newService(t *testing.T, gh github.Client) (*ingest.Service, *memStore, model.Project) {
	t.Helper()
	st := newMemStore()
	orgID, err := st.UpsertOrg(context.Background(), "nsgo-dev")
	if err != nil {
		t.Fatalf("UpsertOrg: %v", err)
	}
	project, err := st.UpsertProject(context.Background(), orgID, 0, "nsgo-dev/nsgo", false)
	if err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	svc := ingest.New(gh, st, ingest.Options{
		MaxPages:        10,
		ProjectTimeout:  time.Minute,
		ProjectsPerTick: 6,
		JobsPerSync:     20,
		Now:             func() time.Time { return baseTime },
		Logf:            quietLog,
	})
	return svc, st, project
}

func TestSelectWorkflows(t *testing.T) {
	workflows := []github.Workflow{
		testWorkflow,
		checkWorkflow,
		triage,
		{ID: 45, Name: "Nightly", Path: ".github/workflows/nightly.yml", State: "active"},
	}
	if got := ingest.SelectWorkflows(workflows); fmt.Sprint(got) != "[true true false false]" {
		t.Errorf("selection = %v", got)
	}
	noMatch := []github.Workflow{
		{ID: 1, Name: "Nightly", Path: ".github/workflows/nightly.yml", State: "active"},
		triage,
	}
	if got := ingest.SelectWorkflows(noMatch); fmt.Sprint(got) != "[false false]" {
		t.Errorf("no-match selection = %v", got)
	}
	named := []github.Workflow{{ID: 9, Name: "Debug ARM64 tests", Path: ".github/workflows/debug-arm64.yml", State: "active"}}
	if got := ingest.SelectWorkflows(named); fmt.Sprint(got) != "[true]" {
		t.Errorf("word selection = %v", got)
	}
}

func TestSyncProjectSyncsSelectedWorkflows(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow, checkWorkflow, triage},
		pages: map[int64][][]github.RunPayload{
			42: {pageRuns(1100, 100)},
			43: {pageRuns(2100, 2)},
		},
	}
	svc, st, project := newService(t, gh)

	result, err := svc.SyncProject(context.Background(), project, 10)
	if err != nil {
		t.Fatalf("SyncProject error = %v", err)
	}
	if result.Status != "done" {
		t.Errorf("status = %q, want done", result.Status)
	}
	if result.Pages != 2 || result.Requests != 11 || result.RunsSeen != 102 || result.RunsInserted != 102 {
		t.Errorf("result = %+v", result)
	}
	selected, _ := st.ListSelectedWorkflows(context.Background(), project.ID)
	if len(selected) != 2 || selected[0].Name != "Check" || selected[1].Name != "Test" {
		t.Errorf("selected workflows = %+v", selected)
	}
	if gh.repoCalls != 1 || gh.workflowCalls != 1 {
		t.Errorf("repo calls = %d, workflow calls = %d", gh.repoCalls, gh.workflowCalls)
	}
	if len(gh.runRequests[44]) != 0 {
		t.Errorf("maintenance workflow was synced: %v", gh.runRequests[44])
	}
	if got := len(st.metrics); got != 102 {
		t.Errorf("stored metrics = %d, want 102", got)
	}
	stored := st.workflow(t, project.ID, 42)
	if stored.WatermarkRunID != 1100 {
		t.Errorf("workflow watermark = %d, want 1100", stored.WatermarkRunID)
	}
	updated := st.projectByName(t, "nsgo-dev/nsgo")
	if updated.DefaultBranch != "main" || updated.WorkflowsSyncedAt == nil {
		t.Errorf("project repo state = %+v", updated)
	}
}

func TestSyncProjectReusesFreshWorkflows(t *testing.T) {
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {pageRuns(1100, 2)}},
	}
	svc, st, project := newService(t, gh)
	_ = st.UpsertWorkflow(context.Background(), project.ID, 42, "Test", testWorkflow.Path, true)
	now := baseTime
	_ = st.SetProjectRepo(context.Background(), project.ID, "main", now)
	project = st.projectByName(t, "nsgo-dev/nsgo")

	if _, err := svc.SyncProject(context.Background(), project, 10); err != nil {
		t.Fatalf("SyncProject error = %v", err)
	}
	if gh.repoCalls != 0 || gh.workflowCalls != 0 {
		t.Errorf("refreshed workflows unnecessarily: repo=%d workflows=%d", gh.repoCalls, gh.workflowCalls)
	}
}

func TestWorkflowWatermarkAndIdempotency(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
	}
	svc, st, project := newService(t, gh)

	first, err := svc.SyncProject(context.Background(), project, 10)
	if err != nil {
		t.Fatalf("first sync error = %v", err)
	}
	if first.RunsInserted != 100 {
		t.Errorf("first inserted = %d, want 100", first.RunsInserted)
	}
	if len(gh.runRequests[42]) != 2 {
		t.Errorf("first requests = %v, want pages 1 and 2", gh.runRequests[42])
	}

	gh.runRequests = nil
	project = st.projectByName(t, "nsgo-dev/nsgo")
	second, err := svc.SyncProject(context.Background(), project, 10)
	if err != nil {
		t.Fatalf("second sync error = %v", err)
	}
	if len(gh.runRequests[42]) != 1 {
		t.Errorf("second requests = %v, want only page 1", gh.runRequests[42])
	}
	if second.RunsInserted != 0 || second.RunsUpdated != 100 {
		t.Errorf("second inserted=%d updated=%d", second.RunsInserted, second.RunsUpdated)
	}
	if got := len(st.metrics); got != 100 {
		t.Errorf("stored metrics = %d, want 100", got)
	}
}

func TestWorkflowStopsAtPageBudget(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100), pageRuns(1000, 100)}},
	}
	svc, _, project := newService(t, gh)

	result, err := svc.SyncProject(context.Background(), project, 1)
	if err != nil {
		t.Fatalf("SyncProject error = %v", err)
	}
	if result.Status != "budget_exceeded" {
		t.Errorf("status = %q, want budget_exceeded", result.Status)
	}
	if len(gh.runRequests[42]) != 1 {
		t.Errorf("requests = %v, want [1]", gh.runRequests[42])
	}
}

func TestWorkflowFetchesJobsForFailures(t *testing.T) {
	failure := makeRun(2, "failure", baseTime.Add(time.Second))
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {{makeRun(1, "success", baseTime), failure}}},
		jobs: map[int64]*github.JobsPage{
			2: {
				TotalCount: 2,
				Jobs: []github.JobPayload{
					{Name: "build"},
					{Name: "test", Conclusion: ptr("failure")},
				},
				Raw: []json.RawMessage{[]byte(`{"name":"build"}`), []byte(`{"name":"test"}`)},
			},
		},
	}
	svc, st, project := newService(t, gh)

	if _, err := svc.SyncProject(context.Background(), project, 10); err != nil {
		t.Fatalf("SyncProject error = %v", err)
	}
	if gh.jobRequests != 2 {
		t.Errorf("job requests = %d, want 2", gh.jobRequests)
	}
	var failed *model.Metric
	for _, entry := range st.metrics {
		if entry.metric.RunID == 2 {
			metric := entry.metric
			failed = &metric
		}
	}
	if failed == nil {
		t.Fatal("failure metric not stored")
	}
	if failed.WorkflowID != 42 {
		t.Errorf("workflow id = %d, want 42", failed.WorkflowID)
	}
	if failed.JobsTotal == nil || *failed.JobsTotal != 2 || failed.JobsFailed == nil || *failed.JobsFailed != 1 {
		t.Errorf("jobs = %v/%v", failed.JobsTotal, failed.JobsFailed)
	}
}

func TestSyncProjectPersistsProgressOnError(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100), pageRuns(1000, 100)}},
		failPage:  map[int64]int{42: 2},
	}
	svc, st, project := newService(t, gh)

	result, err := svc.SyncProject(context.Background(), project, 10)
	if err == nil {
		t.Fatal("SyncProject error = nil, want failure")
	}
	if result.Status != "failed" || result.Pages != 1 {
		t.Errorf("result = %+v", result)
	}
	stored := st.workflow(t, project.ID, 42)
	// Page 1 is stored, so the next sync resumes at page 2; the watermark stays until the gap below page 1 is read.
	if stored.WatermarkRunID != 0 || stored.BackfillTopRunID != 1100 || stored.BackfillPage != 2 {
		t.Errorf("watermark = %d, backfill = %d from page %d; want 0, 1100 from page 2",
			stored.WatermarkRunID, stored.BackfillTopRunID, stored.BackfillPage)
	}
	if stored.LastSyncedAt == nil {
		t.Error("workflow last_synced_at was not updated")
	}
}

func TestDiscoverOrgIsIdempotent(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{
		{FullName: "nsgo-dev/nsgo"},
		{FullName: "nsgo-dev/archived", Archived: true},
	}}
	svc, st, _ := newService(t, gh)

	if count, err := svc.DiscoverOrg(context.Background(), "nsgo-dev"); err != nil || count != 2 {
		t.Fatalf("DiscoverOrg = %d, %v", count, err)
	}
	if _, err := svc.DiscoverOrg(context.Background(), "nsgo-dev"); err != nil {
		t.Fatalf("second DiscoverOrg error = %v", err)
	}
	projects, _ := st.ListProjects(context.Background())
	if len(projects) != 2 {
		t.Errorf("projects = %d, want 2", len(projects))
	}
	archived := st.projectByName(t, "nsgo-dev/archived")
	if !archived.Archived {
		t.Error("archived project was not marked")
	}
}

func TestSlowSyncDoesNotBlockAPI(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
		sleep:     5 * time.Second,
		started:   make(chan struct{}),
	}
	svc, st, project := newService(t, gh)
	_ = st.UpsertWorkflow(context.Background(), project.ID, 42, "Test", testWorkflow.Path, true)
	_ = st.SetProjectRepo(context.Background(), project.ID, "main", baseTime)
	project = st.projectByName(t, "nsgo-dev/nsgo")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = svc.SyncProject(ctx, project, 10)
	}()

	select {
	case <-gh.started:
	case <-time.After(time.Second):
		t.Fatal("sync did not start")
	}

	server := httptest.NewServer(api.New(st, "").Handler())
	defer server.Close()

	start := time.Now()
	resp, err := http.Get(server.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	resp.Body.Close()
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("/api/status took %v while sync sleeps", elapsed)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("sync did not stop after cancellation")
	}
}

func ptr(value string) *string { return &value }

func TestWorkflowSamplesJobsWithinBudget(t *testing.T) {
	started := baseTime
	completed := baseTime.Add(2 * time.Minute)
	jobs := &github.JobsPage{
		TotalCount: 2,
		Jobs: []github.JobPayload{
			{ID: 1, Name: "test", Status: "completed", Conclusion: ptr("success"), StartedAt: &started, CompletedAt: &completed},
			{ID: 2, Name: "vet", Status: "completed", Conclusion: ptr("success"), StartedAt: &started, CompletedAt: &completed},
		},
	}
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages: map[int64][][]github.RunPayload{42: {
			{makeRun(3, "success", baseTime), makeRun(2, "success", baseTime.Add(-time.Minute)), makeRun(1, "success", baseTime.Add(-2*time.Minute))},
		}},
		jobs: map[int64]*github.JobsPage{1: jobs, 2: jobs, 3: jobs},
	}
	st := newMemStore()
	orgID, _ := st.UpsertOrg(context.Background(), "nsgo-dev")
	project, _ := st.UpsertProject(context.Background(), orgID, 0, "nsgo-dev/nsgo", false)
	svc := ingest.New(gh, st, ingest.Options{
		MaxPages: 10, ProjectTimeout: time.Minute, JobsPerProject: 2, JobTrendDays: 14,
		Now: func() time.Time { return baseTime }, Logf: quietLog,
	})

	if _, err := svc.SyncProject(context.Background(), project, 10); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if gh.jobRequests != 2 {
		t.Errorf("first job requests = %d, want 2", gh.jobRequests)
	}
	if got := len(st.jobs); got != 2 {
		t.Errorf("stored job runs = %d, want 2", got)
	}

	project = st.projectByName(t, "nsgo-dev/nsgo")
	if _, err := svc.SyncProject(context.Background(), project, 10); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if gh.jobRequests != 3 {
		t.Errorf("second job requests = %d, want 3", gh.jobRequests)
	}
	if got := len(st.jobs); got != 3 {
		t.Errorf("stored job runs = %d, want 3", got)
	}

	project = st.projectByName(t, "nsgo-dev/nsgo")
	if _, err := svc.SyncProject(context.Background(), project, 10); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if gh.jobRequests != 3 {
		t.Errorf("third job requests = %d, want no more than 3", gh.jobRequests)
	}
	first := st.jobs["1/1"]
	if len(first) != 2 || first[0].DurationSec != 120 || first[0].WorkflowID != 42 {
		t.Errorf("stored jobs = %+v", first)
	}
}

func orgFake(count int) *fakeGitHub {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{DefaultBranch: "main"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {{makeRun(1, "success", baseTime)}}},
	}
	for i := 1; i <= count; i++ {
		gh.repos = append(gh.repos, github.Repo{FullName: fmt.Sprintf("nsgo-dev/r%02d", i)})
	}
	return gh
}

func (m *memStore) syncedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	synced := 0
	for _, project := range m.projects {
		if project.LastSyncedAt != nil {
			synced++
		}
	}
	return synced
}

func TestRunOnceSyncsNewReposInDiscoveryTick(t *testing.T) {
	gh := orgFake(4)
	st := newMemStore()
	svc := ingest.New(gh, st, ingest.Options{
		ProjectsPerTick: 2, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})
	if got := svc.MaxProjectsPerTick(); got != 8 {
		t.Fatalf("MaxProjectsPerTick = %d, want 2 + 3*2 first-sync slots", got)
	}
	ctx := context.Background()

	if got := len(svc.RunOnce(ctx, []string{"nsgo-dev"})); got != 4 {
		t.Errorf("first tick results = %d, want 4", got)
	}
	if got := st.syncedCount(); got != 4 {
		t.Fatalf("synced after first tick = %d, want 4", got)
	}

	gh.repos = append(gh.repos, github.Repo{FullName: "nsgo-dev/r05"})
	results := svc.RunOnce(ctx, []string{"nsgo-dev"})
	if len(results) != 3 {
		t.Fatalf("second tick results = %d, want 2 round robin + 1 first sync", len(results))
	}
	if st.projectByName(t, "nsgo-dev/r05").LastSyncedAt == nil {
		t.Errorf("new repo was not synced in its discovery tick")
	}
}

func TestRunOnceRetriesLockedFirstSync(t *testing.T) {
	gh := orgFake(3)
	st := newMemStore()
	ctx := context.Background()
	orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")
	locked, _ := st.UpsertProject(ctx, orgID, 0, "nsgo-dev/r01", false)
	_, release, _ := st.AcquireProjectLock(ctx, locked.ID)
	svc := ingest.New(gh, st, ingest.Options{
		ProjectsPerTick: 1, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})

	results := svc.RunOnce(ctx, []string{"nsgo-dev"})
	if len(results) != 3 {
		t.Fatalf("first tick results = %d, want 3", len(results))
	}
	if results[0].ProjectFullName != "nsgo-dev/r01" || results[0].Status != "skipped" {
		t.Errorf("locked project result = %+v, want skipped", results[0])
	}
	if st.projectByName(t, "nsgo-dev/r01").LastSyncedAt != nil {
		t.Errorf("skipped project was marked synced")
	}

	release()
	results = svc.RunOnce(ctx, []string{"nsgo-dev"})
	if len(results) != 2 || results[0].ProjectFullName != "nsgo-dev/r01" || results[0].Status != "done" {
		t.Errorf("second tick results = %+v, want nsgo-dev/r01 done plus one round-robin project", results)
	}
}

func TestRunOnceBurstsFirstSyncsWithinCap(t *testing.T) {
	gh := orgFake(12)
	st := newMemStore()
	svc := ingest.New(gh, st, ingest.Options{
		ProjectsPerTick: 2, FirstSyncsPerTick: 5,
		Now: func() time.Time { return baseTime }, Logf: quietLog,
	})
	if got := svc.MaxProjectsPerTick(); got != 7 {
		t.Fatalf("MaxProjectsPerTick = %d, want 7", got)
	}
	ctx := context.Background()

	if got := len(svc.RunOnce(ctx, []string{"nsgo-dev"})); got != 7 {
		t.Errorf("first tick results = %d, want 7", got)
	}
	if gh.repoCalls != 7 {
		t.Errorf("first tick repo calls = %d, want 7", gh.repoCalls)
	}
	if got := st.syncedCount(); got != 7 {
		t.Errorf("synced after first tick = %d, want 7", got)
	}

	// The round robin keeps its two slots while the five remaining never-synced projects use the first-sync slots.
	results := svc.RunOnce(ctx, []string{"nsgo-dev"})
	if len(results) != 7 {
		t.Fatalf("second tick results = %d, want 7", len(results))
	}
	if results[0].ProjectFullName != "nsgo-dev/r01" || results[1].ProjectFullName != "nsgo-dev/r02" {
		t.Errorf("second tick round robin = %s, %s, want nsgo-dev/r01, nsgo-dev/r02", results[0].ProjectFullName, results[1].ProjectFullName)
	}
	if got := st.syncedCount(); got != 12 {
		t.Errorf("synced after second tick = %d, want 12", got)
	}

	repoCalls := gh.repoCalls
	if got := len(svc.RunOnce(ctx, []string{"nsgo-dev"})); got != 2 {
		t.Errorf("steady tick results = %d, want ProjectsPerTick 2", got)
	}
	if gh.repoCalls != repoCalls {
		t.Errorf("steady tick repo calls = %d, want %d", gh.repoCalls, repoCalls)
	}
}

func TestRunOnceFirstSyncSkipsJobSampling(t *testing.T) {
	gh := orgFake(1)
	gh.pages = map[int64][][]github.RunPayload{42: {{makeRun(1, "failure", baseTime)}}}
	st := newMemStore()
	svc := ingest.New(gh, st, ingest.Options{
		ProjectsPerTick: 1, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})
	ctx := context.Background()

	svc.RunOnce(ctx, []string{"nsgo-dev"})
	if gh.jobRequests != 0 {
		t.Errorf("first sync job requests = %d, want 0", gh.jobRequests)
	}
	if st.projectByName(t, "nsgo-dev/r01").LastSyncedAt == nil {
		t.Fatalf("first sync did not mark the project synced")
	}

	svc.RunOnce(ctx, []string{"nsgo-dev"})
	if gh.jobRequests == 0 {
		t.Errorf("second sync sampled no jobs")
	}
}

func TestRunOnceKeepsRateLimitedFirstSyncQueued(t *testing.T) {
	gh := orgFake(2)
	gh.failWFList = &github.APIError{Status: 403, Message: "API rate limit exceeded", RateLimited: true}
	st := newMemStore()
	svc := ingest.New(gh, st, ingest.Options{
		ProjectsPerTick: 1, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})
	ctx := context.Background()

	for _, result := range svc.RunOnce(ctx, []string{"nsgo-dev"}) {
		if result.Status != "failed" {
			t.Errorf("rate-limited result = %+v, want failed", result)
		}
	}
	if got := st.syncedCount(); got != 0 {
		t.Fatalf("synced after rate-limited tick = %d, want 0", got)
	}

	gh.failWFList = errors.New("boom")
	svc.RunOnce(ctx, []string{"nsgo-dev"})
	if got := st.syncedCount(); got != 2 {
		t.Errorf("synced after failed tick = %d, want 2", got)
	}
}

var buildWorkflow = github.Workflow{ID: 50, Name: "Build", Path: ".github/workflows/build.yml", State: "active"}

// freshProject stores the given workflows as selected and fresh, so a sync skips the workflow refresh.
func freshProject(t *testing.T, st *memStore, project model.Project, workflows ...github.Workflow) model.Project {
	t.Helper()
	ctx := context.Background()
	for _, workflow := range workflows {
		_ = st.UpsertWorkflow(ctx, project.ID, workflow.ID, workflow.Name, workflow.Path, true)
	}
	_ = st.SetProjectRepo(ctx, project.ID, "main", baseTime)
	return st.projectByName(t, project.FullName)
}

func (m *memStore) missingRuns(projectID, from, to int64) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	missing := 0
	for id := from; id <= to; id++ {
		if _, ok := m.metrics[fmt.Sprintf("%d/%d", projectID, id)]; !ok {
			missing++
		}
	}
	return missing
}

func (m *memStore) syncStatuses() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var statuses []string
	for _, run := range m.syncs {
		statuses = append(statuses, run.Kind+":"+run.Status)
	}
	sort.Strings(statuses)
	return statuses
}

func TestSyncRefetchesRunsBelowAFailedPage(t *testing.T) {
	gh := &fakeGitHub{
		honorETag: true,
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100), pageRuns(1000, 100), pageRuns(900, 100)}},
		failPage:  map[int64]int{42: 2},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	_ = st.UpdateWorkflowSync(ctx, project.ID, 42, 900, baseTime)

	if _, err := svc.SyncProject(ctx, project, 3); err == nil {
		t.Fatal("first sync error = nil, want the page 2 failure")
	}
	gh.failPage = nil
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if missing := st.missingRuns(project.ID, 901, 1100); missing != 0 {
		t.Errorf("runs 901..1100 missing after the retry = %d, want 0", missing)
	}
	if got := st.workflow(t, project.ID, 42).WatermarkRunID; got != 1100 {
		t.Errorf("watermark = %d, want 1100", got)
	}
}

func TestBackfillResumesAcrossSyncs(t *testing.T) {
	gh := &fakeGitHub{
		honorETag: true,
		pages: map[int64][][]github.RunPayload{42: {
			pageRuns(1100, 100), pageRuns(1000, 100), pageRuns(900, 100), pageRuns(800, 100),
		}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()

	if _, err := svc.SyncProject(ctx, project, 3); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	gh.runRequests = nil
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if missing := st.missingRuns(project.ID, 701, 1100); missing != 0 {
		t.Errorf("runs missing after the second sync = %d, want 0", missing)
	}
	if got := fmt.Sprint(gh.runRequests[42]); got != "[1 3 4 5]" {
		t.Errorf("second sync pages = %s, want [1 3 4 5]: page 1 unchanged, resume one page above page 4", got)
	}
	if got := st.workflow(t, project.ID, 42).WatermarkRunID; got != 1100 {
		t.Errorf("watermark = %d, want 1100", got)
	}

	gh.runRequests = nil
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if got := fmt.Sprint(gh.runRequests[42]); got != "[1]" {
		t.Errorf("third sync pages = %s, want [1]", got)
	}
}

func TestCLIBackfillReachesRunsBelowFirstSync(t *testing.T) {
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {
			pageRuns(1100, 100), pageRuns(1000, 100), pageRuns(900, 100), pageRuns(800, 100),
		}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()

	if _, err := svc.SyncProject(ctx, project, 1); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if missing := st.missingRuns(project.ID, 701, 1100); missing != 0 {
		t.Errorf("runs missing after the backfill = %d, want 0", missing)
	}
}

func TestETagIsSavedOnlyAfterPageOneIsStored(t *testing.T) {
	gh := &fakeGitHub{
		honorETag: true,
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()

	st.failUpsert = 1060
	if _, err := svc.SyncProject(ctx, project, 3); err == nil {
		t.Fatal("first sync error = nil, want the upsert failure")
	}
	st.failUpsert = 0
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if missing := st.missingRuns(project.ID, 1001, 1100); missing != 0 {
		t.Errorf("runs missing after the retry = %d, want 0", missing)
	}
}

func TestFailedRunJobsAreFetchedOnce(t *testing.T) {
	failure := makeRun(5, "failure", baseTime)
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {{failure}}},
		jobs:  map[int64]*github.JobsPage{5: {TotalCount: 1, Jobs: []github.JobPayload{{ID: 1, Name: "test", Conclusion: ptr("failure")}}}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()

	if _, err := svc.SyncProject(ctx, project, 3); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	gh.pages[42] = [][]github.RunPayload{{makeRun(6, "success", baseTime.Add(time.Minute)), failure}}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if got := gh.jobsByRun[5]; got != 1 {
		t.Errorf("job requests for the stored failure = %d, want 1", got)
	}
}

func TestSlowWorkflowDoesNotStarveLaterWorkflows(t *testing.T) {
	gh := &fakeGitHub{
		hang:  map[int64]bool{50: true},
		pages: map[int64][][]github.RunPayload{42: {{makeRun(1, "success", baseTime)}}},
	}
	st := newMemStore()
	orgID, _ := st.UpsertOrg(context.Background(), "nsgo-dev")
	project, _ := st.UpsertProject(context.Background(), orgID, 0, "nsgo-dev/nsgo", false)
	project = freshProject(t, st, project, buildWorkflow, testWorkflow)
	svc := ingest.New(gh, st, ingest.Options{
		ProjectTimeout: 50 * time.Millisecond, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})

	for i := 0; i < 2; i++ {
		_, _ = svc.SyncProject(context.Background(), st.projectByName(t, project.FullName), 3)
	}
	if len(gh.runRequests[42]) == 0 {
		t.Errorf("Test workflow was never synced behind the hanging Build workflow")
	}
}

func TestRateLimitAfterAnotherErrorKeepsQueuePlace(t *testing.T) {
	gh := &fakeGitHub{
		pageErr: map[int64]error{
			50: errors.New("boom"),
			42: &github.APIError{Status: 403, Message: "API rate limit exceeded", RateLimited: true},
		},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, buildWorkflow, testWorkflow)

	if _, err := svc.SyncProject(context.Background(), project, 3); err == nil {
		t.Fatal("sync error = nil")
	}
	if st.projectByName(t, project.FullName).LastSyncedAt != nil {
		t.Errorf("rate-limited project lost its queue place")
	}
}

func TestRateLimitStopsTheProjectSync(t *testing.T) {
	gh := &fakeGitHub{
		pageErr: map[int64]error{50: &github.APIError{Status: 429, Message: "slow down", RateLimited: true}},
		pages:   map[int64][][]github.RunPayload{42: {{makeRun(1, "success", baseTime)}}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, buildWorkflow, testWorkflow)

	_, _ = svc.SyncProject(context.Background(), project, 3)
	if got := len(gh.runRequests[42]); got != 0 {
		t.Errorf("requests after the rate limit = %d, want 0", got)
	}
}

func TestPageBudgetIsPerProject(t *testing.T) {
	lint := github.Workflow{ID: 51, Name: "Lint", Path: ".github/workflows/lint.yml", State: "active"}
	gh := &fakeGitHub{pages: map[int64][][]github.RunPayload{}}
	for i, id := range []int64{42, 43, 50, 51} {
		top := int64(10000 * (i + 1))
		gh.pages[id] = [][]github.RunPayload{pageRuns(top, 100), pageRuns(top-100, 100), pageRuns(top-200, 100)}
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow, checkWorkflow, buildWorkflow, lint)

	result, _ := svc.SyncProject(context.Background(), project, 3)
	if gh.workflowRequests != 3 {
		t.Errorf("page requests = %d, want the project budget of 3", gh.workflowRequests)
	}
	if result.Status != "budget_exceeded" {
		t.Errorf("status = %q, want budget_exceeded", result.Status)
	}
}

func TestFailedRunKeepsFullJobCount(t *testing.T) {
	jobs := &github.JobsPage{TotalCount: 450}
	for i := 0; i < 300; i++ {
		jobs.Jobs = append(jobs.Jobs, github.JobPayload{ID: int64(i + 1), Name: fmt.Sprintf("shard %d", i)})
	}
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {{makeRun(2, "failure", baseTime)}}},
		jobs:  map[int64]*github.JobsPage{2: jobs},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)

	if _, err := svc.SyncProject(context.Background(), project, 3); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := st.jobTotals[fmt.Sprintf("%d/2", project.ID)]; got != 450 {
		t.Errorf("stored jobs_total = %d, want 450", got)
	}
}

func TestJobRequestsAreCounted(t *testing.T) {
	gh := &fakeGitHub{
		pages:   map[int64][][]github.RunPayload{42: {{makeRun(3, "failure", baseTime), makeRun(2, "failure", baseTime)}}},
		jobsErr: map[int64]error{3: errors.New("boom")},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)

	result, err := svc.SyncProject(context.Background(), project, 3)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	// One runs page, two job listings while paging, and one more attempt at run 3's jobs from the sampler.
	if result.Requests != 4 {
		t.Errorf("requests = %d, want 4", result.Requests)
	}
}

func TestTelemetryFinishesAfterTimeout(t *testing.T) {
	gh := &fakeGitHub{hangRepo: true}
	st := newMemStore()
	orgID, _ := st.UpsertOrg(context.Background(), "nsgo-dev")
	project, _ := st.UpsertProject(context.Background(), orgID, 0, "nsgo-dev/nsgo", false)
	svc := ingest.New(gh, st, ingest.Options{
		ProjectTimeout: 50 * time.Millisecond, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})

	if _, err := svc.SyncProject(context.Background(), project, 3); err == nil {
		t.Fatal("sync error = nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err == nil {
		t.Fatal("discovery error = nil")
	}
	if got := fmt.Sprint(st.syncStatuses()); got != "[discovery:failed project:failed workflows:failed]" {
		t.Errorf("sync rows = %s, want every row finished as failed", got)
	}
}

func TestProjectSyncRowKeepsAnEarlierWorkflowFailure(t *testing.T) {
	gh := &fakeGitHub{
		pages:    map[int64][][]github.RunPayload{42: {pageRuns(1100, 10)}, 43: {pageRuns(2100, 10)}},
		failPage: map[int64]int{43: 1},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow, checkWorkflow)

	// Check syncs first and fails; Test syncs after it and succeeds.
	if _, err := svc.SyncProject(context.Background(), project, 3); err == nil {
		t.Fatal("sync error = nil, want the Check failure")
	}
	if got := fmt.Sprint(st.syncStatuses()); got != "[project:failed workflow:done workflow:failed]" {
		t.Errorf("sync rows = %s, want a failed project row beside both workflow rows", got)
	}
}

func TestRateLimitPausesLaterTicks(t *testing.T) {
	gh := orgFake(3)
	gh.failWFList = &github.APIError{Status: 403, Message: "API rate limit exceeded", RateLimited: true, RetryAfter: 10 * time.Minute}
	st := newMemStore()
	now := baseTime
	svc := ingest.New(gh, st, ingest.Options{
		ProjectsPerTick: 1, Now: func() time.Time { return now }, Logf: quietLog,
	})
	ctx := context.Background()

	svc.RunOnce(ctx, []string{"nsgo-dev"})
	calls := gh.workflowCalls
	if calls > 2 {
		t.Errorf("workflow listings in the rate-limited tick = %d, want at most the two in flight", calls)
	}
	gh.failWFList = nil
	if results := svc.RunOnce(ctx, []string{"nsgo-dev"}); len(results) != 0 || gh.workflowCalls != calls {
		t.Errorf("tick inside Retry-After synced %d projects with %d listings", len(results), gh.workflowCalls-calls)
	}
	if got := st.syncedCount(); got != 0 {
		t.Errorf("projects that lost their queue place = %d, want 0", got)
	}

	now = baseTime.Add(11 * time.Minute)
	svc.RunOnce(ctx, []string{"nsgo-dev"})
	if got := st.syncedCount(); got != 3 {
		t.Errorf("synced after the pause = %d, want 3", got)
	}
}

func TestRunningRunBelowTheStopPageGetsItsFinalStatus(t *testing.T) {
	running := makeRun(850, "", baseTime)
	running.Status, running.Conclusion = "in_progress", nil
	page3 := pageRuns(900, 100)
	page3[50] = running
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {pageRuns(1100, 100), pageRuns(1000, 100), page3}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 10); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// 150 newer runs push run 850 below the pages the next sync reads, and it finishes meanwhile.
	gh.pages[42] = [][]github.RunPayload{pageRuns(1250, 100), pageRuns(1150, 100)}
	gh.runs = map[int64]github.RunPayload{850: makeRun(850, "success", baseTime)}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if got := st.metrics[fmt.Sprintf("%d/850", project.ID)].metric; got.Status != "completed" || got.Conclusion != "success" {
		t.Errorf("run 850 = %s/%s, want completed/success", got.Status, got.Conclusion)
	}
	if fmt.Sprint(gh.getRuns) != "[850]" {
		t.Errorf("GetRun calls = %v, want only the unfinished run", gh.getRuns)
	}
}

func TestRerunBelowTheStopPageIsRefreshed(t *testing.T) {
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {pageRuns(1100, 100), {makeRun(850, "failure", baseTime)}}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 10); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// Run 850 is re-run: GitHub lists it as running, then it passes.
	rerun := makeRun(850, "", baseTime)
	rerun.Status, rerun.Conclusion, rerun.WorkflowID = "in_progress", nil, 42
	gh.running = []github.RunPayload{rerun}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	gh.running = nil
	gh.runs = map[int64]github.RunPayload{850: makeRun(850, "success", baseTime)}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if got := st.metrics[fmt.Sprintf("%d/850", project.ID)].metric.Conclusion; got != "success" {
		t.Errorf("re-run conclusion = %q, want success", got)
	}
}

func TestReRunOfAnAttemptLastSeenRunningKeepsItsFailure(t *testing.T) {
	// Earlier attempts are read only for attempts started within the store's horizon, so the run is recent.
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	running := makeRun(900, "", start)
	running.Status, running.Conclusion, running.RunAttempt = "in_progress", nil, 1
	gh := &fakeGitHub{pages: map[int64][][]github.RunPayload{42: {{running}}}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 10); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// Attempt 1 fails and is re-run before the next sync, which sees attempt 2 passed.
	failedAt := start.Add(3 * time.Minute)
	failed := makeRun(900, "failure", start)
	failed.RunAttempt, failed.UpdatedAt = 1, failedAt
	passed := makeRun(900, "success", start)
	passed.RunAttempt, passed.UpdatedAt = 2, start.Add(20*time.Minute)
	gh.mu.Lock()
	gh.pages = map[int64][][]github.RunPayload{42: {{passed}}}
	gh.attempts = map[int64]map[int]github.RunPayload{900: {1: failed}}
	gh.mu.Unlock()
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	entry := st.metrics[fmt.Sprintf("%d/900", project.ID)]
	if entry.metric.Conclusion != "success" || entry.priorConclusion != "failure" || entry.priorAt == nil || !entry.priorAt.Equal(failedAt) || len(entry.priorWanted) != 0 {
		t.Errorf("run 900 = %s, prior %q at %v (wanted %v); want the passed re-run with attempt 1's failure as prior", entry.metric.Conclusion, entry.priorConclusion, entry.priorAt, entry.priorWanted)
	}
	if fmt.Sprint(gh.getAttempts) != "[900/1]" {
		t.Errorf("attempt reads = %v, want attempt 1 of run 900 once", gh.getAttempts)
	}

	// Answered, it is not read again.
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if fmt.Sprint(gh.getAttempts) != "[900/1]" {
		t.Errorf("attempt reads = %v, want no new read", gh.getAttempts)
	}
}

func TestUnreadableEarlierAttemptWaitsBehindOthers(t *testing.T) {
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	gh := &fakeGitHub{pages: map[int64][][]github.RunPayload{42: {{}}}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 10); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// Run 901 is first seen on attempt 4, run 900 on attempt 2; GitHub fails to answer for run 901.
	stuck := makeRun(901, "success", start)
	stuck.RunAttempt = 4
	fresh := makeRun(900, "success", start.Add(-time.Minute))
	fresh.RunAttempt = 2
	failed := makeRun(900, "failure", start.Add(-time.Minute))
	failed.RunAttempt = 1
	gh.mu.Lock()
	gh.pages = map[int64][][]github.RunPayload{42: {{stuck, fresh}}}
	gh.attempts = map[int64]map[int]github.RunPayload{900: {1: failed}}
	gh.attemptErrs = map[int64]error{901: &github.APIError{Status: 502, Message: "Bad Gateway"}}
	gh.mu.Unlock()
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil && !strings.Contains(err.Error(), "Bad Gateway") {
		t.Fatalf("second sync: %v", err)
	}
	// One failed read of run 901 skips its other attempts in this sync, and run 900 is still read.
	reads := append([]string{}, gh.getAttempts...)
	sort.Strings(reads)
	if fmt.Sprint(reads) != "[900/1 901/1]" {
		t.Errorf("attempt reads = %v, want one try of run 901 and attempt 1 of run 900", gh.getAttempts)
	}
	if entry := st.metrics[fmt.Sprintf("%d/900", project.ID)]; entry.priorConclusion != "failure" {
		t.Errorf("run 900 prior = %q, want attempt 1's failure", entry.priorConclusion)
	}
	if entry := st.metrics[fmt.Sprintf("%d/901", project.ID)]; fmt.Sprint(entry.priorWanted) != "[1 2 3]" || entry.failedSeq == 0 {
		t.Errorf("run 901 wanted %v (failed %d), want attempts 1 to 3 still wanted and the run deferred", entry.priorWanted, entry.failedSeq)
	}

	// A re-run seen later goes ahead of the deferred run.
	rerun := makeRun(902, "success", start.Add(-2*time.Hour))
	rerun.RunAttempt = 2
	gh.mu.Lock()
	gh.pages = map[int64][][]github.RunPayload{42: {{stuck, fresh, rerun}}}
	gh.getAttempts = nil
	gh.mu.Unlock()
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil && !strings.Contains(err.Error(), "Bad Gateway") {
		t.Fatalf("third sync: %v", err)
	}
	if len(gh.getAttempts) == 0 || gh.getAttempts[0] != "902/1" {
		t.Errorf("attempt reads = %v, want run 902 read before the deferred run 901", gh.getAttempts)
	}
}

func TestDiscoverOrgFollowsRenames(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{{ID: 7, FullName: "nsgo-dev/foo"}}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	before := st.projectByName(t, "nsgo-dev/foo")

	gh.repos = []github.Repo{{ID: 7, FullName: "nsgo-dev/bar"}}
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg after rename: %v", err)
	}
	projects, _ := st.ListProjects(ctx)
	// newService already created nsgo-dev/nsgo.
	if len(projects) != 2 {
		t.Errorf("projects = %d, want 2: the renamed repository must stay one project", len(projects))
	}
	if after := st.projectByName(t, "nsgo-dev/bar"); after.ID != before.ID {
		t.Errorf("renamed project id = %d, want %d", after.ID, before.ID)
	}
}

func TestFailedRunDurationExcludesQueueTime(t *testing.T) {
	created := time.Date(2026, 12, 7, 11, 24, 35, 0, time.UTC)
	jobStart := created.Add(2 * time.Hour)
	jobEnd := jobStart.Add(18 * time.Minute)
	run := makeRun(2, "failure", created)
	run.UpdatedAt = jobEnd
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {{run}}},
		jobs: map[int64]*github.JobsPage{2: {TotalCount: 1, Jobs: []github.JobPayload{
			{ID: 1, Name: "test", Status: "completed", Conclusion: ptr("failure"), StartedAt: &jobStart, CompletedAt: &jobEnd},
		}}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	if _, err := svc.SyncProject(context.Background(), project, 3); err != nil {
		t.Fatalf("sync: %v", err)
	}
	metric := st.metrics[fmt.Sprintf("%d/2", project.ID)].metric
	if metric.DurationSec != 18*60 || metric.StartedAt == nil || !metric.StartedAt.Equal(jobStart) {
		t.Errorf("duration = %ds from %v, want %ds from the first job start", metric.DurationSec, metric.StartedAt, 18*60)
	}
}

func TestReRunDurationIgnoresJobsOfEarlierAttempts(t *testing.T) {
	created := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	firstEnd := created.Add(10 * time.Minute)
	rerunStart := created.Add(6 * time.Hour)
	jobStart := rerunStart.Add(time.Minute)
	jobEnd := jobStart.Add(8 * time.Minute)
	run := makeRun(2, "failure", created)
	// GitHub's run_started_at is the start of the latest attempt; "Re-run failed jobs" keeps the passing build job of attempt 1.
	run.RunStartedAt, run.UpdatedAt = &rerunStart, jobEnd
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {{run}}},
		jobs: map[int64]*github.JobsPage{2: {TotalCount: 2, Jobs: []github.JobPayload{
			{ID: 1, Name: "build", Status: "completed", Conclusion: ptr("success"), StartedAt: &created, CompletedAt: &firstEnd},
			{ID: 2, Name: "test", Status: "completed", Conclusion: ptr("failure"), StartedAt: &jobStart, CompletedAt: &jobEnd},
		}}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	if _, err := svc.SyncProject(context.Background(), project, 3); err != nil {
		t.Fatalf("sync: %v", err)
	}
	metric := st.metrics[fmt.Sprintf("%d/2", project.ID)].metric
	if metric.DurationSec != 8*60 || metric.StartedAt == nil || !metric.StartedAt.Equal(jobStart) {
		t.Errorf("duration = %ds from %v, want %ds from the re-run's first job start", metric.DurationSec, metric.StartedAt, 8*60)
	}
}

func TestMultiPageJobListingIsCounted(t *testing.T) {
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {{makeRun(2, "failure", baseTime)}}},
		jobs:  map[int64]*github.JobsPage{2: {TotalCount: 250, Requests: 3}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	result, err := svc.SyncProject(context.Background(), project, 3)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Requests != 4 {
		t.Errorf("requests = %d, want 1 runs page + 3 jobs pages", result.Requests)
	}
}

func TestDiscoverOrgStoresGitHubSpellingOfLogin(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{{ID: 1, FullName: "nsgo-dev/nsgo"}}}
	svc, st, _ := newService(t, gh)

	if _, err := svc.DiscoverOrg(context.Background(), "NSGO-Dev"); err != nil {
		t.Fatalf("DiscoverOrg error = %v", err)
	}
	if _, typed := st.organizations["NSGO-Dev"]; typed {
		t.Error("DiscoverOrg stored the typed spelling NSGO-Dev as an org")
	}
	if got := st.projectByName(t, "nsgo-dev/nsgo").OrgLogin; got != "nsgo-dev" {
		t.Errorf("project org = %q, want nsgo-dev", got)
	}
}

func TestResolveProjectUsesGitHubSpellingAndState(t *testing.T) {
	gh := &fakeGitHub{repoInfo: github.RepoInfo{ID: 7, FullName: "nsgo-dev/old-repo", Archived: true}}
	svc, st, _ := newService(t, gh)
	orgID, _ := st.UpsertOrg(context.Background(), "nsgo-dev")
	if _, err := st.UpsertProject(context.Background(), orgID, 7, "nsgo-dev/old-repo", true); err != nil {
		t.Fatal(err)
	}

	project, err := svc.ResolveProject(context.Background(), "NSGo-Dev/Old-Repo")
	if err != nil {
		t.Fatalf("ResolveProject error = %v", err)
	}
	if project.FullName != "nsgo-dev/old-repo" || project.OrgLogin != "nsgo-dev" {
		t.Errorf("project = %s in %s, want nsgo-dev/old-repo in nsgo-dev", project.FullName, project.OrgLogin)
	}
	if !project.Archived || !st.projectByName(t, "nsgo-dev/old-repo").Archived {
		t.Error("ResolveProject un-archived an archived repository")
	}
	if len(st.organizations) != 1 || len(st.projects) != 2 {
		t.Errorf("orgs = %d, projects = %d, want no new rows", len(st.organizations), len(st.projects))
	}
}

func TestResolveProjectRejectsMalformedNames(t *testing.T) {
	for _, name := range []string{"nsgo-dev", "nsgo-dev/", "/repo", "a/b/c", "owner//x", "owner/re po", "../meta", "./x", "owner/..", "owner/."} {
		svc, st, _ := newService(t, &fakeGitHub{})
		if _, err := svc.ResolveProject(context.Background(), name); err == nil {
			t.Errorf("ResolveProject(%q) error = nil, want invalid name", name)
		}
		if len(st.projects) != 1 || len(st.organizations) != 1 {
			t.Errorf("ResolveProject(%q) left %d projects and %d orgs, want the 1 and 1 newService made", name, len(st.projects), len(st.organizations))
		}
	}
}

func TestDiscoverOrgKeepsHistoryOfADeletedRepoFromItsSuccessor(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{{ID: 1, FullName: "nsgo-dev/x"}}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	old := st.projectByName(t, "nsgo-dev/x")
	if _, err := st.UpsertRun(ctx, old.ID, []byte(`{"id":9}`), nil, model.Metric{RunID: 9, CreatedAt: baseTime}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}

	// nsgo-dev/x was deleted and a new repository took its name.
	gh.repos = []github.Repo{{ID: 2, FullName: "nsgo-dev/x"}}
	gh.repoErrs = map[string]error{"nsgo-dev/x#" + fmt.Sprint(old.ID): &github.APIError{Status: 404, Message: "Not Found"}}
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("second DiscoverOrg: %v", err)
	}
	successor := st.projectByName(t, "nsgo-dev/x")
	if successor.ID == old.ID || successor.GitHubID != 2 {
		t.Errorf("nsgo-dev/x = %+v; want a new project for github id 2, not project %d", successor, old.ID)
	}
	if _, kept := st.projects[old.ID]; kept {
		t.Errorf("project %d of the deleted repository was kept", old.ID)
	}
	if _, kept := st.metrics[fmt.Sprintf("%d/9", successor.ID)]; kept {
		t.Error("the new repository carries the deleted repository's run")
	}
}

func TestDiscoverOrgRemovesReposThatAreNoLongerPublic(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{
		{ID: 1, FullName: "nsgo-dev/nsgo"},
		{ID: 2, FullName: "nsgo-dev/secret"},
		{ID: 3, FullName: "nsgo-dev/gone"},
		{ID: 4, FullName: "nsgo-dev/flaky"},
		{ID: 5, FullName: "nsgo-dev/unknown"},
	}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	secret := st.projectByName(t, "nsgo-dev/secret")
	if _, err := st.UpsertRun(ctx, secret.ID, []byte(`{"id":9}`), nil, model.Metric{RunID: 9, DisplayTitle: "private title", CreatedAt: baseTime}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}

	// secret was made private and gone was deleted or moved out of sight; flaky is still public and unknown cannot be checked right now, so both stay.
	gh.repos = []github.Repo{{ID: 1, FullName: "nsgo-dev/nsgo"}}
	gh.reposByName = map[string]github.RepoInfo{
		"nsgo-dev/secret": {ID: 2, FullName: "nsgo-dev/secret", Private: true, Visibility: "private"},
		"nsgo-dev/flaky":  {ID: 4, FullName: "nsgo-dev/flaky", Visibility: "public"},
	}
	gh.repoErrs = map[string]error{
		"nsgo-dev/gone":    &github.APIError{Status: 404, Message: "Not Found"},
		"nsgo-dev/unknown": &github.APIError{Status: 502, Message: "Bad Gateway"},
	}
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("second DiscoverOrg: %v", err)
	}
	for _, name := range []string{"nsgo-dev/secret", "nsgo-dev/gone"} {
		if _, ok := st.byName[name]; ok {
			t.Errorf("%s is still stored and synced after it stopped being public", name)
		}
	}
	if st.missingRuns(secret.ID, 9, 9) != 1 {
		t.Error("the run of the repository made private is still stored")
	}
	for _, name := range []string{"nsgo-dev/nsgo", "nsgo-dev/flaky", "nsgo-dev/unknown"} {
		st.projectByName(t, name)
	}
}

func TestDiscoverOrgSkipsDisabledRepos(t *testing.T) {
	// GitHub keeps a repository blocked by a DMCA takedown or disabled for a terms-of-service violation in the org listing, marked disabled, while every request for it answers 451 or 403. Storing it would add it as a new project on every discovery only for its first sync to remove it again.
	gh := &fakeGitHub{repos: []github.Repo{
		{ID: 1, FullName: "yldm-tech/app"},
		{ID: 2, FullName: "yldm-tech/Java", Disabled: true},
		{ID: 3, FullName: "yldm-tech/later"},
	}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	count, err := svc.DiscoverOrg(ctx, "yldm-tech")
	if err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	if count != 2 {
		t.Errorf("DiscoverOrg count = %d, want the 2 repositories that are not disabled", count)
	}
	if _, ok := st.byName["yldm-tech/Java"]; ok {
		t.Error("the disabled repository was stored")
	}
	st.projectByName(t, "yldm-tech/app")
	later := st.projectByName(t, "yldm-tech/later")
	if _, err := st.UpsertRun(ctx, later.ID, []byte(`{"id":7}`), nil, model.Metric{RunID: 7, DisplayTitle: "blocked title", CreatedAt: baseTime}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}

	// later is blocked after it was stored: it is removed as soon as GitHub confirms it, and a later discovery does not bring it back.
	gh.repos[2].Disabled = true
	gh.repoErrs = map[string]error{
		"yldm-tech/Java":  &github.APIError{Status: 451, Message: "Repository access blocked"},
		"yldm-tech/later": &github.APIError{Status: 451, Message: "Repository access blocked"},
	}
	for i := 0; i < 2; i++ {
		if _, err := svc.DiscoverOrg(ctx, "yldm-tech"); err != nil {
			t.Fatalf("DiscoverOrg %d: %v", i+2, err)
		}
		for _, name := range []string{"yldm-tech/Java", "yldm-tech/later"} {
			if _, ok := st.byName[name]; ok {
				t.Errorf("discovery %d: %s is stored", i+2, name)
			}
		}
	}
	if st.missingRuns(later.ID, 7, 7) != 1 {
		t.Error("the run of the repository blocked after it was stored is still stored")
	}
	st.projectByName(t, "yldm-tech/app")
}

func TestResolveProjectRejectsPrivateRepos(t *testing.T) {
	gh := &fakeGitHub{repoInfo: github.RepoInfo{ID: 9, FullName: "nsgo-dev/secret", Private: true, Visibility: "private"}}
	svc, st, _ := newService(t, gh)
	if _, err := svc.ResolveProject(context.Background(), "nsgo-dev/secret"); err == nil {
		t.Error("ResolveProject error = nil, want a private repository to be refused")
	}
	if len(st.projects) != 1 {
		t.Errorf("projects = %d, want only the 1 newService made", len(st.projects))
	}
}

func TestSyncRemovesProjectThatWentPrivate(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{ID: 1, FullName: "nsgo-dev/nsgo", Private: true, Visibility: "private"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
	}
	svc, st, project := newService(t, gh)
	ctx := context.Background()
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":9}`), nil, model.Metric{RunID: 9, CreatedAt: baseTime}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	result, err := svc.SyncProject(ctx, project, 3)
	if err != nil {
		t.Fatalf("SyncProject: %v", err)
	}
	if result.Status != "removed" {
		t.Errorf("status = %q, want removed", result.Status)
	}
	if _, ok := st.byName["nsgo-dev/nsgo"]; ok {
		t.Error("the project made private is still stored")
	}
	if st.missingRuns(project.ID, 9, 9) != 1 {
		t.Error("the run of the project made private is still stored")
	}
	if gh.workflowRequests != 0 {
		t.Errorf("runs requests = %d, want none for a private repository", gh.workflowRequests)
	}
}

// newPrivateService is newService for an instance with Options.AllowPrivate, which stores private repositories behind an access gate.
func newPrivateService(t *testing.T, gh github.Client) (*ingest.Service, *memStore) {
	t.Helper()
	st := newMemStore()
	svc := ingest.New(gh, st, ingest.Options{
		MaxPages:        10,
		ProjectTimeout:  time.Minute,
		ProjectsPerTick: 6,
		JobsPerSync:     20,
		AllowPrivate:    true,
		Now:             func() time.Time { return baseTime },
		Logf:            quietLog,
	})
	return svc, st
}

func TestDiscoverOrgListsPublicReposOnlyByDefault(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{{ID: 1, FullName: "nsgo-dev/nsgo"}}}
	svc, _, _ := newService(t, gh)
	if _, err := svc.DiscoverOrg(context.Background(), "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	if len(gh.listedPrivate) != 1 || gh.listedPrivate[0] {
		t.Errorf("ListOrgRepos includePrivate = %v, want one listing of public repositories", gh.listedPrivate)
	}
}

func TestAllowPrivateStoresSyncsAndKeepsPrivateRepos(t *testing.T) {
	gh := &fakeGitHub{
		repos: []github.Repo{
			{ID: 1, FullName: "everyapi-ai/everyapi"},
			{ID: 2, FullName: "everyapi-ai/web"},
			{ID: 3, FullName: "everyapi-ai/gone"},
		},
		repoInfo:  github.RepoInfo{ID: 1, FullName: "everyapi-ai/everyapi", Private: true, Visibility: "private"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
	}
	svc, st := newPrivateService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "everyapi-ai"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	if len(gh.listedPrivate) != 1 || !gh.listedPrivate[0] {
		t.Errorf("ListOrgRepos includePrivate = %v, want one listing that includes private repositories", gh.listedPrivate)
	}

	// A private repository is synced and its runs are stored, not refused.
	project := st.projectByName(t, "everyapi-ai/everyapi")
	result, err := svc.SyncProject(ctx, project, 3)
	if err != nil {
		t.Fatalf("SyncProject: %v", err)
	}
	if result.Status == "removed" || result.Status == "failed" {
		t.Fatalf("status = %q (%s), want a private repository synced", result.Status, result.Error)
	}
	if result.RunsInserted == 0 {
		t.Error("no runs of the private repository were stored")
	}

	// web drops out of the listing while GitHub still answers it as private: it stays. gone was deleted: it is removed as before.
	gh.repos = gh.repos[:1]
	gh.reposByName = map[string]github.RepoInfo{
		"everyapi-ai/web": {ID: 2, FullName: "everyapi-ai/web", Private: true, Visibility: "private"},
	}
	gh.repoErrs = map[string]error{"everyapi-ai/gone": &github.APIError{Status: 404, Message: "Not Found"}}
	if _, err := svc.DiscoverOrg(ctx, "everyapi-ai"); err != nil {
		t.Fatalf("second DiscoverOrg: %v", err)
	}
	st.projectByName(t, "everyapi-ai/everyapi")
	st.projectByName(t, "everyapi-ai/web")
	if _, ok := st.byName["everyapi-ai/gone"]; ok {
		t.Error("the deleted repository is still stored")
	}
}

func TestAllowPrivateResolvesPrivateRepos(t *testing.T) {
	gh := &fakeGitHub{repoInfo: github.RepoInfo{ID: 9, FullName: "everyapi-ai/secret", Private: true, Visibility: "private"}}
	svc, st := newPrivateService(t, gh)
	project, err := svc.ResolveProject(context.Background(), "everyapi-ai/secret")
	if err != nil {
		t.Fatalf("ResolveProject: %v", err)
	}
	if project.FullName != "everyapi-ai/secret" {
		t.Errorf("FullName = %q, want everyapi-ai/secret", project.FullName)
	}
	st.projectByName(t, "everyapi-ai/secret")
}

func TestSyncErrorsDoNotPublishInternalDetails(t *testing.T) {
	const secret = "failed to connect to user=ci_status database=ci_status: 10.1.2.3:5432"
	gh := &fakeGitHub{
		pages:   map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
		pageErr: map[int64]error{43: &github.APIError{Status: 502, Message: "Bad Gateway"}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow, checkWorkflow)
	st.failUpsert, st.upsertErr = 1060, errors.New(secret)
	result, err := svc.SyncProject(context.Background(), project, 3)
	if err == nil {
		t.Fatal("SyncProject error = nil, want the store failure")
	}
	if strings.Contains(result.Error, "10.1.2.3") || !strings.Contains(result.Error, "Bad Gateway") {
		t.Errorf("result error = %q, want GitHub's error and no database details", result.Error)
	}

	gh.failRepo = errors.New("dial tcp 10.1.2.3:443: connect: connection refused")
	if _, err := svc.DiscoverOrg(context.Background(), "nsgo-dev"); err == nil {
		t.Fatal("DiscoverOrg error = nil, want the listing failure")
	}

	server := httptest.NewServer(api.New(st, "").Handler())
	defer server.Close()
	for _, path := range []string{"/api/syncs", "/api/projects"} {
		resp, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		var body json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		resp.Body.Close()
		if strings.Contains(string(body), "10.1.2.3") {
			t.Errorf("%s publishes the internal address 10.1.2.3", path)
		}
	}
}

func TestRunsGoneFromGitHubDoNotBlockUnfinishedRuns(t *testing.T) {
	gh := &fakeGitHub{pages: map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	// Six runs stored as running were deleted on GitHub since; they were read before run 850, so they come first in the queue.
	for _, id := range []int64{801, 802, 803, 804, 805, 806, 850} {
		run := makeRun(id, "", baseTime)
		run.Status, run.Conclusion = "in_progress", nil
		if _, err := st.UpsertRun(ctx, project.ID, run.Raw, nil, model.Metric{RunID: id, WorkflowID: 42, Status: "in_progress", CreatedAt: baseTime}); err != nil {
			t.Fatalf("UpsertRun: %v", err)
		}
	}
	gh.runs = map[int64]github.RunPayload{850: makeRun(850, "success", baseTime)}
	for i := 0; i < 2; i++ {
		if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
			t.Fatalf("sync %d: %v", i, err)
		}
	}
	if got := st.metrics[fmt.Sprintf("%d/850", project.ID)].metric; got.Status != "completed" || got.Conclusion != "success" {
		t.Errorf("run 850 = %s/%s, want completed/success", got.Status, got.Conclusion)
	}
	if missing := st.missingRuns(project.ID, 801, 806); missing != 6 {
		t.Errorf("runs GitHub no longer has still stored: %d of 6 removed", missing)
	}
}

func TestDiscoverOrgRemovesMovedAndDuplicateRepos(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{
		{ID: 1, FullName: "nsgo-dev/nsgo"},
		{ID: 5, FullName: "nsgo-dev/moved"},
	}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	// A rename before ids were stored left nsgo-dev/old without an id next to nsgo-dev/new, which holds it.
	orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")
	if _, err := st.UpsertProject(ctx, orgID, 0, "nsgo-dev/old", false); err != nil {
		t.Fatal(err)
	}

	// moved was transferred to another org and old was renamed to new; GitHub answers both old names through its redirect with a public repository.
	gh.repos = []github.Repo{{ID: 1, FullName: "nsgo-dev/nsgo"}, {ID: 7, FullName: "nsgo-dev/new"}}
	gh.reposByName = map[string]github.RepoInfo{
		"nsgo-dev/moved": {ID: 5, FullName: "elsewhere/moved", Visibility: "public"},
		"nsgo-dev/old":   {ID: 7, FullName: "nsgo-dev/new", Visibility: "public"},
	}
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("second DiscoverOrg: %v", err)
	}
	for _, name := range []string{"nsgo-dev/moved", "nsgo-dev/old"} {
		if _, ok := st.byName[name]; ok {
			t.Errorf("%s is still stored and synced", name)
		}
	}
	for _, name := range []string{"nsgo-dev/nsgo", "nsgo-dev/new"} {
		st.projectByName(t, name)
	}
}

func TestSyncRemovesProjectTransferredToAnotherOrg(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{ID: 9, FullName: "elsewhere/tool", Visibility: "public"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
	}
	svc, st, project := newService(t, gh)
	ctx := context.Background()
	project, err := st.UpsertProject(ctx, project.OrgID, 9, "nsgo-dev/tool", false)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.SyncProject(ctx, project, 3)
	if err != nil {
		t.Fatalf("SyncProject: %v", err)
	}
	if result.Status != "removed" {
		t.Errorf("status = %q, want removed", result.Status)
	}
	if _, ok := st.byName["nsgo-dev/tool"]; ok {
		t.Error("the transferred project is still stored")
	}
	if gh.workflowRequests != 0 {
		t.Errorf("runs requests = %d, want none for a repository of another org", gh.workflowRequests)
	}
}

func TestSyncFollowsRenameWithinTheOrg(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{ID: 9, FullName: "nsgo-dev/tool-next", Visibility: "public"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 100)}},
	}
	svc, st, project := newService(t, gh)
	ctx := context.Background()
	project, err := st.UpsertProject(ctx, project.OrgID, 9, "nsgo-dev/tool", false)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.SyncProject(ctx, project, 3)
	if err != nil {
		t.Fatalf("SyncProject: %v", err)
	}
	if result.Status != "done" {
		t.Errorf("status = %q, want done", result.Status)
	}
	if renamed := st.projectByName(t, "nsgo-dev/tool-next"); renamed.ID != project.ID {
		t.Errorf("renamed project id = %d, want %d", renamed.ID, project.ID)
	}
}

func TestQueuedRerunBelowTheStopPageIsRefreshed(t *testing.T) {
	gh := &fakeGitHub{
		pages: map[int64][][]github.RunPayload{42: {pageRuns(1100, 100), {makeRun(850, "failure", baseTime)}}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 10); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// Run 850 is re-run and still waits for a runner when the project is synced, then it passes.
	rerun := makeRun(850, "", baseTime)
	rerun.Status, rerun.Conclusion, rerun.WorkflowID = "queued", nil, 42
	gh.queued = []github.RunPayload{rerun}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	gh.queued = nil
	gh.runs = map[int64]github.RunPayload{850: makeRun(850, "success", baseTime)}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if got := st.metrics[fmt.Sprintf("%d/850", project.ID)].metric.Conclusion; got != "success" {
		t.Errorf("re-run conclusion = %q, want success", got)
	}
}

// runsPages splits run ids, newest first, into pages of 100 runs.
func runsPages(ids []int64) [][]github.RunPayload {
	var pages [][]github.RunPayload
	for i, id := range ids {
		if i%100 == 0 {
			pages = append(pages, nil)
		}
		pages[len(pages)-1] = append(pages[len(pages)-1], makeRun(id, "success", baseTime.Add(-time.Duration(i)*time.Second)))
	}
	return pages
}

func idsDown(from, to int64, skip ...int64) []int64 {
	skipped := map[int64]bool{}
	for _, id := range skip {
		skipped[id] = true
	}
	var ids []int64
	for id := from; id >= to; id-- {
		if !skipped[id] {
			ids = append(ids, id)
		}
	}
	return ids
}

func TestJobSamplingDropsRunsGitHubNoLongerHas(t *testing.T) {
	gh := &fakeGitHub{pages: map[int64][][]github.RunPayload{42: {{makeRun(1, "success", baseTime)}}}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	// Six failed runs were stored and then deleted on GitHub before their jobs were read.
	gh.jobsErr = map[int64]error{}
	for id := int64(101); id <= 106; id++ {
		if _, err := st.UpsertRun(ctx, project.ID, []byte(`{}`), nil, model.Metric{RunID: id, WorkflowID: 42, Status: "completed", Conclusion: "failure", CreatedAt: baseTime.Add(time.Duration(id) * time.Second)}); err != nil {
			t.Fatalf("UpsertRun: %v", err)
		}
		gh.jobsErr[id] = &github.APIError{Status: 404, Message: "Not Found"}
	}
	for i := 0; i < 2; i++ {
		if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
			t.Fatalf("sync %d: %v", i, err)
		}
	}
	if missing := st.missingRuns(project.ID, 101, 106); missing != 6 {
		t.Errorf("deleted runs dropped = %d of 6", missing)
	}
	if got := gh.jobsByRun[101]; got != 1 {
		t.Errorf("job requests for deleted run 101 = %d, want 1", got)
	}
	if got := gh.jobsByRun[1]; got != 1 {
		t.Errorf("job requests for run 1 = %d, want it sampled once the deleted runs are gone", got)
	}
}

func TestCatchUpDoesNotSkipRunsPulledUpByADeletion(t *testing.T) {
	gh := &fakeGitHub{honorETag: true, pages: map[int64][][]github.RunPayload{42: runsPages(idsDown(1100, 601))}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 3); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	// Run 950 on page 2 is deleted, so run 800 moves from page 4 to page 3; page 1 is unchanged.
	gh.pages[42] = runsPages(idsDown(1100, 601, 950))
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 10); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if missing := st.missingRuns(project.ID, 601, 1100); missing != 0 {
		t.Errorf("runs missing after the catch-up = %d, want 0", missing)
	}
}

func TestCatchUpMovesForwardOnATightPageBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		budget    int
		top       int64 // the newest run when the catch-up starts; the listing stays within GitHub's 1000-run window
		newPerRun int64 // runs added on top before each later sync; 0 leaves page 1 unchanged (a 304)
	}{
		{name: "one page, page 1 unchanged", budget: 1, top: 1000},
		{name: "two pages, page 1 changed", budget: 2, top: 600, newPerRun: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := tc.top
			gh := &fakeGitHub{honorETag: true, pages: map[int64][][]github.RunPayload{42: runsPages(idsDown(top, 1))}}
			svc, st, project := newService(t, gh)
			project = freshProject(t, st, project, testWorkflow)
			ctx := context.Background()
			if _, err := svc.SyncProject(ctx, project, tc.budget); err != nil {
				t.Fatalf("first sync: %v", err)
			}
			last := st.workflow(t, project.ID, 42).BackfillPage
			for i := 0; i < 30 && last != 0; i++ {
				if tc.newPerRun > 0 {
					top += tc.newPerRun
					gh.pages[42] = runsPages(idsDown(top, 1))
				}
				if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), tc.budget); err != nil {
					t.Fatalf("sync %d: %v", i+2, err)
				}
				page := st.workflow(t, project.ID, 42).BackfillPage
				if page != 0 && page <= last {
					t.Fatalf("sync %d left backfill_page at %d (was %d), want it to move forward", i+2, page, last)
				}
				last = page
			}
			if last != 0 {
				t.Fatalf("catch-up unfinished after 30 syncs, backfill_page = %d", last)
			}
			if missing := st.missingRuns(project.ID, 1, top); missing != 0 {
				t.Errorf("runs missing after the catch-up = %d, want 0", missing)
			}
		})
	}
}

func TestProjectMovedAsideIsFoundByItsRepositoryID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		byID   map[int64]github.RepoInfo
		status string
	}{
		{name: "renamed", byID: map[int64]github.RepoInfo{100: {ID: 100, FullName: "someuser/x-legacy", Visibility: "public"}}, status: "done"},
		{name: "gone", status: "removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := &fakeGitHub{
				repoInfo:  github.RepoInfo{ID: 200, FullName: "someuser/x", Visibility: "public"},
				reposByID: tc.byID,
				workflows: []github.Workflow{testWorkflow},
				pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 10)}},
			}
			svc, st, _ := newService(t, gh)
			ctx := context.Background()
			orgID, _ := st.UpsertOrg(ctx, "someuser")
			old, err := st.UpsertProject(ctx, orgID, 100, "someuser/x", false)
			if err != nil {
				t.Fatal(err)
			}
			old = freshProject(t, st, old, testWorkflow)
			if _, err := st.UpsertRun(ctx, old.ID, []byte(`{"id":9}`), nil, model.Metric{RunID: 9, WorkflowID: 42, Status: "completed", CreatedAt: baseTime}); err != nil {
				t.Fatalf("UpsertRun: %v", err)
			}
			// `sync -project someuser/x` for the new repository that took the name moves the old project aside.
			if _, err := st.UpsertProject(ctx, orgID, 200, "someuser/x", false); err != nil {
				t.Fatal(err)
			}
			moved := st.projectByName(t, fmt.Sprintf("someuser/x#%d", old.ID))

			result, err := svc.SyncProject(ctx, moved, 3)
			if err != nil || result.Status != tc.status {
				t.Fatalf("sync = %+v, %v; want %s", result, err, tc.status)
			}
			if tc.status != "done" {
				return
			}
			renamed := st.projectByName(t, "someuser/x-legacy")
			if renamed.ID != old.ID || st.missingRuns(old.ID, 9, 9) != 0 {
				t.Errorf("renamed project = %+v, want project %d with its stored run", renamed, old.ID)
			}
		})
	}
}

func TestSyncFollowsRenameOfAProjectStoredWithoutAnID(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{ID: 9, FullName: "someuser/tool2", Visibility: "public"},
		workflows: []github.Workflow{testWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {pageRuns(1100, 10)}},
	}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	orgID, _ := st.UpsertOrg(ctx, "someuser")
	project, err := st.UpsertProject(ctx, orgID, 0, "someuser/tool", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":9}`), nil, model.Metric{RunID: 9, WorkflowID: 42, Status: "completed", CreatedAt: baseTime}); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	result, err := svc.SyncProject(ctx, project, 3)
	if err != nil {
		t.Fatalf("SyncProject: %v", err)
	}
	if result.Status != "done" {
		t.Errorf("status = %q, want done", result.Status)
	}
	renamed := st.projectByName(t, "someuser/tool2")
	if renamed.ID != project.ID || renamed.GitHubID != 9 {
		t.Errorf("renamed project = id %d github id %d, want id %d github id 9", renamed.ID, renamed.GitHubID, project.ID)
	}
	if st.missingRuns(project.ID, 9, 9) != 0 {
		t.Error("the renamed project lost its stored run")
	}
}

func TestProjectSyncRowKeepsEarlierErrorsWhenTimeRunsOut(t *testing.T) {
	lint := github.Workflow{ID: 51, Name: "Lint", Path: ".github/workflows/lint.yml", State: "active"}
	gh := &fakeGitHub{
		pageErr: map[int64]error{50: &github.APIError{Status: 502, Message: "Bad Gateway"}},
		hang:    map[int64]bool{43: true},
		pages:   map[int64][][]github.RunPayload{51: {{makeRun(1, "success", baseTime)}}},
	}
	st := newMemStore()
	orgID, _ := st.UpsertOrg(context.Background(), "nsgo-dev")
	project, _ := st.UpsertProject(context.Background(), orgID, 0, "nsgo-dev/nsgo", false)
	project = freshProject(t, st, project, buildWorkflow, checkWorkflow, lint)
	svc := ingest.New(gh, st, ingest.Options{
		ProjectTimeout: 50 * time.Millisecond, Now: func() time.Time { return baseTime }, Logf: quietLog,
	})

	// Build fails, Check uses up the time, and Lint is never reached.
	result, err := svc.SyncProject(context.Background(), project, 3)
	if err == nil {
		t.Fatal("sync error = nil")
	}
	if !strings.Contains(result.Error, "Bad Gateway") || !strings.Contains(result.Error, "context deadline exceeded") {
		t.Errorf("project error = %q, want Build's 502 and the timeout", result.Error)
	}
	if strings.Count(result.Error, "context deadline exceeded") != 1 {
		t.Errorf("project error = %q, want the timeout once", result.Error)
	}
}

func TestEmptyWorkflowCostsNoPageOnceItsETagIsKnown(t *testing.T) {
	gh := &fakeGitHub{honorETag: true, pages: map[int64][][]github.RunPayload{42: {{}}}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 3); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	result, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if st.workflow(t, project.ID, 42).RunsETag == "" || result.Status != "done" || result.Pages != 0 {
		t.Errorf("second sync = %+v with ETag %q; want a free 304 for the unchanged empty listing", result, st.workflow(t, project.ID, 42).RunsETag)
	}
}

func TestWorkflowGitHubNoLongerListsIsDeselected(t *testing.T) {
	gh := &fakeGitHub{
		repoInfo:  github.RepoInfo{ID: 1, FullName: "nsgo-dev/nsgo", Visibility: "public"},
		workflows: []github.Workflow{testWorkflow, buildWorkflow},
		pages:     map[int64][][]github.RunPayload{42: {{makeRun(1, "success", baseTime)}}, 50: {{makeRun(2, "success", baseTime)}}},
	}
	now := baseTime
	st := newMemStore()
	orgID, _ := st.UpsertOrg(context.Background(), "nsgo-dev")
	project, _ := st.UpsertProject(context.Background(), orgID, 1, "nsgo-dev/nsgo", false)
	svc := ingest.New(gh, st, ingest.Options{Now: func() time.Time { return now }, Logf: quietLog})
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 3); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// build.yml and its runs were deleted, so GitHub lists only Test and answers 404 for Build's runs.
	gh.workflows = []github.Workflow{testWorkflow}
	gh.pageErr = map[int64]error{50: &github.APIError{Status: 404, Message: "Not Found"}}
	now = baseTime.Add(25 * time.Hour)
	result, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3)
	if err != nil || result.Status != "done" {
		t.Fatalf("second sync = %+v, %v; want done", result, err)
	}
	selected, _ := st.ListSelectedWorkflows(ctx, project.ID)
	if len(selected) != 1 || selected[0].WorkflowID != 42 {
		t.Errorf("selected workflows = %+v, want only Test", selected)
	}
}

func TestUnfinishedRunOnAPageSkippedByTheCatchUpIsRefreshed(t *testing.T) {
	ids := idsDown(1000, 401)
	pages := runsPages(ids)
	running := &pages[1][50] // run 850
	running.Status, running.Conclusion = "in_progress", nil
	gh := &fakeGitHub{pages: map[int64][][]github.RunPayload{42: pages}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 4); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// A hundred new runs push run 850 to page 3, which the catch-up jumps over to its step back at page 4; run 850 has completed since.
	gh.pages[42] = runsPages(idsDown(1100, 401))
	gh.runs = map[int64]github.RunPayload{850: makeRun(850, "success", baseTime)}
	if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 3); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if got := fmt.Sprint(gh.runRequests[42]); got != "[1 2 3 4 1 2 4 5]" {
		t.Errorf("pages read = %s, want the second sync to skip page 3", got)
	}
	if got := st.metrics[fmt.Sprintf("%d/850", project.ID)].metric; got.Status != "completed" {
		t.Errorf("run 850 status = %q, want completed", got.Status)
	}
}

func TestSyncSendsNothingDuringARateLimitPause(t *testing.T) {
	gh := &fakeGitHub{
		workflows: []github.Workflow{testWorkflow},
		pageErr:   map[int64]error{50: &github.APIError{Status: 403, Message: "secondary rate limit", RateLimited: true, RetryAfter: time.Minute}},
	}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, buildWorkflow)
	ctx := context.Background()
	other, _ := st.UpsertProject(ctx, project.OrgID, 0, "nsgo-dev/other", false)

	if _, err := svc.SyncProject(ctx, project, 3); err == nil {
		t.Fatal("first sync error = nil, want the rate limit")
	}
	result, err := svc.SyncProject(ctx, other, 3)
	if err == nil || result.Status != "failed" {
		t.Errorf("sync during the pause = %+v, %v; want failed with the pause", result, err)
	}
	if _, err := svc.ResolveProject(ctx, "nsgo-dev/third"); err == nil {
		t.Error("ResolveProject during the pause error = nil")
	}
	if gh.repoCalls != 0 || gh.workflowCalls != 0 {
		t.Errorf("requests during the pause: %d repository reads, %d workflow listings; want none", gh.repoCalls, gh.workflowCalls)
	}
	if st.projectByName(t, "nsgo-dev/other").LastSyncedAt != nil {
		t.Error("the project paused before its sync lost its queue place")
	}
}

func TestBlockedRepositoriesAreRemoved(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{{ID: 1, FullName: "nsgo-dev/nsgo"}, {ID: 2, FullName: "nsgo-dev/dmca"}, {ID: 3, FullName: "nsgo-dev/tos"}}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	gh.repos = []github.Repo{{ID: 1, FullName: "nsgo-dev/nsgo"}}
	gh.repoErrs = map[string]error{
		"nsgo-dev/dmca": &github.APIError{Status: 451, Message: "Repository access blocked"},
		"nsgo-dev/tos":  &github.APIError{Status: 403, Message: "Repository access blocked"},
	}
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("second DiscoverOrg: %v", err)
	}
	for _, name := range []string{"nsgo-dev/dmca", "nsgo-dev/tos"} {
		if _, ok := st.byName[name]; ok {
			t.Errorf("blocked %s is still stored", name)
		}
	}

	// The daily repository read of a synced project finds it blocked too.
	gh.repoErrs = map[string]error{"nsgo-dev/nsgo": &github.APIError{Status: 451, Message: "Unavailable For Legal Reasons"}}
	result, err := svc.SyncProject(ctx, st.projectByName(t, "nsgo-dev/nsgo"), 3)
	if err != nil || result.Status != "removed" {
		t.Errorf("sync of a blocked repository = %+v, %v; want removed", result, err)
	}
}

func TestDiscoverOrgInAnotherLetterCaseWithAnEmptyListing(t *testing.T) {
	gh := &fakeGitHub{repos: []github.Repo{{ID: 1, FullName: "nsgo-dev/a"}, {ID: 2, FullName: "nsgo-dev/b"}}}
	svc, st, _ := newService(t, gh)
	ctx := context.Background()
	if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
		t.Fatalf("DiscoverOrg: %v", err)
	}
	// Both repositories were made private, so the public listing is empty.
	gh.repos = nil
	gh.repoErrs = map[string]error{
		"nsgo-dev/a": &github.APIError{Status: 404, Message: "Not Found"},
		"nsgo-dev/b": &github.APIError{Status: 404, Message: "Not Found"},
	}
	if _, err := svc.DiscoverOrg(ctx, "NSGO-Dev"); err != nil {
		t.Fatalf("second DiscoverOrg: %v", err)
	}
	if _, typed := st.organizations["NSGO-Dev"]; typed {
		t.Error("DiscoverOrg stored the typed spelling NSGO-Dev as a second org")
	}
	for _, name := range []string{"nsgo-dev/a", "nsgo-dev/b"} {
		if _, ok := st.byName[name]; ok {
			t.Errorf("%s is still stored after it was made private", name)
		}
	}
}

// latestSync returns the newest sync row of a kind.
func (m *memStore) latestSync(t *testing.T, kind string) model.SyncRun {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	var latest *model.SyncRun
	for _, run := range m.syncs {
		if run.Kind == kind && (latest == nil || run.ID > latest.ID) {
			latest = run
		}
	}
	if latest == nil {
		t.Fatalf("no %s sync row", kind)
	}
	return *latest
}

func TestDiscoveryCountsEveryGitHubRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		repos int
		want  int
	}{
		// The listing ends at a page shorter than 100, so a full last page costs one more request; each of the three unlisted projects costs a visibility lookup.
		{name: "empty listing", repos: 0, want: 1 + 3},
		{name: "one short page", repos: 99, want: 1 + 3},
		{name: "exactly one full page", repos: 100, want: 2 + 3},
		{name: "two pages", repos: 150, want: 2 + 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := &fakeGitHub{repoErrs: map[string]error{}}
			for i := 0; i < tc.repos; i++ {
				gh.repos = append(gh.repos, github.Repo{ID: int64(1000 + i), FullName: fmt.Sprintf("nsgo-dev/r%d", i)})
			}
			svc, st, _ := newService(t, gh)
			ctx := context.Background()
			orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")
			for _, name := range []string{"gone-a", "gone-b"} {
				if _, err := st.UpsertProject(ctx, orgID, 0, "nsgo-dev/"+name, false); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"nsgo", "gone-a", "gone-b"} {
				gh.repoErrs["nsgo-dev/"+name] = &github.APIError{Status: 404, Message: "Not Found"}
			}
			if _, err := svc.DiscoverOrg(ctx, "nsgo-dev"); err != nil {
				t.Fatalf("DiscoverOrg: %v", err)
			}
			if got := st.latestSync(t, "discovery").Requests; got != tc.want {
				t.Errorf("discovery requests = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestDiscoveryCountsAFailedListing(t *testing.T) {
	gh := &fakeGitHub{failRepo: &github.APIError{Status: 502, Message: "Bad Gateway"}}
	svc, st, _ := newService(t, gh)
	if _, err := svc.DiscoverOrg(context.Background(), "nsgo-dev"); err == nil {
		t.Fatal("DiscoverOrg error = nil")
	}
	if got := st.latestSync(t, "discovery").Requests; got != 1 {
		t.Errorf("discovery requests = %d, want 1", got)
	}
}

func TestWorkflowRefreshCountsEveryGitHubRequest(t *testing.T) {
	full := make([]github.Workflow, 100)
	for i := range full {
		full[i] = github.Workflow{ID: int64(500 + i), Name: fmt.Sprintf("Deploy %d", i), Path: fmt.Sprintf(".github/workflows/deploy-%d.yml", i), State: "active"}
	}
	for _, tc := range []struct {
		name string
		gh   *fakeGitHub
		want int
	}{
		{name: "one full page of workflows", gh: &fakeGitHub{repoInfo: github.RepoInfo{Visibility: "public"}, workflows: full}, want: 1 + 2},
		{name: "failed repository lookup", gh: &fakeGitHub{failRepo: &github.APIError{Status: 502, Message: "Bad Gateway"}}, want: 1},
		{name: "failed workflow listing", gh: &fakeGitHub{repoInfo: github.RepoInfo{Visibility: "public"}, failWFList: &github.APIError{Status: 502, Message: "Bad Gateway"}}, want: 1 + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, project := newService(t, tc.gh)
			_, _ = svc.SyncProject(context.Background(), project, 3)
			if got := st.latestSync(t, "workflows").Requests; got != tc.want {
				t.Errorf("workflows requests = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCatchUpStepsBackWithOnePageOfBudgetLeft(t *testing.T) {
	gh := &fakeGitHub{honorETag: true, pages: map[int64][][]github.RunPayload{42: runsPages(idsDown(1100, 601))}}
	svc, st, project := newService(t, gh)
	project = freshProject(t, st, project, testWorkflow)
	ctx := context.Background()
	if _, err := svc.SyncProject(ctx, project, 3); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if page := st.workflow(t, project.ID, 42).BackfillPage; page != 4 {
		t.Fatalf("backfill_page = %d, want 4", page)
	}
	// Runs 1000-971 on page 2 are deleted and run 1101 is pushed, so runs 800-772 move from page 4 to the bottom of page 3. With a budget of two pages, page 1 leaves one page for the catch-up.
	gh.pages[42] = runsPages(append([]int64{1101}, idsDown(1100, 601, idsDown(1000, 971)...)...))
	for i := 0; i < 10 && (i == 0 || st.workflow(t, project.ID, 42).BackfillPage != 0); i++ {
		if _, err := svc.SyncProject(ctx, st.projectByName(t, project.FullName), 2); err != nil {
			t.Fatalf("sync %d: %v", i+2, err)
		}
	}
	if page := st.workflow(t, project.ID, 42).BackfillPage; page != 0 {
		t.Fatalf("catch-up unfinished, backfill_page = %d", page)
	}
	if missing := st.missingRuns(project.ID, 601, 1101); missing != 0 {
		t.Errorf("runs missing after the catch-up = %d, want 0", missing)
	}
}
