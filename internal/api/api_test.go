package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yldm-tech/ci-status/internal/api"
	"github.com/yldm-tech/ci-status/internal/model"
)

type fakeStore struct {
	projects       []model.Project
	rows           []model.MetricRow
	runs           map[int64][]model.RunRow
	syncs          []model.SyncRun
	latest         map[int64]model.SyncRun
	lastRuns       map[int64]model.RunRow
	workflows      map[int64][]model.Workflow
	lastByWorkflow map[int64]map[int64]model.RunRow
	components     map[int64]map[int64][]model.JobComponent
	latestJobs     map[int64]map[int64][]model.Job
	platformRows   []model.JobPlatformRow
	pingError      error
}

func (f *fakeStore) JobPlatformRows(context.Context, time.Time) ([]model.JobPlatformRow, error) {
	return f.platformRows, nil
}

func (f *fakeStore) AllJobComponents(context.Context, time.Time) (map[int64]map[int64][]model.JobComponent, error) {
	return f.components, nil
}

func (f *fakeStore) AllLatestJobs(context.Context) (map[int64]map[int64][]model.Job, error) {
	return f.latestJobs, nil
}

func (f *fakeStore) AllSelectedWorkflows(context.Context) (map[int64][]model.Workflow, error) {
	return f.workflows, nil
}

func (f *fakeStore) LastRunsByWorkflow(context.Context) (map[int64]map[int64]model.RunRow, error) {
	return f.lastByWorkflow, nil
}

func (f *fakeStore) Ping(context.Context) error { return f.pingError }

func (f *fakeStore) CountMetrics(context.Context) (int, error) { return len(f.rows), nil }

func (f *fakeStore) ListProjects(context.Context) ([]model.Project, error) {
	return f.projects, nil
}

func (f *fakeStore) ProjectByID(_ context.Context, id int64) (model.Project, error) {
	for _, project := range f.projects {
		if project.ID == id {
			return project, nil
		}
	}
	return model.Project{}, pgx.ErrNoRows
}

