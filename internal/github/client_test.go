package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func runRaw(id int64) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"id":             id,
		"name":           "Test",
		"event":          "push",
		"head_branch":    "main",
		"status":         "completed",
		"conclusion":     "success",
		"created_at":     "2026-12-01T00:00:00Z",
		"run_started_at": "2026-12-01T00:00:01Z",
		"updated_at":     "2026-12-01T00:01:00Z",
		"html_url":       "https://example.invalid/runs/1",
	})
	return raw
}

func TestListRunsSendsETagAndReadsHeaders(t *testing.T) {
	var gotETag, gotPage string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/actions/workflows/42/runs" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization header missing")
		}
		gotETag = r.Header.Get("If-None-Match")
		gotPage = r.URL.Query().Get("page")
		w.Header().Set("ETag", `"etag-1"`)
		w.Header().Set("X-RateLimit-Remaining", "4321")
		fmt.Fprintf(w, `{"total_count": 1, "workflow_runs": [%s]}`, runRaw(7))
	}))
	defer server.Close()

	client := New("token")
	client.baseURL = server.URL
	client.backoff = time.Millisecond

	page, err := client.ListWorkflowRuns(context.Background(), "owner", "repo", 42, ListRunsOptions{Page: 1, ETag: `"old"`})
	if err != nil {
		t.Fatalf("ListRuns error = %v", err)
	}
	if gotETag != `"old"` || gotPage != "1" {
		t.Errorf("request etag=%q page=%q", gotETag, gotPage)
	}
	if len(page.Runs) != 1 || page.Runs[0].ID != 7 {
		t.Fatalf("runs = %+v", page.Runs)
	}
	if page.ETag != `"etag-1"` {
		t.Errorf("etag = %q", page.ETag)
	}
	if page.Remaining == nil || *page.Remaining != 4321 {
		t.Errorf("remaining = %v", page.Remaining)
	}
	if len(page.Runs[0].Raw) == 0 {
		t.Error("raw payload was not kept")
	}
}

func TestListRunsNotModified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	client := New("token")
	client.baseURL = server.URL

	page, err := client.ListWorkflowRuns(context.Background(), "owner", "repo", 42, ListRunsOptions{Page: 1, ETag: `"same"`})
	if err != nil {
		t.Fatalf("ListRuns error = %v", err)
	}
	if !page.NotModified {
		t.Error("NotModified = false, want true")
	}
}

func TestGetRepoByIDAsksForTheRepositoryID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repositories/100" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":100,"full_name":"owner/renamed","visibility":"public"}`))
	}))
	defer server.Close()

	client := New("token")
	client.baseURL = server.URL

	info, err := client.GetRepoByID(context.Background(), 100)
	if err != nil {
		t.Fatalf("GetRepoByID error = %v", err)
	}
	if info.ID != 100 || info.FullName != "owner/renamed" {
		t.Errorf("repo = %+v, want id 100 named owner/renamed", info)
	}
}

func TestListRunsRetriesServerErrors(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"boom"}`)
			return
		}
		fmt.Fprintf(w, `{"total_count": 1, "workflow_runs": [%s]}`, runRaw(11))
	}))
	defer server.Close()

	client := New("token")
	client.baseURL = server.URL
	client.backoff = time.Millisecond

	page, err := client.ListWorkflowRuns(context.Background(), "owner", "repo", 42, ListRunsOptions{Page: 1})
	if err != nil {
		t.Fatalf("ListRuns error = %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2", calls.Load())
	}
	if len(page.Runs) != 1 || page.Runs[0].ID != 11 {
		t.Errorf("runs = %+v", page.Runs)
	}
}

func TestRateLimitErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		remaining string
		want      bool
	}{
		{"exhausted 403", http.StatusForbidden, "0", true},
		{"429", http.StatusTooManyRequests, "", true},
		{"forbidden with quota left", http.StatusForbidden, "10", false},
		{"not found", http.StatusNotFound, "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.remaining != "" {
					w.Header().Set("X-RateLimit-Remaining", tc.remaining)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"message":"nope"}`)
			}))
			defer server.Close()

			client := New("token")
			client.baseURL = server.URL
			client.backoff = time.Millisecond

			_, err := client.ListWorkflows(context.Background(), "owner", "repo")
			if err == nil {
				t.Fatal("ListWorkflows error = nil")
			}
			if got := IsRateLimited(fmt.Errorf("wrapped: %w", err)); got != tc.want {
				t.Errorf("IsRateLimited(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}

func TestListOrgReposPaginates(t *testing.T) {
	var pages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if r.URL.Query().Get("type") != "public" {
			t.Errorf("type = %q", r.URL.Query().Get("type"))
		}
		if page == "1" {
			pages.Add(1)
			repos := make([]Repo, 100)
			for i := range repos {
				repos[i] = Repo{FullName: fmt.Sprintf("org/repo-%d", i)}
			}
			json.NewEncoder(w).Encode(repos)
			return
		}
		pages.Add(1)
		json.NewEncoder(w).Encode([]Repo{{FullName: "org/last"}})
	}))
	defer server.Close()

	client := New("")
	client.baseURL = server.URL

	repos, err := client.ListOrgRepos(context.Background(), "org", false)
	if err != nil {
		t.Fatalf("ListOrgRepos error = %v", err)
	}
	if len(repos) != 101 {
		t.Errorf("len(repos) = %d, want 101", len(repos))
	}
	if pages.Load() != 2 {
		t.Errorf("pages = %d, want 2", pages.Load())
	}
}

func TestListOrgReposIncludesPrivateOnlyWhenAsked(t *testing.T) {
	for _, tc := range []struct {
		includePrivate bool
		want           string
	}{{false, "public"}, {true, "all"}} {
		var got string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query().Get("type")
			json.NewEncoder(w).Encode([]Repo{})
		}))
		client := New("")
		client.baseURL = server.URL
		if _, err := client.ListOrgRepos(context.Background(), "org", tc.includePrivate); err != nil {
			t.Fatalf("ListOrgRepos(%v) error = %v", tc.includePrivate, err)
		}
		server.Close()
		if got != tc.want {
			t.Errorf("ListOrgRepos(%v) asked for type %q, want %q", tc.includePrivate, got, tc.want)
		}
	}
}

func TestListJobsKeepsRawPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/actions/runs/9/jobs" {
			t.Errorf("path = %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"total_count": 2, "jobs": [
			{"name": "build", "status": "completed", "conclusion": "success"},
			{"name": "test", "status": "completed", "conclusion": "failure"}
		]}`)
	}))
	defer server.Close()

	client := New("")
	client.baseURL = server.URL

	jobs, err := client.ListJobs(context.Background(), "owner", "repo", 9)
	if err != nil {
		t.Fatalf("ListJobs error = %v", err)
	}
	if jobs.TotalCount != 2 || len(jobs.Jobs) != 2 || jobs.Requests != 1 {
		t.Errorf("jobs = %+v", jobs)
	}
	raw, err := jobs.RawJSON()
	if err != nil {
		t.Fatalf("RawJSON error = %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("raw json invalid: %v", err)
	}
}

