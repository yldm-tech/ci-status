package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yldm-tech/ci-status/internal/api"
	"github.com/yldm-tech/ci-status/internal/model"
)

func writeWebFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func doGet(t *testing.T, url string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range header {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestProjectsWindowLongerThanThirtyDays(t *testing.T) {
	now := time.Now()
	var rows []model.MetricRow
	for day := 0; day < 80; day++ {
		conclusion := "success"
		if day >= 45 && day <= 50 {
			conclusion = "failure"
		}
		rows = append(rows, model.MetricRow{ProjectID: 1, WorkflowID: 42, Workflow: "Test", Conclusion: conclusion, Status: "completed", DurationSec: 30, CreatedAt: now.Add(-time.Duration(day)*24*time.Hour - time.Hour)})
	}
	store := &fakeStore{
		projects:  []model.Project{{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", Enabled: true}},
		rows:      rows,
		workflows: map[int64][]model.Workflow{1: {{WorkflowID: 42, Name: "Test", Selected: true}}},
	}
	server := newServer(store, "")
	defer server.Close()

	var response struct {
		Days     int `json:"days"`
		Projects []struct {
			Daily []struct{} `json:"daily"`
			Stats struct {
				Total   int `json:"total"`
				Failure int `json:"failure"`
			} `json:"stats"`
			Workflows []struct {
				Stats struct {
					Total   int `json:"total"`
					Failure int `json:"failure"`
				} `json:"stats"`
				DurationTrend []struct{} `json:"duration_trend"`
			} `json:"workflows"`
		} `json:"projects"`
	}
	getJSON(t, server, "/api/projects?days=60", &response)
	if response.Days != 60 || len(response.Projects) != 1 {
		t.Fatalf("response = %+v", response)
	}
	project := response.Projects[0]
	if project.Stats.Total != 60 || project.Stats.Failure != 6 {
		t.Errorf("stats = %+v, want 60 runs with 6 failures", project.Stats)
	}
	if len(project.Workflows) != 1 || project.Workflows[0].Stats.Total != 60 || project.Workflows[0].Stats.Failure != 6 {
		t.Errorf("workflow stats = %+v", project.Workflows)
	}
	if len(project.Daily) != 30 || len(project.Workflows[0].DurationTrend) != 30 {
		t.Errorf("daily = %d, trend = %d, want 30 each", len(project.Daily), len(project.Workflows[0].DurationTrend))
	}
}

func TestUnknownAPIPathsReturnJSONNotFound(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", "<html>status</html>")
	for _, webDir := range []string{dir, ""} {
		server := newServer(&fakeStore{}, webDir)
		for _, path := range []string{"/api", "/api/", "/api/nope", "/api/projects/", "/api/projects/abc", "/api/projects/1/nope"} {
			resp, body := doGet(t, server.URL+path, nil)
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("webDir %q GET %s status = %d, want 404", webDir, path, resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Errorf("webDir %q GET %s Content-Type = %q, want JSON", webDir, path, got)
			}
			if !strings.Contains(body, `"error"`) {
				t.Errorf("webDir %q GET %s body = %q", webDir, path, body)
			}
		}
		server.Close()
	}
}

func TestPrecompressedHonoursQualityAndCase(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", "<html>status</html>")
	writeWebFile(t, dir, "app.deadbeef.wasm", "raw-wasm")
	writeWebFile(t, dir, "app.deadbeef.wasm.br", "br-wasm")
	writeWebFile(t, dir, "app.deadbeef.wasm.gz", "gz-wasm")
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	cases := []struct{ accept, encoding, body string }{
		{"br;q=0, gzip", "gzip", "gz-wasm"},
		{"br;q=0.0, gzip;q=0", "", "raw-wasm"},
		{"BR", "br", "br-wasm"},
		{"Gzip", "gzip", "gz-wasm"},
		{"br ; q=0.5, gzip", "br", "br-wasm"},
		{"*", "br", "br-wasm"},
		{"*;q=0", "", "raw-wasm"},
		{"identity", "", "raw-wasm"},
	}
	for _, c := range cases {
		resp, body := doGet(t, server.URL+"/app.deadbeef.wasm", map[string]string{"Accept-Encoding": c.accept})
		if got := resp.Header.Get("Content-Encoding"); got != c.encoding || body != c.body {
			t.Errorf("Accept-Encoding %q: Content-Encoding = %q body = %q, want %q %q", c.accept, got, body, c.encoding, c.body)
		}
	}
}

func TestVaryOnIdentityResponseOfPrecompressedFile(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", "<html>status</html>")
	writeWebFile(t, dir, "app.deadbeef.js", "raw-js")
	writeWebFile(t, dir, "app.deadbeef.js.gz", "gz-js")
	writeWebFile(t, dir, "plain.deadbeef.css", "css")
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	resp, body := doGet(t, server.URL+"/app.deadbeef.js", map[string]string{"Accept-Encoding": "identity"})
	if body != "raw-js" {
		t.Fatalf("body = %q", body)
	}
	if got := resp.Header.Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
		t.Errorf("identity Vary = %q, want Accept-Encoding", got)
	}
	resp, _ = doGet(t, server.URL+"/app.deadbeef.js", map[string]string{"Accept-Encoding": "gzip"})
	if got := resp.Header.Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
		t.Errorf("gzip Vary = %q, want Accept-Encoding", got)
	}
	resp, _ = doGet(t, server.URL+"/plain.deadbeef.css", nil)
	if got := resp.Header.Get("Vary"); got != "" {
		t.Errorf("Vary without variants = %q, want none", got)
	}
}

func TestNestedAppPathsRedirectToRoot(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", "<html>status</html>")
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	resp, _ := doGet(t, server.URL+"/projects/1", nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" {
		t.Errorf("GET /projects/1 = %d Location %q, want 302 to /", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := doGet(t, server.URL+"/projects", nil)
	if resp.StatusCode != http.StatusOK || body != "<html>status</html>" {
		t.Errorf("GET /projects = %d %q, want index", resp.StatusCode, body)
	}
}

func TestTrailingSlashAppPathsRedirectToRoot(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", "<html>status</html>")
	writeWebFile(t, dir, "assets/app.css", "css")
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	for _, path := range []string{"/foo/", "/assets/"} {
		resp, _ := doGet(t, server.URL+path, nil)
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" {
			t.Errorf("GET %s = %d Location %q, want 302 to /", path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	resp, body := doGet(t, server.URL+"/assets/app.css", nil)
	if resp.StatusCode != http.StatusOK || body != "css" {
		t.Errorf("GET /assets/app.css = %d %q, want the file", resp.StatusCode, body)
	}
}

func TestRevalidatedFilesUseContentETag(t *testing.T) {
	dir := t.TempDir()
	index := writeWebFile(t, dir, "index.html", "<html>new</html>")
	newer := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(index, newer, newer); err != nil {
		t.Fatal(err)
	}
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	resp, _ := doGet(t, server.URL+"/", nil)
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("index.html has no ETag")
	}
	lastModified := resp.Header.Get("Last-Modified")
	resp, _ = doGet(t, server.URL+"/", map[string]string{"If-None-Match": etag, "If-Modified-Since": lastModified})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("unchanged index status = %d, want 304", resp.StatusCode)
	}

	// Roll back to an older build: same path, different content, older mtime.
	writeWebFile(t, dir, "index.html", "<html>old</html>")
	older := newer.Add(-24 * time.Hour)
	if err := os.Chtimes(index, older, older); err != nil {
		t.Fatal(err)
	}
	resp, body := doGet(t, server.URL+"/", map[string]string{"If-None-Match": etag, "If-Modified-Since": lastModified})
	if resp.StatusCode != http.StatusOK || body != "<html>old</html>" {
		t.Errorf("rolled back index = %d %q, want 200 with the old page", resp.StatusCode, body)
	}
	if got := resp.Header.Get("ETag"); got == "" || got == etag {
		t.Errorf("rolled back ETag = %q, previous %q", got, etag)
	}
}

func statusHealth(t *testing.T, server *httptest.Server) (bool, string) {
	t.Helper()
	var response struct {
		IngestionHealthy bool `json:"ingestion_healthy"`
		LastSync         *struct {
			Status string `json:"status"`
		} `json:"last_sync"`
	}
	if code := getJSON(t, server, "/api/status", &response); code != http.StatusOK {
		t.Fatalf("status code = %d", code)
	}
	if response.LastSync == nil {
		return response.IngestionHealthy, ""
	}
	return response.IngestionHealthy, response.LastSync.Status
}

func TestStatusHealthFollowsEveryProjectPassNotTheNewestRow(t *testing.T) {
	now := time.Now()
	one, two := int64(1), int64(2)
	// Project 1's pass failed; project 2 started a moment later and its newest row is a finished workflow row.
	store := &fakeStore{
		syncs: []model.SyncRun{
			{ID: 9, ProjectID: &two, Kind: "workflow", Status: "running", StartedAt: now.Add(-10 * time.Second)},
			{ID: 8, ProjectID: &two, Kind: "workflow", Status: "done", StartedAt: now.Add(-20 * time.Second)},
		},
		latest: map[int64]model.SyncRun{
			1: {ID: 5, ProjectID: &one, Kind: "project", Status: "failed", StartedAt: now.Add(-2 * time.Minute), Error: "github: 502"},
			2: {ID: 7, ProjectID: &two, Kind: "project", Status: "done", StartedAt: now.Add(-time.Minute)},
		},
	}
	server := newServer(store, "")
	defer server.Close()
	healthy, status := statusHealth(t, server)
	if healthy {
		t.Error("ingestion_healthy = true while a recent project pass failed")
	}
	if status != "done" {
		t.Errorf("last_sync.status = %q, want the newest finished project pass (done)", status)
	}

	// Once project 1 passes again, ingestion is healthy even while a pass is in flight.
	store.latest[1] = model.SyncRun{ID: 10, ProjectID: &one, Kind: "project", Status: "done", StartedAt: now.Add(-5 * time.Second)}
	store.syncs = []model.SyncRun{{ID: 11, ProjectID: &two, Kind: "workflow", Status: "failed", StartedAt: now}}
	if healthy, _ := statusHealth(t, server); !healthy {
		t.Error("ingestion_healthy = false although every recent project pass succeeded")
	}
}

func TestStatusHealthToleratesAFewFailingProjects(t *testing.T) {
	now := time.Now()
	latest := map[int64]model.SyncRun{}
	for id := int64(1); id <= 4; id++ {
		project := id
		latest[id] = model.SyncRun{ID: id, ProjectID: &project, Kind: "project", Status: "done", StartedAt: now.Add(-time.Duration(id) * time.Minute)}
	}
	store := &fakeStore{latest: latest}
	server := newServer(store, "")
	defer server.Close()

	run := latest[4]
	run.Status, run.Error = "failed", "github: 404 Not Found"
	latest[4] = run
	if healthy, _ := statusHealth(t, server); !healthy {
		t.Error("ingestion_healthy = false with one project of four failing")
	}
	// A failure older than the freshness span does not count.
	run = latest[3]
	run.Status, run.StartedAt = "failed", now.Add(-time.Hour)
	latest[3] = run
	if healthy, _ := statusHealth(t, server); !healthy {
		t.Error("ingestion_healthy = false with one fresh failure among three fresh passes")
	}
	run.StartedAt = now.Add(-3 * time.Minute)
	latest[3] = run
	if healthy, _ := statusHealth(t, server); healthy {
		t.Error("ingestion_healthy = true with half the projects failing")
	}
}

func TestStatusFreshnessFollowsSyncInterval(t *testing.T) {
	now := time.Now()
	one := int64(1)
	store := &fakeStore{latest: map[int64]model.SyncRun{
		1: {ID: 1, ProjectID: &one, Kind: "project", Status: "done", StartedAt: now.Add(-25 * time.Minute)},
	}}
	server := httptest.NewServer(api.New(store, "").WithSyncInterval(30 * time.Minute).Handler())
	defer server.Close()
	if healthy, _ := statusHealth(t, server); !healthy {
		t.Error("ingestion_healthy = false 25 minutes after a pass with SYNC_INTERVAL=30m")
	}

	store.latest[1] = model.SyncRun{ID: 2, ProjectID: &one, Kind: "project", Status: "done", StartedAt: now.Add(-100 * time.Minute)}
	if healthy, _ := statusHealth(t, server); healthy {
		t.Error("ingestion_healthy = true after more than three missed 30-minute ticks")
	}

	// The default keeps the 15-minute threshold.
	store.latest[1] = model.SyncRun{ID: 3, ProjectID: &one, Kind: "project", Status: "done", StartedAt: now.Add(-20 * time.Minute)}
	plain := newServer(store, "")
	defer plain.Close()
	if healthy, _ := statusHealth(t, plain); healthy {
		t.Error("ingestion_healthy = true 20 minutes after the last pass with the default interval")
	}
}

func TestExistingFileWithTrailingSlashRedirects(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", "<html>status</html>")
	writeWebFile(t, dir, "assets/app.css", "css")
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	for path, want := range map[string]string{
		"/index.html/":                             "/",
		"/assets/app.css/":                         "/assets/app.css",
		"/%2Findex.html/":                          "/",
		"/%2F%2Fassets/app.css/":                   "/assets/app.css",
		"/%2Fevil.example%2F..%2Findex.html/":      "/",
		"/%2F%2Fevil.example/..%2Fassets/app.css/": "/assets/app.css",
	} {
		resp, _ := doGet(t, server.URL+path, nil)
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
			t.Errorf("GET %s = %d Location %q, want 302 to %s", path, resp.StatusCode, resp.Header.Get("Location"), want)
		}
	}
}

func TestQueryIntClampsValuesThatOverflowInt(t *testing.T) {
	now := time.Now()
	runs := make([]model.RunRow, 0, 120)
	for i := 0; i < 120; i++ {
		runs = append(runs, model.RunRow{RunID: int64(i + 1), ProjectID: 2, Project: "nsgo-dev/kiln-app", Workflow: "Build", Conclusion: "success", CreatedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	store := &fakeStore{
		projects: []model.Project{{ID: 2, FullName: "nsgo-dev/kiln-app"}},
		runs:     map[int64][]model.RunRow{2: runs},
	}
	server := newServer(store, "")
	defer server.Close()

	for query, want := range map[string]int{"99999999999999999999": 90, "-99999999999999999999": 1} {
		var status struct {
			WindowDays int `json:"window_days"`
		}
		if code := getJSON(t, server, "/api/status?days="+query, &status); code != http.StatusOK {
			t.Fatalf("status code = %d", code)
		}
		if status.WindowDays != want {
			t.Errorf("days=%s: window_days = %d, want %d", query, status.WindowDays, want)
		}
	}

	var page struct {
		Runs []struct {
			RunID int64 `json:"run_id"`
		} `json:"runs"`
	}
	if code := getJSON(t, server, "/api/projects/2/runs?limit=99999999999999999999", &page); code != http.StatusOK {
		t.Fatalf("runs status code = %d", code)
	}
	if len(page.Runs) != 100 {
		t.Errorf("limit overflow: %d runs, want the maximum 100", len(page.Runs))
	}
	page.Runs = nil
	if code := getJSON(t, server, "/api/projects/2/runs?offset=99999999999999999999", &page); code != http.StatusOK {
		t.Fatalf("runs status code = %d", code)
	}
	if len(page.Runs) != 0 {
		t.Errorf("offset overflow: %d runs, want an empty page at the maximum offset", len(page.Runs))
	}
}

func TestStatusHealthIgnoresPassesWithoutGitHubRequests(t *testing.T) {
	now := time.Now()
	latest := map[int64]model.SyncRun{}
	// Ten repositories: the four with workflows fail because the token was revoked, the six without workflows record no_workflows without calling GitHub.
	for id := int64(1); id <= 10; id++ {
		project := id
		run := model.SyncRun{ID: id, ProjectID: &project, Kind: "project", Status: "no_workflows", StartedAt: now.Add(-time.Duration(id) * time.Second)}
		if id <= 4 {
			run.Status, run.Requests, run.Error = "failed", 1, "github: 401 Bad credentials"
		}
		latest[id] = run
	}
	server := newServer(&fakeStore{latest: latest}, "")
	defer server.Close()
	if healthy, _ := statusHealth(t, server); healthy {
		t.Error("ingestion_healthy = true while every pass that called GitHub failed")
	}
}