func (f *fakeStore) ListMetricRows(_ context.Context, projectID *int64, since time.Time) ([]model.MetricRow, error) {
	var rows []model.MetricRow
	for _, row := range f.rows {
		if projectID != nil && row.ProjectID != *projectID {
			continue
		}
		if row.CreatedAt.Before(since) {
			continue
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (f *fakeStore) ListRuns(_ context.Context, projectID int64, limit, offset int) ([]model.RunRow, error) {
	all := f.runs[projectID]
	if offset >= len(all) {
		return nil, nil
	}
	all = all[offset:]
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

func (f *fakeStore) ListAllMetricRows(context.Context) ([]model.MetricRow, error) {
	return f.rows, nil
}

func (f *fakeStore) ListActiveRuns(_ context.Context, since time.Time) ([]model.RunRow, error) {
	var active []model.RunRow
	for _, runs := range f.runs {
		for _, run := range runs {
			if run.Status != "completed" && (!run.CreatedAt.Before(since) || (run.StartedAt != nil && !run.StartedAt.Before(since))) {
				active = append(active, run)
			}
		}
	}
	return active, nil
}

// ListRecentRuns orders by creation time, newest first, as the store does.
func (f *fakeStore) ListRecentRuns(_ context.Context, limit int) ([]model.RunRow, error) {
	var all []model.RunRow
	for _, runs := range f.runs {
		all = append(all, runs...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// ListLatestCompletedRuns orders the org's completed runs by completion time, newest first, and keeps the limit newest plus the perProject newest passed or failed runs of each project, as the store does.
func (f *fakeStore) ListLatestCompletedRuns(_ context.Context, org string, limit, perProject int) ([]model.RunRow, error) {
	inOrg := map[int64]bool{}
	for _, project := range f.projects {
		if strings.EqualFold(project.OrgLogin, org) {
			inOrg[project.ID] = true
		}
	}
	var all []model.RunRow
	for _, runs := range f.runs {
		for _, run := range runs {
			if run.Status == "completed" && inOrg[run.ProjectID] {
				all = append(all, run)
			}
		}
	}
	completed := func(run model.RunRow) time.Time {
		if run.CompletedAt != nil {
			return *run.CompletedAt
		}
		return run.CreatedAt.Add(time.Duration(run.DurationSec) * time.Second)
	}
	sort.SliceStable(all, func(i, j int) bool { return completed(all[i]).After(completed(all[j])) })
	kept := make([]model.RunRow, 0, len(all))
	perProjectSeen := map[int64]int{}
	for i, run := range all {
		decided := run.Conclusion == "success" || run.Conclusion == "failure" || run.Conclusion == "timed_out" ||
			run.Conclusion == "startup_failure" || run.Conclusion == "action_required"
		if decided {
			perProjectSeen[run.ProjectID]++
		}
		if i < limit || (decided && perProjectSeen[run.ProjectID] <= perProject) {
			kept = append(kept, run)
		}
	}
	return kept, nil
}

func (f *fakeStore) ListSyncs(_ context.Context, limit int) ([]model.SyncRun, error) {
	if limit > 0 && len(f.syncs) > limit {
		return f.syncs[:limit], nil
	}
	return f.syncs, nil
}

func (f *fakeStore) LatestSyncs(context.Context) (map[int64]model.SyncRun, error) {
	return f.latest, nil
}

func (f *fakeStore) LastRuns(context.Context) (map[int64]model.RunRow, error) {
	return f.lastRuns, nil
}

func newServer(store *fakeStore, webDir string) *httptest.Server {
	return httptest.NewServer(api.New(store, webDir).Handler())
}

func getJSON(t *testing.T, server *httptest.Server, path string, target any) int {
	t.Helper()
	resp, err := http.Get(server.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if target != nil {
		if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

func TestStatusAggregatesAndFlagsFreshSync(t *testing.T) {
	now := time.Now()
	rows := []model.MetricRow{}
	for i := 0; i < 99; i++ {
		rows = append(rows, model.MetricRow{ProjectID: 1, Conclusion: "success", Status: "completed", DurationSec: 60, CreatedAt: now.Add(-time.Hour)})
	}
	rows = append(rows, model.MetricRow{ProjectID: 1, Conclusion: "failure", Status: "completed", DurationSec: 120, CreatedAt: now.Add(-2 * time.Hour)})
	rows = append(rows, model.MetricRow{ProjectID: 1, Conclusion: "failure", Status: "completed", DurationSec: 90, CreatedAt: now.Add(-25 * time.Hour)})

	store := &fakeStore{
		rows: rows,
		syncs: []model.SyncRun{{
			ID: 1, Kind: "runs", Status: "done", StartedAt: now.Add(-time.Minute),
			Pages: 2, Requests: 3, DurationMS: 450,
		}},
	}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Overall          string `json:"overall"`
		IngestionHealthy bool   `json:"ingestion_healthy"`
		WindowDays       int    `json:"window_days"`
		Totals           struct {
			Total   int      `json:"total"`
			Success int      `json:"success"`
			Failure int      `json:"failure"`
			Rate    *float64 `json:"success_rate"`
			P50     *int64   `json:"p50_s"`
			Average *int64   `json:"average_s"`
			Max     *int64   `json:"max_s"`
		} `json:"totals"`
		LastSync *struct {
			Status string `json:"status"`
		} `json:"last_sync"`
	}
	if code := getJSON(t, server, "/api/status", &response); code != http.StatusOK {
		t.Fatalf("status code = %d", code)
	}
	if response.Overall != "operational" {
		t.Errorf("overall = %q, want operational", response.Overall)
	}
	if !response.IngestionHealthy {
		t.Error("ingestion_healthy = false, want true")
	}
	if response.WindowDays != 1 {
		t.Errorf("window_days = %d, want 1", response.WindowDays)
	}
	if response.Totals.Total != 100 || response.Totals.Success != 99 || response.Totals.Failure != 1 {
		t.Errorf("totals = %+v", response.Totals)
	}
	if response.Totals.Average == nil || response.Totals.Max == nil {
		t.Errorf("duration stats = %+v", response.Totals)
	}

	var month struct {
		Totals struct {
			Total int `json:"total"`
		} `json:"totals"`
	}
	if code := getJSON(t, server, "/api/status?days=30", &month); code != http.StatusOK {
		t.Fatalf("30d status = %d", code)
	}
	if month.Totals.Total != 101 {
		t.Errorf("30d totals = %+v", month.Totals)
	}
	if response.LastSync == nil || response.LastSync.Status != "done" {
		t.Errorf("last_sync = %+v", response.LastSync)
	}
}

func TestStatusUnknownWithoutCompletedRuns(t *testing.T) {
	server := newServer(&fakeStore{}, "")
	defer server.Close()

	var response struct {
		Overall          string `json:"overall"`
		IngestionHealthy bool   `json:"ingestion_healthy"`
		LastSync         any    `json:"last_sync"`
	}
	getJSON(t, server, "/api/status", &response)
	if response.Overall != "unknown" {
		t.Errorf("overall = %q, want unknown", response.Overall)
	}
	if response.IngestionHealthy {
		t.Error("ingestion_healthy = true, want false")
	}
	if response.LastSync != nil {
		t.Errorf("last_sync = %v, want null", response.LastSync)
	}
}

func TestProjectsIncludesDailyBucketsAndLastRun(t *testing.T) {
	now := time.Now()
	store := &fakeStore{
		projects: []model.Project{{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", Enabled: true}},
		rows: []model.MetricRow{
			{ProjectID: 1, WorkflowID: 42, Workflow: "Test", Conclusion: "success", Status: "completed", DurationSec: 30, CreatedAt: now},
			{ProjectID: 1, WorkflowID: 42, Workflow: "Test", Conclusion: "failure", Status: "completed", DurationSec: 40, CreatedAt: now},
		},
		lastRuns: map[int64]model.RunRow{
			1: {RunID: 9, ProjectID: 1, WorkflowID: 42, Project: "nsgo-dev/nsgo", Workflow: "Test", Conclusion: "success", CreatedAt: now, DurationSec: 30, HTMLURL: "https://example.invalid/9"},
		},
		workflows: map[int64][]model.Workflow{
			1: {{WorkflowID: 42, Name: "Test", Path: ".github/workflows/test.yml", Selected: true}},
		},
		lastByWorkflow: map[int64]map[int64]model.RunRow{
			1: {42: {RunID: 9, ProjectID: 1, WorkflowID: 42, Project: "nsgo-dev/nsgo", Workflow: "Test", Conclusion: "success", CreatedAt: now, DurationSec: 30, HTMLURL: "https://example.invalid/9"}},
		},
		components: map[int64]map[int64][]model.JobComponent{
			1: {42: {{Name: "test", Samples: 2, AverageSeconds: ptrInt(90), P50Seconds: ptrInt(90)}}},
		},
		latestJobs: map[int64]map[int64][]model.Job{
			1: {42: {{JobID: 7, RunID: 9, WorkflowID: 42, Name: "test", Conclusion: "success", DurationSec: 90}}},
		},
		latest: map[int64]model.SyncRun{
			1: {ID: 5, ProjectID: ptrInt(1), Project: "nsgo-dev/nsgo", Kind: "workflow", Workflow: "Test", Status: "done", StartedAt: now, Pages: 1},
		},
	}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Projects []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
			Daily    []struct {
				Date  string `json:"date"`
				Total int    `json:"total"`
			} `json:"daily"`
			Stats struct {
				Total int `json:"total"`
			} `json:"stats"`
			Workflows []struct {
				Name  string `json:"name"`
				Stats struct {
					Total int `json:"total"`
				} `json:"stats"`
				DurationTrend []struct {
					Date string `json:"date"`
					Runs int    `json:"runs"`
				} `json:"duration_trend"`
				Components []struct {
					Name string `json:"name"`
				} `json:"components"`
				LatestJobs []struct {
					Name string `json:"name"`
				} `json:"latest_jobs"`
				LastRun *struct {
					Workflow string `json:"workflow"`
				} `json:"last_run"`
			} `json:"workflows"`
			LastRun *struct {
				Workflow string `json:"workflow"`
			} `json:"last_run"`
		} `json:"projects"`
	}
	getJSON(t, server, "/api/projects?days=30", &response)
	if len(response.Projects) != 1 {
		t.Fatalf("projects = %d", len(response.Projects))
	}
	project := response.Projects[0]
	if len(project.Daily) != 30 {
		t.Errorf("daily buckets = %d, want 30", len(project.Daily))
	}
	if project.Stats.Total != 2 {
		t.Errorf("stats total = %d, want 2", project.Stats.Total)
	}
	if project.LastRun == nil || project.LastRun.Workflow != "Test" {
		t.Errorf("last_run = %+v", project.LastRun)
	}
	if len(project.Workflows) != 1 || project.Workflows[0].Name != "Test" || project.Workflows[0].Stats.Total != 2 {
		t.Errorf("workflows = %+v", project.Workflows)
	}
	workflow := project.Workflows[0]
	if len(workflow.DurationTrend) != 30 || workflow.DurationTrend[29].Runs != 2 {
		t.Errorf("duration trend = %+v", workflow.DurationTrend)
	}
	if len(workflow.Components) != 1 || workflow.Components[0].Name != "test" {
		t.Errorf("components = %+v", workflow.Components)
	}
	if len(workflow.LatestJobs) != 1 || workflow.LatestJobs[0].Name != "test" {
		t.Errorf("latest jobs = %+v", workflow.LatestJobs)
	}
	if project.Daily[29].Date != now.UTC().Format("2006-01-02") {
		t.Errorf("last bucket = %q", project.Daily[29].Date)
	}
}

func TestProjectRunsAndMissingProject(t *testing.T) {
	now := time.Now()
	store := &fakeStore{
		projects: []model.Project{{ID: 2, FullName: "nsgo-dev/kiln-app"}},
		runs: map[int64][]model.RunRow{
			2: {
				{RunID: 1, ProjectID: 2, Project: "nsgo-dev/kiln-app", Workflow: "Build", Conclusion: "success", CreatedAt: now, HTMLURL: "https://example.invalid/1"},
				{RunID: 2, ProjectID: 2, Project: "nsgo-dev/kiln-app", Workflow: "Test", Conclusion: "failure", CreatedAt: now.Add(-time.Minute), HTMLURL: "https://example.invalid/2"},
			},
		},
	}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Runs []struct {
			RunID    int64  `json:"run_id"`
			Workflow string `json:"workflow"`
			HTMLURL  string `json:"html_url"`
		} `json:"runs"`
	}
	if code := getJSON(t, server, "/api/projects/2/runs?limit=1", &response); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if len(response.Runs) != 1 || response.Runs[0].RunID != 1 {
		t.Errorf("runs = %+v", response.Runs)
	}
	if response.Runs[0].HTMLURL == "" {
		t.Error("html_url missing")
	}

	if code := getJSON(t, server, "/api/projects/99/runs", nil); code != http.StatusNotFound {
		t.Errorf("missing project status = %d, want 404", code)
	}
	if code := getJSON(t, server, "/api/projects/abc/runs", nil); code != http.StatusBadRequest {
		t.Errorf("invalid id status = %d, want 400", code)
	}

	var recent struct {
		Runs []struct {
			RunID int64 `json:"run_id"`
		} `json:"runs"`
	}
	if code := getJSON(t, server, "/api/runs?limit=2", &recent); code != http.StatusOK {
		t.Errorf("recent runs status = %d", code)
	}
	if len(recent.Runs) != 2 {
		t.Errorf("recent runs = %d, want 2", len(recent.Runs))
	}
}

func TestSyncsEndpoint(t *testing.T) {
	now := time.Now()
	store := &fakeStore{syncs: []model.SyncRun{{
		ID: 3, ProjectID: ptrInt(1), Project: "nsgo-dev/nsgo", Kind: "runs",
		Status: "failed", StartedAt: now, Pages: 1, Requests: 2, RunsSeen: 100, Error: "rate limited",
	}}}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Syncs []struct {
			Project string `json:"project"`
			Status  string `json:"status"`
			Error   string `json:"error"`
		} `json:"syncs"`
	}
	getJSON(t, server, "/api/syncs", &response)
	if len(response.Syncs) != 1 || response.Syncs[0].Status != "failed" || response.Syncs[0].Error != "rate limited" {
		t.Errorf("syncs = %+v", response.Syncs)
	}
}

func TestWebServesAssetsAndFallsBackToIndex(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>status</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	for _, path := range []string{"/", "/projects/1", "/assets/app.js"} {
		resp, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
	}

	resp, err := http.Get(server.URL + "/assets/missing.js")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing asset status = %d, want 404", resp.StatusCode)
	}
}

func TestWebServesPrecompressedAssets(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "<html>status</html>")
	write("nsgo.json", "{}")
	write("app.deadbeef.wasm", "raw-wasm")
	write("app.deadbeef.wasm.br", "br-wasm")
	write("app.deadbeef.wasm.gz", "gz-wasm")

	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	req, err := http.NewRequest(http.MethodGet, server.URL+"/app.deadbeef.wasm", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "br")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "br-wasm" {
		t.Errorf("body = %q, want br-wasm", body)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "br" {
		t.Errorf("Content-Encoding = %q, want br", got)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/wasm" {
		t.Errorf("Content-Type = %q, want application/wasm", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("Cache-Control = %q, want immutable", got)
	}

	resp, err = http.Get(server.URL + "/nsgo.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("nsgo.json Cache-Control = %q, want no-cache", got)
	}
}

func TestHealthzReportsDatabaseFailure(t *testing.T) {
	server := newServer(&fakeStore{pingError: errors.New("down")}, "")
	defer server.Close()
	if code := getJSON(t, server, "/api/healthz", nil); code != http.StatusServiceUnavailable {
		t.Errorf("healthz = %d, want 503", code)
	}
}

func ptrInt(value int64) *int64 {
	return &value
}

func TestObservatoryAggregates(t *testing.T) {
	now := time.Now()
	started := now.Add(-2 * time.Hour)
	completed := now.Add(-time.Hour)
	rows := []model.MetricRow{}
	for i := 0; i < 10; i++ {
		rows = append(rows, model.MetricRow{
			ProjectID: 1, WorkflowID: 42, Workflow: "Test", Conclusion: "success", Status: "completed",
			DurationSec: 600, CreatedAt: now.Add(-time.Duration(i) * time.Hour), StartedAt: &started, CompletedAt: &completed,
		})
	}
	rows = append(rows, model.MetricRow{
		ProjectID: 1, WorkflowID: 42, Workflow: "Test", Conclusion: "failure", Status: "completed",
		DurationSec: 1200, CreatedAt: now.Add(-3 * time.Hour), StartedAt: &started, CompletedAt: &completed,
	})
	store := &fakeStore{
		projects: []model.Project{{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo"}},
		rows:     rows,
		platformRows: []model.JobPlatformRow{
			{ProjectID: 1, Name: "test (ubuntu)", RunnerName: "GitHub Actions", DurationSec: 3600, StartedAt: now},
			{ProjectID: 1, Name: "Windows tests", RunnerName: "GitHub Actions", DurationSec: 1800, StartedAt: now},
		},
	}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		WindowDays int `json:"window_days"`
		Readouts   struct {
			RunsPerDay  float64 `json:"runs_per_day"`
			HoursPerDay float64 `json:"hours_per_day"`
			Average     float64 `json:"average_concurrency"`
			Peak        int     `json:"peak_concurrency"`
		} `json:"readouts"`
		Pulse struct {
			Points []float64 `json:"points"`
			Lanes  []struct {
				Name string `json:"name"`
			} `json:"lanes"`
		} `json:"pulse"`
		Anatomy struct {
			Repos []struct {
				Name string `json:"name"`
			} `json:"repos"`
			Flows []struct {
				Name string `json:"name"`
			} `json:"flows"`
		} `json:"anatomy"`
		Findings []struct {
			Severity string `json:"severity"`
		} `json:"findings"`
		WhatIf struct {
			Levers []struct {
				Name string `json:"name"`
			} `json:"levers"`
		} `json:"what_if"`
		Ledger []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"ledger"`
	}
	if code := getJSON(t, server, "/api/observatory?days=7", &response); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if response.WindowDays != 7 || response.Readouts.RunsPerDay < 1 {
		t.Errorf("readouts = %+v", response)
	}
	if len(response.Pulse.Points) != 144 {
		t.Errorf("pulse points = %d", len(response.Pulse.Points))
	}
	if len(response.Pulse.Lanes) == 0 || response.Pulse.Lanes[0].Name != "Test" {
		t.Errorf("lanes = %+v", response.Pulse.Lanes)
	}
	if len(response.Anatomy.Repos) != 1 || len(response.Anatomy.Flows) != 1 {
		t.Errorf("anatomy = %+v", response.Anatomy)
	}
	if len(response.Findings) == 0 {
		t.Error("expected findings")
	}
	if len(response.WhatIf.Levers) != 1 || response.WhatIf.Levers[0].Name != "Test" {
		t.Errorf("levers = %+v", response.WhatIf.Levers)
	}
	if len(response.Ledger) < 3 {
		t.Errorf("ledger = %+v", response.Ledger)
	}
}

func TestObservatoryPulseSeesRunsCreatedBeforeOneDayWindow(t *testing.T) {
	now := time.Now()
	started := now.Add(-25 * time.Hour)
	completed := now.Add(-22 * time.Hour)
	store := &fakeStore{
		projects: []model.Project{{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo"}},
		rows: []model.MetricRow{{ProjectID: 1, WorkflowID: 42, Workflow: "Test", Conclusion: "success", Status: "completed",
			DurationSec: 3 * 3600, CreatedAt: started, StartedAt: &started, CompletedAt: &completed}},
	}
	server := newServer(store, "")
	defer server.Close()

	average := func(days string) float64 {
		var response struct {
			Readouts struct {
				Average float64 `json:"average_concurrency"`
			} `json:"readouts"`
		}
		if code := getJSON(t, server, "/api/observatory?days="+days, &response); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		return response.Readouts.Average
	}
	one, seven := average("1"), average("7")
	if one <= 0 || math.Abs(one-seven) > 0.001 {
		t.Errorf("average concurrency days=1 %.4f, days=7 %.4f", one, seven)
	}
}

func TestObservatoryGameAggregates(t *testing.T) {
	now := time.Now()
	project := model.Project{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", DefaultBranch: "main", Enabled: true}
	rows := []model.MetricRow{
		{RunID: 1, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main", Conclusion: "failure", Status: "completed",
			DurationSec: 600, CreatedAt: now.Add(-3 * time.Hour)},
		{RunID: 2, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main", Conclusion: "success", Status: "completed",
			DurationSec: 480, CreatedAt: now.Add(-2 * time.Hour)},
		{RunID: 3, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main", Conclusion: "success", Status: "completed",
			DurationSec: 420, CreatedAt: now.Add(-90 * time.Minute)},
		{RunID: 4, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Status: "in_progress", CreatedAt: now.Add(-time.Minute)},
		{RunID: 5, ProjectID: 1, WorkflowID: 11, Workflow: "Check", Branch: "main", Conclusion: "success", Status: "completed",
			DurationSec: 300, CreatedAt: now.Add(-30 * time.Minute)},
	}
	runs := []model.RunRow{
		{RunID: 3, ProjectID: 1, WorkflowID: 10, Project: "nsgo-dev/nsgo", Workflow: "Test",
			Branch: "main", Status: "completed", Conclusion: "success", CreatedAt: now.Add(-90 * time.Minute),
			DurationSec: 420, DisplayTitle: "fix: cache", HTMLURL: "https://github.com/nsgo-dev/nsgo/actions/runs/3"},
		{RunID: 5, ProjectID: 1, WorkflowID: 11, Project: "nsgo-dev/nsgo", Workflow: "Check",
			Branch: "main", Status: "completed", Conclusion: "success", CreatedAt: now.Add(-30 * time.Minute),
			DurationSec: 300, DisplayTitle: "chore: lint", HTMLURL: "https://github.com/nsgo-dev/nsgo/actions/runs/5"},
		{RunID: 4, ProjectID: 1, WorkflowID: 10, Project: "nsgo-dev/nsgo", Workflow: "Test",
			Branch: "feat/x", Status: "in_progress", CreatedAt: now.Add(-time.Minute), RunNumber: 88,
			Actor: "haduki", DisplayTitle: "feat: x", HTMLURL: "https://github.com/nsgo-dev/nsgo/actions/runs/4"},
	}
	store := &fakeStore{projects: []model.Project{project}, rows: rows, runs: map[int64][]model.RunRow{1: runs}}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Game struct {
			Org   string `json:"org"`
			Level int    `json:"level"`
			Kills int    `json:"kills"`
			Boss  *struct {
				Repo string `json:"repo"`
			} `json:"boss"`
			Repos []struct {
				Name    string   `json:"name"`
				Level   int      `json:"level"`
				Streak  int      `json:"streak"`
				Running int      `json:"running"`
				Status  string   `json:"status"`
				Rate    float64  `json:"rate"`
				History []string `json:"history"`
			} `json:"repos"`
			Events []struct {
				Kind      string  `json:"kind"`
				RunNumber int64   `json:"run_number"`
				Actor     string  `json:"actor"`
				Progress  float64 `json:"progress"`
				XP        int     `json:"xp"`
			} `json:"events"`
			Running   int `json:"running"`
			BestCombo int `json:"best_combo"`
			Quests    []struct {
				Key string `json:"key"`
			} `json:"quests"`
			Heat [][]int `json:"heat"`
		} `json:"game"`
	}
	if code := getJSON(t, server, "/api/observatory?days=7", &response); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	game := response.Game
	if game.Org != "nsgo-dev" || len(game.Repos) != 1 {
		t.Fatalf("game = %+v", game)
	}
	repo := game.Repos[0]
	if repo.Name != "nsgo" || repo.Level != 1 || repo.Streak != 3 || repo.Running != 1 || repo.Status != "running" {
		t.Errorf("repo = %+v", repo)
	}
	if want := []string{"failure", "success", "success", "success"}; len(repo.History) != len(want) {
		t.Errorf("history = %+v", repo.History)
	}
	if repo.Rate != 0.75 {
		t.Errorf("rate = %v", repo.Rate)
	}
	if game.Running != 1 || game.BestCombo != 3 || game.Kills != 1 || game.Boss != nil {
		t.Errorf("running=%d best_combo=%d kills=%d boss=%+v", game.Running, game.BestCombo, game.Kills, game.Boss)
	}
	if len(game.Events) < 2 || game.Events[0].Kind != "start" || game.Events[0].RunNumber != 88 || game.Events[0].Actor != "haduki" {
		t.Fatalf("events = %+v", game.Events)
	}
	if game.Events[0].Progress <= 0 || game.Events[0].Progress >= 1 {
		t.Errorf("progress = %v", game.Events[0].Progress)
	}
	foundCheck := false
	for _, event := range game.Events {
		if event.Kind == "success" && event.XP == 15 {
			foundCheck = true
		}
	}
	if !foundCheck {
		t.Errorf("no success event with 15 XP: %+v", game.Events)
	}
	if len(game.Quests) != 4 {
		t.Errorf("quests = %+v", game.Quests)
	}
	if len(game.Heat) != 7 || len(game.Heat[0]) != 24 {
		t.Errorf("heat = %dx%d", len(game.Heat), len(game.Heat[0]))
	}
}

func TestObservatoryPulseSeesReRunsOfOlderRuns(t *testing.T) {
	now := time.Now()
	created := now.Add(-3 * 24 * time.Hour)
	started := now.Add(-2 * time.Hour)
	completed := started.Add(40 * time.Minute)
	// A run created three days ago and re-run two hours ago keeps its creation time.
	store := &fakeStore{
		projects: []model.Project{{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", Enabled: true}},
		rows: []model.MetricRow{{ProjectID: 1, RunID: 9, WorkflowID: 42, Workflow: "Test", Conclusion: "success", Status: "completed",
			DurationSec: 40 * 60, CreatedAt: created, StartedAt: &started, CompletedAt: &completed}},
	}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Readouts struct {
			Average float64 `json:"average_concurrency"`
			Peak    int     `json:"peak_concurrency"`
		} `json:"readouts"`
	}
	if code := getJSON(t, server, "/api/observatory?days=1", &response); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	want := 40.0 / (24 * 60)
	if math.Abs(response.Readouts.Average-want) > 0.001 || response.Readouts.Peak != 1 {
		t.Errorf("readouts = %+v, want average %.4f and peak 1 from the re-run", response.Readouts, want)
	}
}

func TestObservatoryGameShowsRunsThatFinishNowButStartedLongAgo(t *testing.T) {
	now := time.Now()
	projects := []model.Project{
		{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/a", DefaultBranch: "main"},
		{ID: 2, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/b", DefaultBranch: "master"},
	}
	store := &fakeStore{projects: projects, runs: map[int64][]model.RunRow{}}
	add := func(project, id int64, branch, conclusion string, created, completed time.Time) {
		done := completed
		store.rows = append(store.rows, model.MetricRow{ProjectID: project, RunID: id, WorkflowID: 1, Workflow: "CI", Branch: branch,
			Conclusion: conclusion, Status: "completed", DurationSec: 60, CreatedAt: created, CompletedAt: &done})
		store.runs[project] = append(store.runs[project], model.RunRow{RunID: id, ProjectID: project, WorkflowID: 1,
			Project: projects[project-1].FullName, Workflow: "CI", Branch: branch, Status: "completed", Conclusion: conclusion,
			CreatedAt: created, CompletedAt: &done, DurationSec: 60, RunNumber: id})
	}
	for i := int64(1); i <= 1300; i++ {
		created := now.Add(-time.Duration(i) * time.Minute)
		add(1, i, "main", "success", created, created.Add(time.Minute))
	}
	// A re-run of a two-day-old run fails on master a minute ago.
	add(2, 5000, "master", "failure", now.Add(-48*time.Hour), now.Add(-time.Minute))
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Game struct {
			Boss *struct {
				Repo string `json:"repo"`
			} `json:"boss"`
			Events []struct {
				Repo string `json:"repo"`
				Kind string `json:"kind"`
			} `json:"events"`
			Repos []struct {
				Name   string `json:"name"`
				Recent []struct {
					Kind string `json:"kind"`
				} `json:"recent"`
			} `json:"repos"`
		} `json:"game"`
	}
	if code := getJSON(t, server, "/api/observatory?days=7", &response); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if response.Game.Boss == nil || response.Game.Boss.Repo != "b" {
		t.Fatalf("boss = %+v, want the failure on b", response.Game.Boss)
	}
	found := false
	for _, event := range response.Game.Events {
		if event.Repo == "b" && event.Kind == "failure" {
			found = true
		}
	}
	if !found {
		t.Errorf("events = %+v, want the failure that spawned the boss", response.Game.Events)
	}
	for _, repo := range response.Game.Repos {
		if repo.Name == "b" && len(repo.Recent) == 0 {
			t.Errorf("repo b recent = %+v, want its failure", repo.Recent)
		}
	}
}