func TestGetRepoAndListWorkflows(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo":
			fmt.Fprint(w, `{"default_branch":"main","private":true,"visibility":"private"}`)
		case "/repos/owner/repo/actions/workflows":
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("per_page = %q", r.URL.Query().Get("per_page"))
			}
			fmt.Fprint(w, `{"workflows":[
				{"id": 42, "name": "Test", "path": ".github/workflows/test.yml", "state": "active"},
				{"id": 43, "name": "Check", "path": ".github/workflows/check.yml", "state": "active"}
			]}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	client := New("")
	client.baseURL = server.URL

	repo, err := client.GetRepo(context.Background(), "owner", "repo")
	if err != nil {
		t.Fatalf("GetRepo error = %v", err)
	}
	if repo.DefaultBranch != "main" {
		t.Errorf("default branch = %q", repo.DefaultBranch)
	}
	if repo.Public() {
		t.Error("a private repository reads as public")
	}

	workflows, err := client.ListWorkflows(context.Background(), "owner", "repo")
	if err != nil {
		t.Fatalf("ListWorkflows error = %v", err)
	}
	if len(workflows) != 2 || workflows[0].ID != 42 || workflows[1].Path != ".github/workflows/check.yml" {
		t.Errorf("workflows = %+v", workflows)
	}
}

func TestSecondaryRateLimitIsRateLimited(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4800")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`)
	}))
	defer server.Close()

	client := New("token")
	client.baseURL = server.URL
	client.backoff = time.Millisecond

	_, err := client.ListWorkflows(context.Background(), "owner", "repo")
	if !IsRateLimited(err) {
		t.Errorf("IsRateLimited(%v) = false, want true", err)
	}
}

func TestRateLimitedResponseIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"message":"slow down"}`)
	}))
	defer server.Close()

	client := New("token")
	client.baseURL = server.URL
	client.backoff = time.Millisecond

	if _, err := client.ListWorkflows(context.Background(), "owner", "repo"); !IsRateLimited(err) {
		t.Fatalf("error = %v, want rate limited", err)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1: a rate-limited request must wait for Retry-After, not be retried", calls.Load())
	}
}

func TestRateLimitRetryAfter(t *testing.T) {
	reset := time.Now().Add(10 * time.Minute).Unix()
	for _, tc := range []struct {
		name    string
		status  int
		headers map[string]string
		min     time.Duration
		max     time.Duration
	}{
		{"retry-after", http.StatusTooManyRequests, map[string]string{"Retry-After": "30"}, 30 * time.Second, 30 * time.Second},
		{"reset", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(reset)}, 9 * time.Minute, 10 * time.Minute},
		{"secondary without header", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "10"}, time.Minute, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for key, value := range tc.headers {
					w.Header().Set(key, value)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit"}`)
			}))
			defer server.Close()
			client := New("token")
			client.baseURL = server.URL

			_, err := client.GetRun(context.Background(), "owner", "repo", 1)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || !apiErr.RateLimited {
				t.Fatalf("error = %v, want rate limited", err)
			}
			if apiErr.RetryAfter < tc.min || apiErr.RetryAfter > tc.max {
				t.Errorf("RetryAfter = %v, want between %v and %v", apiErr.RetryAfter, tc.min, tc.max)
			}
		})
	}
}

func TestGetRunAndRepoRunsByStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/actions/runs/11":
			w.Write(runRaw(11))
		case "/repos/owner/repo/actions/runs/13/attempts/2":
			w.Write(runRaw(13))
		case "/repos/owner/repo/actions/runs":
			if r.URL.Query().Get("status") != "in_progress" {
				t.Errorf("status = %q", r.URL.Query().Get("status"))
			}
			fmt.Fprintf(w, `{"total_count": 1, "workflow_runs": [%s]}`, runRaw(12))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New("token")
	client.baseURL = server.URL

	run, err := client.GetRun(context.Background(), "owner", "repo", 11)
	if err != nil || run.ID != 11 || len(run.Raw) == 0 {
		t.Fatalf("GetRun = %+v, %v", run, err)
	}
	attempt, err := client.GetRunAttempt(context.Background(), "owner", "repo", 13, 2)
	if err != nil || attempt.ID != 13 || len(attempt.Raw) == 0 {
		t.Fatalf("GetRunAttempt = %+v, %v", attempt, err)
	}
	page, err := client.ListRepoRuns(context.Background(), "owner", "repo", ListRunsOptions{Page: 1, Status: "in_progress"})
	if err != nil || len(page.Runs) != 1 || page.Runs[0].ID != 12 {
		t.Fatalf("ListRepoRuns = %+v, %v", page, err)
	}
}
