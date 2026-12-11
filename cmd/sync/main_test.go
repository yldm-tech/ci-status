package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yldm-tech/ci-status/internal/github"
	"github.com/yldm-tech/ci-status/internal/ingest"
	"github.com/yldm-tech/ci-status/internal/model"
	"github.com/yldm-tech/ci-status/internal/store"
)

// fakeGitHub answers discovery and repository lookups; every other call fails, so a sync started by a test ends quickly.
type fakeGitHub struct {
	repos []github.Repo
	info  map[string]github.RepoInfo
}

func (f *fakeGitHub) ListOrgRepos(context.Context, string, bool) ([]github.Repo, error) {
	return f.repos, nil
}

func (f *fakeGitHub) GetRepo(_ context.Context, owner, repo string) (*github.RepoInfo, error) {
	info, ok := f.info[strings.ToLower(owner+"/"+repo)]
	if !ok {
		return nil, &github.APIError{Status: 404, Message: "Not Found"}
	}
	return &info, nil
}

func (f *fakeGitHub) GetRepoByID(_ context.Context, id int64) (*github.RepoInfo, error) {
	for _, info := range f.info {
		if info.ID == id {
			return &info, nil
		}
	}
	return nil, &github.APIError{Status: 404, Message: "Not Found"}
}

func (f *fakeGitHub) ListWorkflows(context.Context, string, string) ([]github.Workflow, error) {
	return nil, errors.New("not served")
}

func (f *fakeGitHub) ListWorkflowRuns(context.Context, string, string, int64, github.ListRunsOptions) (*github.RunsPage, error) {
	return nil, errors.New("not served")
}

func (f *fakeGitHub) ListJobs(context.Context, string, string, int64) (*github.JobsPage, error) {
	return nil, errors.New("not served")
}

func (f *fakeGitHub) ListRepoRuns(context.Context, string, string, github.ListRunsOptions) (*github.RunsPage, error) {
	return nil, errors.New("not served")
}

func (f *fakeGitHub) GetRun(context.Context, string, string, int64) (*github.RunPayload, error) {
	return nil, errors.New("not served")
}

func (f *fakeGitHub) GetRunAttempt(context.Context, string, string, int64, int) (*github.RunPayload, error) {
	return nil, errors.New("not served")
}

// testDatabase creates a fresh database on the server named by CI_STATUS_TEST_DATABASE_URL and returns its URL and migrated store; the test is skipped when the variable is unset.
func testDatabase(t *testing.T) (string, *store.Store) {
	t.Helper()
	dsn := os.Getenv("CI_STATUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("CI_STATUS_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	name := fmt.Sprintf("ci_status_sync_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	testURL, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	testURL.Path = "/" + name
	db, err := store.Open(ctx, testURL.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return testURL.String(), db
}

func addProject(t *testing.T, db *store.Store, fullName string, archived bool) model.Project {
	t.Helper()
	owner, _, _ := strings.Cut(fullName, "/")
	orgID, err := db.UpsertOrg(context.Background(), owner)
	if err != nil {
		t.Fatalf("UpsertOrg: %v", err)
	}
	project, err := db.UpsertProject(context.Background(), orgID, 0, fullName, archived)
	if err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	return project
}

func newTestService(gh github.Client, db *store.Store) *ingest.Service {
	return ingest.New(gh, db, ingest.Options{Logf: func(string, ...any) {}})
}

func TestRunRejectsPositionalArguments(t *testing.T) {
	for _, args := range [][]string{
		{"nsgo-dev/ci-status"},
		{"-all", "extra", "-max-pages", "10"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, &stdout, &stderr, func(string) github.Client { return &fakeGitHub{} })
		if code != 2 {
			t.Errorf("run(%q) = %d, want 2", args, code)
		}
		if !strings.Contains(stderr.String(), "Usage") {
			t.Errorf("run(%q) stderr = %q, want usage", args, stderr.String())
		}
	}
}

func TestSignalContextCancelsOnSIGTERM(t *testing.T) {
	ctx, stop := signalContext(context.Background())
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM did not cancel the sync context")
	}
}

type fakeSyncer struct {
	calls  int
	cancel context.CancelFunc
	result model.SyncResult
	err    error
}

func (f *fakeSyncer) SyncProject(_ context.Context, project model.Project, _ int) (model.SyncResult, error) {
	f.calls++
	if f.cancel != nil {
		f.cancel()
	}
	result := f.result
	result.ProjectFullName = project.FullName
	return result, f.err
}

func TestSyncTargetsStopsWhenInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	syncer := &fakeSyncer{cancel: cancel, result: model.SyncResult{Status: "failed", Error: "context canceled"}}
	targets := []model.Project{{FullName: "a/one"}, {FullName: "a/two"}, {FullName: "a/three"}}

	results, failed := syncTargets(ctx, syncer, targets, 3, io.Discard)
	if syncer.calls != 1 || len(results) != 1 {
		t.Errorf("synced %d projects and reported %d after the interrupt, want 1 and 1", syncer.calls, len(results))
	}
	if !failed {
		t.Error("an interrupted sync reported success")
	}
}

func TestSyncTargetsFailsOnReturnedError(t *testing.T) {
	syncer := &fakeSyncer{result: model.SyncResult{Status: "not_modified"}, err: errors.New("save workflow state: connection reset")}
	_, failed := syncTargets(context.Background(), syncer, []model.Project{{FullName: "a/one"}}, 3, io.Discard)
	if !failed {
		t.Error("an error returned by SyncProject did not fail the run")
	}
}

func TestCollectTargetsOrgLimitsToThatOrg(t *testing.T) {
	_, db := testDatabase(t)
	addProject(t, db, "other/one", false)
	addProject(t, db, "other/two", false)
	want := addProject(t, db, "nsgo-dev/ci-status", false)

	targets, err := collectTargets(context.Background(), db, newTestService(&fakeGitHub{}, db), nil, "NSGo-Dev", false, 6)
	if err != nil {
		t.Fatalf("collectTargets error = %v", err)
	}
	if len(targets) != 1 || targets[0].ID != want.ID {
		t.Errorf("targets = %+v, want only nsgo-dev/ci-status", targets)
	}
}

func TestCollectTargetsAllHasNoCap(t *testing.T) {
	_, db := testDatabase(t)
	const total = 1005
	for i := 0; i < total; i++ {
		addProject(t, db, fmt.Sprintf("nsgo-dev/repo-%04d", i), false)
	}
	targets, err := collectTargets(context.Background(), db, newTestService(&fakeGitHub{}, db), nil, "", true, 6)
	if err != nil {
		t.Fatalf("collectTargets error = %v", err)
	}
	if len(targets) != total {
		t.Errorf("-all returned %d projects, want %d", len(targets), total)
	}
}

func TestCollectTargetsProjectNames(t *testing.T) {
	_, db := testDatabase(t)
	existing := addProject(t, db, "nsgo-dev/ci-status", false)
	archived := addProject(t, db, "nsgo-dev/old-repo", true)
	gh := &fakeGitHub{info: map[string]github.RepoInfo{
		"nsgo-dev/ci-status": {ID: 1, FullName: "nsgo-dev/ci-status"},
		"nsgo-dev/old-repo":  {ID: 2, FullName: "nsgo-dev/old-repo", Archived: true},
	}}
	svc := newTestService(gh, db)
	ctx := context.Background()

	for _, name := range []string{"nsgo-dev/", "nsgo-dev/ci-status/extra", "nsgo-dev//x", "/ci-status", "nsgo-dev"} {
		if _, err := collectTargets(ctx, db, svc, projectList{name}, "", false, 6); err == nil {
			t.Errorf("collectTargets(%q) error = nil, want invalid project", name)
		}
	}

	targets, err := collectTargets(ctx, db, svc, projectList{"NSGo-Dev/CI-Status", "nsgo-dev/old-repo"}, "", false, 6)
	if err != nil {
		t.Fatalf("collectTargets error = %v", err)
	}
	if len(targets) != 2 || targets[0].ID != existing.ID || targets[1].ID != archived.ID {
		t.Errorf("targets = %+v, want the stored ci-status and old-repo projects", targets)
	}

	projects, err := db.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 {
		t.Errorf("projects after -project = %+v, want the 2 stored ones", projects)
	}
	for _, project := range projects {
		if project.OrgLogin != "nsgo-dev" {
			t.Errorf("project %s belongs to org %q, want nsgo-dev", project.FullName, project.OrgLogin)
		}
		if project.FullName == "nsgo-dev/old-repo" && !project.Archived {
			t.Error("-project un-archived nsgo-dev/old-repo")
		}
	}
}

func TestRunJSONOutputIsValid(t *testing.T) {
	dsn, _ := testDatabase(t)
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("GITHUB_TOKEN", "test")
	newClient := func(string) github.Client { return &fakeGitHub{} }

	for _, args := range [][]string{{"-json"}, {"-json", "-org", "nsgo-dev", "-all"}, {"-json", "-migrate-only"}} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), args, &stdout, &stderr, newClient); code != 0 {
			t.Fatalf("run(%q) = %d, stderr %q", args, code, stderr.String())
		}
		var results []model.SyncResult
		if err := json.Unmarshal(stdout.Bytes(), &results); err != nil {
			t.Errorf("run(%q) stdout is not JSON: %v\n%s", args, err, stdout.String())
		}
	}
}

func TestSyncTargetsFailsWhenSkipped(t *testing.T) {
	syncer := &fakeSyncer{result: model.SyncResult{Status: "skipped", Error: "another sync holds the project lock"}}
	_, failed := syncTargets(context.Background(), syncer, []model.Project{{FullName: "a/one"}}, 3, io.Discard)
	if !failed {
		t.Error("a sync skipped because another sync holds the lock reported success")
	}
}

func TestRunRejectsMalformedProjectBeforeSideEffects(t *testing.T) {
	// Without a database or token the bad argument must still be the error reported, which shows it is rejected before the database is opened and -org discovery runs.
	t.Setenv("DATABASE_URL", "")
	t.Setenv("GITHUB_TOKEN", "")
	for _, args := range [][]string{
		{"-project", "nsgo-dev"},
		{"-org", "nsgo-dev", "-project", "nsgo-dev"},
		{"-project", "nsgo-dev/ci-status", "-project", "a/b/c"},
		{"-project", "../meta"},
		{"-project", "./user"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, &stdout, &stderr, func(string) github.Client { return &fakeGitHub{} })
		if code != 2 {
			t.Errorf("run(%q) = %d, want 2; stderr %q", args, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "invalid project") {
			t.Errorf("run(%q) stderr = %q, want the invalid project error", args, stderr.String())
		}
	}
}
