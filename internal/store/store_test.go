package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yldm-tech/ci-status/internal/model"
)

// testStore opens a fresh database on the server named by CI_STATUS_TEST_DATABASE_URL (a postgres:// URL) and migrates it; the test is skipped when the variable is unset.
func testStore(t *testing.T) *Store {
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
	name := fmt.Sprintf("ci_status_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	testURL, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	testURL.Path = "/" + name
	st, err := Open(ctx, testURL.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		st.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+name)
		_ = admin.Close(context.Background())
	})
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

func testProject(t *testing.T, st *Store, fullName string) model.Project {
	t.Helper()
	ctx := context.Background()
	orgID, err := st.UpsertOrg(ctx, "nsgo-dev")
	if err != nil {
		t.Fatalf("UpsertOrg: %v", err)
	}
	project, err := st.UpsertProject(ctx, orgID, 0, fullName, false)
	if err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	return project
}

func TestUpsertWorkflowKeepsManualSelection(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")

	_ = st.UpsertWorkflow(ctx, project.ID, 1, "Release", "release.yml", false)
	_ = st.UpsertWorkflow(ctx, project.ID, 2, "Build docs", "docs.yml", true)
	if _, err := st.pool.Exec(ctx, `UPDATE project_workflows SET selected = NOT selected WHERE project_id = $1`, project.ID); err != nil {
		t.Fatalf("manual update: %v", err)
	}
	// The daily refresh offers the heuristic again.
	_ = st.UpsertWorkflow(ctx, project.ID, 1, "Release", "release.yml", false)
	_ = st.UpsertWorkflow(ctx, project.ID, 2, "Build docs", "docs.yml", true)

	selected, err := st.ListSelectedWorkflows(ctx, project.ID)
	if err != nil {
		t.Fatalf("ListSelectedWorkflows: %v", err)
	}
	if len(selected) != 1 || selected[0].Name != "Release" {
		t.Errorf("selected = %+v, want only the manually selected Release", selected)
	}

	// A heuristic change still applies to a workflow nobody changed by hand.
	_ = st.UpsertWorkflow(ctx, project.ID, 3, "Lint", "lint.yml", true)
	_ = st.UpsertWorkflow(ctx, project.ID, 3, "Lint", "lint.yml", false)
	selected, _ = st.ListSelectedWorkflows(ctx, project.ID)
	if len(selected) != 1 {
		t.Errorf("selected after the heuristic deselected Lint = %+v", selected)
	}
}

func TestJobTimingExcludesQueueTime(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	created := time.Date(2026, 12, 7, 11, 24, 35, 0, time.UTC)
	jobStart := created.Add(2 * time.Hour)
	completed := jobStart.Add(18 * time.Minute)
	metric := model.Metric{
		RunID: 7, WorkflowID: 42, Workflow: "CI", Status: "completed", Conclusion: "success",
		CreatedAt: created, StartedAt: &created, CompletedAt: &completed,
		DurationSec: int64(completed.Sub(created).Seconds()),
	}
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":7}`), nil, metric); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	jobEnd := completed
	jobs := []model.Job{{JobID: 1, RunID: 7, WorkflowID: 42, Name: "test", Status: "completed", Conclusion: "success", StartedAt: &jobStart, CompletedAt: &jobEnd, DurationSec: 18 * 60}}
	if err := st.SaveJobs(ctx, project.ID, 7, 1, 0, nil, jobs); err != nil {
		t.Fatalf("SaveJobs: %v", err)
	}
	// The next listing carries GitHub's run_started_at again.
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":7}`), nil, metric); err != nil {
		t.Fatalf("second UpsertRun: %v", err)
	}

	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	row := rows[0]
	if row.DurationSec != 18*60 {
		t.Errorf("duration = %ds, want %ds without the queue", row.DurationSec, 18*60)
	}
	if row.StartedAt == nil || !row.StartedAt.Equal(jobStart) {
		t.Errorf("started = %v, want the first job start %v", row.StartedAt, jobStart)
	}

	// A re-run is a new attempt: GitHub's new timing replaces the old job timing.
	rerunStart := completed.Add(time.Hour)
	rerunEnd := rerunStart.Add(5 * time.Minute)
	metric.StartedAt, metric.CompletedAt = &rerunStart, &rerunEnd
	metric.DurationSec = 300
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":7}`), nil, metric); err != nil {
		t.Fatalf("re-run UpsertRun: %v", err)
	}
	rows, _ = st.ListAllMetricRows(ctx)
	if rows[0].DurationSec != 300 || !rows[0].StartedAt.Equal(rerunStart) {
		t.Errorf("re-run row = %+v, want the new attempt's timing", rows[0])
	}
}

func TestUpsertProjectFollowsRename(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")

	legacy, err := st.UpsertProject(ctx, orgID, 0, "nsgo-dev/foo", false)
	if err != nil {
		t.Fatalf("legacy upsert: %v", err)
	}
	claimed, err := st.UpsertProject(ctx, orgID, 7, "nsgo-dev/foo", false)
	if err != nil || claimed.ID != legacy.ID {
		t.Fatalf("claim by name = %+v, %v; want project %d", claimed, err, legacy.ID)
	}
	for _, name := range []string{"nsgo-dev/bar", "nsgo-dev/Bar"} {
		renamed, err := st.UpsertProject(ctx, orgID, 7, name, false)
		if err != nil {
			t.Fatalf("rename to %s: %v", name, err)
		}
		if renamed.ID != legacy.ID || renamed.FullName != name {
			t.Errorf("rename to %s = %+v, want project %d renamed", name, renamed, legacy.ID)
		}
	}
	projects, _ := st.ListProjects(ctx)
	if len(projects) != 1 {
		t.Errorf("projects = %d, want 1", len(projects))
	}
}

func TestWorkflowSyncState(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	if err := st.SetWorkflowBackfill(ctx, project.ID, 42, 1100, 4); err != nil {
		t.Fatalf("SetWorkflowBackfill: %v", err)
	}
	workflows, _ := st.ListSelectedWorkflows(ctx, project.ID)
	if len(workflows) != 1 || workflows[0].BackfillTopRunID != 1100 || workflows[0].BackfillPage != 4 {
		t.Errorf("workflows = %+v", workflows)
	}

	completed := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	for _, run := range []struct {
		id     int64
		status string
	}{{1, "completed"}, {2, "in_progress"}, {3, "queued"}, {4, "in_progress"}} {
		metric := model.Metric{RunID: run.id, WorkflowID: 42, Status: run.status, CreatedAt: completed}
		if run.status == "completed" {
			metric.CompletedAt = &completed
		}
		if _, err := st.UpsertRun(ctx, project.ID, []byte(`{}`), nil, metric); err != nil {
			t.Fatalf("UpsertRun: %v", err)
		}
	}
	unfinished, err := st.UnfinishedRuns(ctx, project.ID, 42, 4, 4, 10)
	if err != nil || fmt.Sprint(unfinished) != "[2 3]" {
		t.Errorf("UnfinishedRuns = %v, %v; want [2 3]", unfinished, err)
	}
	_ = st.SaveJobs(ctx, project.ID, 1, 0, 0, nil, nil)
	fetched, err := st.JobsFetched(ctx, project.ID, []int64{1, 2})
	if err != nil || !fetched[1] || fetched[2] {
		t.Errorf("JobsFetched = %v, %v", fetched, err)
	}
}

func upsertTestRun(t *testing.T, st *Store, projectID int64, metric model.Metric) {
	t.Helper()
	if _, err := st.UpsertRun(context.Background(), projectID, []byte(`{}`), nil, metric); err != nil {
		t.Fatalf("UpsertRun %d: %v", metric.RunID, err)
	}
}

func completedRun(id, workflowID int64, conclusion string, created time.Time) model.Metric {
	completed := created.Add(10 * time.Minute)
	return model.Metric{RunID: id, WorkflowID: workflowID, Workflow: "CI", Status: "completed",
		Conclusion: conclusion, CreatedAt: created, StartedAt: &created, CompletedAt: &completed, DurationSec: 600}
}

func TestJobCandidatesSkipUnfinishedRuns(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	upsertTestRun(t, st, project.ID, completedRun(1, 42, "success", day))
	running := day.Add(time.Hour)
	upsertTestRun(t, st, project.ID, model.Metric{RunID: 2, WorkflowID: 42, Workflow: "CI", Status: "in_progress", CreatedAt: running, StartedAt: &running})

	candidates, err := st.JobCandidates(ctx, project.ID, 42, day.Add(-time.Hour), 10)
	if err != nil || fmt.Sprint(candidates) != "[1]" {
		t.Errorf("JobCandidates = %v, %v; want only the completed run [1]", candidates, err)
	}
}

func TestJobCandidatesSampleTwoNewestPerDay(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	for id := int64(1); id <= 6; id++ {
		upsertTestRun(t, st, project.ID, completedRun(id, 42, "success", day.Add(time.Duration(id)*time.Minute)))
	}
	var fetched []int64
	for range 3 {
		candidates, err := st.JobCandidates(ctx, project.ID, 42, day.Add(-time.Hour), 10)
		if err != nil {
			t.Fatalf("JobCandidates: %v", err)
		}
		for _, id := range candidates {
			if err := st.SaveJobs(ctx, project.ID, id, 0, 0, nil, nil); err != nil {
				t.Fatalf("SaveJobs: %v", err)
			}
			fetched = append(fetched, id)
		}
	}
	if fmt.Sprint(fetched) != "[6 5]" {
		t.Errorf("fetched = %v, want only the two newest runs [6 5]", fetched)
	}
}

func TestJobCandidatesRereadReRunJobs(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	failed := completedRun(1, 42, "failure", day)
	upsertTestRun(t, st, project.ID, failed)
	jobEnd := day.Add(5 * time.Minute)
	jobs := []model.Job{{JobID: 10, RunID: 1, WorkflowID: 42, Name: "build", Status: "completed", Conclusion: "failure", StartedAt: &day, CompletedAt: &jobEnd, DurationSec: 300}}
	if err := st.SaveJobs(ctx, project.ID, 1, 1, 1, nil, jobs); err != nil {
		t.Fatalf("SaveJobs: %v", err)
	}
	// Two newer runs of the same day take the two newest slots.
	upsertTestRun(t, st, project.ID, completedRun(2, 42, "success", day.Add(time.Minute)))
	upsertTestRun(t, st, project.ID, completedRun(3, 42, "success", day.Add(2*time.Minute)))

	// "Re-run failed jobs" succeeds: GitHub keeps the run id and reports a new completion.
	rerun := completedRun(1, 42, "success", day)
	rerunEnd := day.Add(3 * time.Hour)
	rerun.CompletedAt = &rerunEnd
	upsertTestRun(t, st, project.ID, rerun)

	candidates, err := st.JobCandidates(ctx, project.ID, 42, day.Add(-time.Hour), 10)
	if err != nil {
		t.Fatalf("JobCandidates: %v", err)
	}
	found := false
	for _, id := range candidates {
		found = found || id == 1
	}
	if !found {
		t.Errorf("JobCandidates = %v, want the re-run 1 whose stored jobs belong to the failed attempt", candidates)
	}
}

func TestMigrateConcurrently(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if _, err := st.pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	errs := make(chan error, 4)
	for range 4 {
		go func() { errs <- st.Migrate(ctx) }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Errorf("concurrent Migrate: %v", err)
		}
	}
}

func TestLatestSyncsReportsTheProjectSync(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")

	pass, _ := st.StartSyncRun(ctx, &project.ID, "project", "")
	build, _ := st.StartSyncRun(ctx, &project.ID, "workflow", "build")
	_ = st.FinishSyncRun(ctx, build, model.SyncResult{Status: "failed", Error: "boom"})
	test, _ := st.StartSyncRun(ctx, &project.ID, "workflow", "test")
	_ = st.FinishSyncRun(ctx, test, model.SyncResult{Status: "done"})
	_ = st.FinishSyncRun(ctx, pass, model.SyncResult{Status: "done", Error: "build: boom"})
	// The next pass has started and is still running.
	_, _ = st.StartSyncRun(ctx, &project.ID, "project", "")
	_, _ = st.StartSyncRun(ctx, &project.ID, "workflow", "build")

	syncs, err := st.LatestSyncs(ctx)
	if err != nil {
		t.Fatalf("LatestSyncs: %v", err)
	}
	got := syncs[project.ID]
	if got.ID != pass || got.Error != "build: boom" {
		t.Errorf("last sync = %+v, want the finished project sync %d", got, pass)
	}
}

func TestRunListsBreakTiesByRunID(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", true)
	_ = st.UpsertWorkflow(ctx, project.ID, 2, "Test", "test.yml", true)

	// One push starts both workflows in the same second.
	base := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	const pairs = 50
	for i := range pairs {
		created := base.Add(time.Duration(i) * time.Minute)
		upsertTestRun(t, st, project.ID, completedRun(int64(2*i+1), 1, "success", created))
		upsertTestRun(t, st, project.ID, completedRun(int64(2*i+2), 2, "success", created))
	}

	// Pages are only disjoint when the order is total: newest first, then the higher run id.
	all, err := st.ListRuns(ctx, project.ID, 2*pairs, 0)
	if err != nil || len(all) != 2*pairs {
		t.Fatalf("ListRuns = %d rows, %v", len(all), err)
	}
	for i := 1; i < len(all); i++ {
		prev, cur := all[i-1], all[i]
		if cur.CreatedAt.After(prev.CreatedAt) || (cur.CreatedAt.Equal(prev.CreatedAt) && cur.RunID > prev.RunID) {
			t.Fatalf("run %d follows run %d; want created_at DESC, run_id DESC", cur.RunID, prev.RunID)
		}
	}
	seen := map[int64]bool{}
	const limit = 7
	for offset := 0; offset < 2*pairs; offset += limit {
		runs, err := st.ListRuns(ctx, project.ID, limit, offset)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		for _, run := range runs {
			if seen[run.RunID] {
				t.Errorf("run %d appears on two pages", run.RunID)
			}
			seen[run.RunID] = true
		}
	}
	if len(seen) != 2*pairs {
		t.Errorf("pages hold %d distinct runs, want %d", len(seen), 2*pairs)
	}

	newest := int64(2 * pairs)
	last, err := st.LastRuns(ctx)
	if err != nil || last[project.ID].RunID != newest {
		t.Errorf("LastRuns = %d, %v; want the higher run id %d", last[project.ID].RunID, err, newest)
	}
	recent, err := st.ListRecentRuns(ctx, 1)
	if err != nil || len(recent) != 1 || recent[0].RunID != newest {
		t.Errorf("ListRecentRuns = %+v, %v; want run %d first", recent, err, newest)
	}
}

func TestLastRunsBreakTiesByRunID(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", true)
	_ = st.UpsertWorkflow(ctx, project.ID, 2, "Test", "test.yml", true)

	created := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	// A re-created workflow run and its predecessor share a creation second; the higher id is the later one.
	upsertTestRun(t, st, project.ID, completedRun(1, 1, "failure", created))
	upsertTestRun(t, st, project.ID, completedRun(2, 1, "success", created))
	last, err := st.LastRunsByWorkflow(ctx)
	if err != nil || last[project.ID][1].RunID != 2 {
		t.Errorf("LastRunsByWorkflow = %d, %v; want run 2", last[project.ID][1].RunID, err)
	}
	// Another workflow of the same push, started in the same second.
	upsertTestRun(t, st, project.ID, completedRun(3, 2, "success", created))
	byProject, err := st.LastRuns(ctx)
	if err != nil || byProject[project.ID].RunID != 3 {
		t.Errorf("LastRuns = %d, %v; want run 3", byProject[project.ID].RunID, err)
	}

	running := created.Add(time.Hour)
	for _, id := range []int64{4, 5} {
		upsertTestRun(t, st, project.ID, model.Metric{RunID: id, WorkflowID: id%2 + 1, Workflow: "CI", Status: "in_progress", CreatedAt: running, StartedAt: &running})
	}
	active, err := st.ListActiveRuns(ctx, created)
	if err != nil || len(active) != 2 || active[0].RunID != 5 {
		t.Errorf("ListActiveRuns = %+v, %v; want run 5 first", active, err)
	}
}

func TestMigrationRereadsJobsReadMidRun(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	upsertTestRun(t, st, project.ID, completedRun(1, 42, "success", day))
	upsertTestRun(t, st, project.ID, completedRun(2, 42, "success", day.Add(time.Minute)))
	// Run 1's jobs were read while it was running, before the run's completion reset its fetch mark.
	partial := []model.Job{{JobID: 10, RunID: 1, WorkflowID: 42, Name: "test (windows-latest)", Status: "in_progress", StartedAt: &day}}
	_ = st.SaveJobs(ctx, project.ID, 1, 1, 0, nil, partial)
	_ = st.SaveJobs(ctx, project.ID, 2, 0, 0, nil, nil)

	if _, err := st.pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = '0006_reread_partial_jobs.sql'`); err != nil {
		t.Fatalf("forget migration: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	fetched, err := st.JobsFetched(ctx, project.ID, []int64{1, 2})
	if err != nil || fetched[1] || !fetched[2] {
		t.Errorf("JobsFetched = %v, %v; want only run 2 kept", fetched, err)
	}
	candidates, _ := st.JobCandidates(ctx, project.ID, 42, day.Add(-time.Hour), 10)
	if fmt.Sprint(candidates) != "[1]" {
		t.Errorf("JobCandidates = %v, want run 1 read again", candidates)
	}
}

func TestDeleteProjectRemovesEverythingServed(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	kept := testProject(t, st, "nsgo-dev/nsgo")
	gone := testProject(t, st, "nsgo-dev/secret")

	for _, project := range []model.Project{kept, gone} {
		_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", true)
		if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":7}`), nil, model.Metric{RunID: 7, WorkflowID: 1, Workflow: "CI", Status: "completed", Conclusion: "failure", CreatedAt: time.Now()}); err != nil {
			t.Fatalf("UpsertRun: %v", err)
		}
		if err := st.SaveJobs(ctx, project.ID, 7, 1, 1, []byte(`[]`), []model.Job{{JobID: 1, RunID: 7, WorkflowID: 1, Name: "test", Conclusion: "failure"}}); err != nil {
			t.Fatalf("SaveJobs: %v", err)
		}
		syncID, _ := st.StartSyncRun(ctx, &project.ID, "project", "")
		_ = st.FinishSyncRun(ctx, syncID, model.SyncResult{Status: "done"})
	}

	orgProjects, err := st.ListOrgProjects(ctx, gone.OrgID)
	if err != nil || len(orgProjects) != 2 {
		t.Fatalf("ListOrgProjects = %d projects, %v; want 2", len(orgProjects), err)
	}
	if err := st.DeleteProject(ctx, gone.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	projects, _ := st.ListProjects(ctx)
	runs, _ := st.ListRecentRuns(ctx, 10)
	syncs, _ := st.ListSyncs(ctx, 10)
	jobs, _ := st.AllLatestJobs(ctx)
	if len(projects) != 1 || projects[0].ID != kept.ID {
		t.Errorf("projects = %+v, want only %s", projects, kept.FullName)
	}
	for _, run := range runs {
		if run.Project == gone.FullName {
			t.Errorf("run of the deleted project is still listed: %+v", run)
		}
	}
	for _, sync := range syncs {
		if sync.ProjectID != nil && *sync.ProjectID == gone.ID {
			t.Errorf("sync of the deleted project is still listed: %+v", sync)
		}
	}
	if _, ok := jobs[gone.ID]; ok {
		t.Error("jobs of the deleted project are still listed")
	}
	if len(runs) != 1 || len(syncs) != 1 || len(jobs[kept.ID]) == 0 {
		t.Errorf("runs = %d, syncs = %d, jobs = %d; want the kept project's rows untouched", len(runs), len(syncs), len(jobs[kept.ID]))
	}
}

func TestJobCandidatesRereadReRunsOlderThanTheWindow(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	old := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	upsertTestRun(t, st, project.ID, completedRun(1, 42, "failure", old))
	jobEnd := old.Add(5 * time.Minute)
	jobs := []model.Job{{JobID: 10, RunID: 1, WorkflowID: 42, Name: "build", Status: "completed", Conclusion: "failure", StartedAt: &old, CompletedAt: &jobEnd, DurationSec: 300}}
	if err := st.SaveJobs(ctx, project.ID, 1, 1, 1, nil, jobs); err != nil {
		t.Fatalf("SaveJobs: %v", err)
	}
	// The run is re-run and passes a month later, long after the sample window moved past its creation day.
	rerun := completedRun(1, 42, "success", old)
	rerunEnd := old.Add(30 * 24 * time.Hour)
	rerun.CompletedAt = &rerunEnd
	upsertTestRun(t, st, project.ID, rerun)

	since := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	candidates, err := st.JobCandidates(ctx, project.ID, 42, since, 10)
	if err != nil || fmt.Sprint(candidates) != "[1]" {
		t.Errorf("JobCandidates = %v, %v; want the re-run [1] whose stored jobs belong to the failed attempt", candidates, err)
	}
}

func TestJobCandidatesReadUnusuallyLongRuns(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	// Run 1 waited over two hours for a runner; its run-level duration is far above the workflow's usual ten minutes.
	long := completedRun(1, 42, "success", day)
	longEnd := day.Add(142 * time.Minute)
	long.CompletedAt, long.DurationSec = &longEnd, int64((142 * time.Minute).Seconds())
	upsertTestRun(t, st, project.ID, long)
	for id := int64(2); id <= 6; id++ {
		upsertTestRun(t, st, project.ID, completedRun(id, 42, "success", day.Add(time.Duration(id)*time.Minute)))
	}

	candidates, err := st.JobCandidates(ctx, project.ID, 42, day.Add(-time.Hour), 10)
	if err != nil || fmt.Sprint(candidates) != "[6 5 1]" {
		t.Errorf("JobCandidates = %v, %v; want the two newest runs and the unusually long run [6 5 1]", candidates, err)
	}
}

func TestMigrationScrubsSyncErrorsAndETags(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)
	if err := st.SaveWorkflowETag(ctx, project.ID, 42, `W/"page1"`); err != nil {
		t.Fatalf("SaveWorkflowETag: %v", err)
	}
	want := map[string]string{
		`failed to connect to user=ci_status database=ci_status host=10.0.0.5: dial error`: "internal error",
		`workflow CI page 2: github api: status 502: Bad Gateway`:                          "github api: status 502: Bad Gateway",
		`paused by a GitHub rate limit`:                                                    "paused by a GitHub rate limit",
		`list runs: context deadline exceeded`:                                             "context deadline exceeded",
		``:                                                                                 ``,
	}
	ids := map[int64]string{}
	for raw := range want {
		id, err := st.StartSyncRun(ctx, &project.ID, "workflow", "CI")
		if err != nil {
			t.Fatalf("StartSyncRun: %v", err)
		}
		if _, err := st.pool.Exec(ctx, `UPDATE sync_runs SET error = $2 WHERE id = $1`, id, raw); err != nil {
			t.Fatal(err)
		}
		ids[id] = raw
	}

	if _, err := st.pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = '0007_scrub_sync_errors.sql'`); err != nil {
		t.Fatalf("forget migration: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for id, raw := range ids {
		var got string
		if err := st.pool.QueryRow(ctx, `SELECT error FROM sync_runs WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want[raw] {
			t.Errorf("error %q became %q, want %q", raw, got, want[raw])
		}
	}
	workflows, err := st.ListSelectedWorkflows(ctx, project.ID)
	if err != nil || len(workflows) != 1 || workflows[0].RunsETag != "" {
		t.Errorf("workflows = %+v, %v; want the stored ETag cleared", workflows, err)
	}
}

func TestSetAsideUnfinishedRuns(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)
	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	for id := int64(1); id <= 3; id++ {
		upsertTestRun(t, st, project.ID, model.Metric{RunID: id, WorkflowID: 42, Workflow: "CI", Status: "queued", CreatedAt: day, StartedAt: &day})
	}
	if err := st.TouchRun(ctx, project.ID, 1); err != nil {
		t.Fatalf("TouchRun: %v", err)
	}
	if err := st.DeleteRun(ctx, project.ID, 2); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	unfinished, err := st.UnfinishedRuns(ctx, project.ID, 42, 0, 0, 10)
	if err != nil || fmt.Sprint(unfinished) != "[3 1]" {
		t.Errorf("UnfinishedRuns = %v, %v; want [3 1]: run 2 deleted and run 1 moved to the back", unfinished, err)
	}
}

func TestProjectsCarryTheirGitHubID(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")
	project, err := st.UpsertProject(ctx, orgID, 77, "nsgo-dev/nsgo", false)
	if err != nil || project.GitHubID != 77 {
		t.Fatalf("UpsertProject = %+v, %v; want github id 77", project, err)
	}
	listed, err := st.ListOrgProjects(ctx, orgID)
	if err != nil || len(listed) != 1 || listed[0].GitHubID != 77 {
		t.Errorf("ListOrgProjects = %+v, %v; want github id 77", listed, err)
	}
}

func TestUpsertProjectNameReusedByAnotherRepo(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")

	old, err := st.UpsertProject(ctx, orgID, 100, "nsgo-dev/x", false)
	if err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	// org/x was renamed to org/x-legacy and a new repository took the name; the listing returns the new one first.
	reused, err := st.UpsertProject(ctx, orgID, 200, "nsgo-dev/x", false)
	if err != nil {
		t.Fatalf("reused name: %v", err)
	}
	if reused.ID == old.ID || reused.GitHubID != 200 {
		t.Errorf("reused name = %+v; want a new project for github id 200, not project %d", reused, old.ID)
	}
	renamed, err := st.UpsertProject(ctx, orgID, 100, "nsgo-dev/x-legacy", false)
	if err != nil {
		t.Fatalf("renamed: %v", err)
	}
	if renamed.ID != old.ID || renamed.GitHubID != 100 {
		t.Errorf("renamed = %+v; want project %d with github id 100", renamed, old.ID)
	}
}

func TestUpsertProjectRenameOntoAnotherReposOldName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	orgID, _ := st.UpsertOrg(ctx, "nsgo-dev")

	a, _ := st.UpsertProject(ctx, orgID, 1, "nsgo-dev/x", false)
	b, _ := st.UpsertProject(ctx, orgID, 2, "nsgo-dev/y", false)
	// B was renamed to z, then A to y; discovery sees A first.
	gotA, err := st.UpsertProject(ctx, orgID, 1, "nsgo-dev/y", false)
	if err != nil {
		t.Fatalf("rename A: %v", err)
	}
	gotB, err := st.UpsertProject(ctx, orgID, 2, "nsgo-dev/z", false)
	if err != nil {
		t.Fatalf("rename B: %v", err)
	}
	if gotA.ID != a.ID || gotA.GitHubID != 1 || gotA.FullName != "nsgo-dev/y" {
		t.Errorf("A = %+v; want project %d renamed to nsgo-dev/y with github id 1", gotA, a.ID)
	}
	if gotB.ID != b.ID || gotB.GitHubID != 2 || gotB.FullName != "nsgo-dev/z" {
		t.Errorf("B = %+v; want project %d renamed to nsgo-dev/z with github id 2", gotB, b.ID)
	}
	projects, _ := st.ListOrgProjects(ctx, orgID)
	if len(projects) != 2 {
		t.Errorf("projects = %+v; want 2", projects)
	}
}

func TestUpsertWorkflowKeepsManualSelectionAcrossHeuristicFlips(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")

	_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", true)
	if _, err := st.pool.Exec(ctx, `UPDATE project_workflows SET selected = false WHERE project_id = $1`, project.ID); err != nil {
		t.Fatalf("manual update: %v", err)
	}
	// The workflow is disabled, then enabled again.
	_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", false)
	_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", true)
	selected, err := st.ListSelectedWorkflows(ctx, project.ID)
	if err != nil || len(selected) != 0 {
		t.Errorf("selected = %+v, %v; want the manual deselection kept", selected, err)
	}
}

func TestJobTimingIgnoresJobsOfEarlierAttempts(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	created := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	firstEnd := created.Add(10 * time.Minute)
	rerunStart := created.Add(6 * time.Hour)
	rerunJobStart := rerunStart.Add(time.Minute)
	completed := rerunJobStart.Add(8 * time.Minute)
	// GitHub's run_started_at is the start of the latest attempt.
	metric := model.Metric{
		RunID: 7, WorkflowID: 42, Workflow: "CI", Status: "completed", Conclusion: "success",
		CreatedAt: created, StartedAt: &rerunStart, CompletedAt: &completed,
		DurationSec: int64(completed.Sub(rerunStart).Seconds()),
	}
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":7}`), nil, metric); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	// "Re-run failed jobs" keeps the passing build job of attempt 1.
	jobs := []model.Job{
		{JobID: 1, RunID: 7, WorkflowID: 42, Name: "build", Status: "completed", Conclusion: "success", StartedAt: &created, CompletedAt: &firstEnd, DurationSec: 600},
		{JobID: 2, RunID: 7, WorkflowID: 42, Name: "test", Status: "completed", Conclusion: "success", StartedAt: &rerunJobStart, CompletedAt: &completed, DurationSec: 480},
	}
	if err := st.SaveJobs(ctx, project.ID, 7, 2, 0, nil, jobs); err != nil {
		t.Fatalf("SaveJobs: %v", err)
	}
	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if rows[0].DurationSec != 8*60 || rows[0].StartedAt == nil || !rows[0].StartedAt.Equal(rerunJobStart) {
		t.Errorf("row = start %v duration %ds; want start %v duration %ds", rows[0].StartedAt, rows[0].DurationSec, rerunJobStart, 8*60)
	}
}

func TestFindOrgLoginMatchesAnyLetterCase(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	testProject(t, st, "nsgo-dev/nsgo")
	// A stray spelling left by an earlier discovery has no projects.
	if _, err := st.UpsertOrg(ctx, "NSGO-Dev"); err != nil {
		t.Fatalf("UpsertOrg: %v", err)
	}
	for _, typed := range []string{"NSGO-Dev", "Nsgo-DEV", "nsgo-dev"} {
		if got, err := st.FindOrgLogin(ctx, typed); err != nil || got != "nsgo-dev" {
			t.Errorf("FindOrgLogin(%q) = %q, %v; want nsgo-dev, the org with projects", typed, got, err)
		}
	}
	if got, err := st.FindOrgLogin(ctx, "other"); err != nil || got != "" {
		t.Errorf("FindOrgLogin(other) = %q, %v; want none", got, err)
	}
}

func TestDeselectUnlistedWorkflows(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 1, "CI", "ci.yml", true)
	_ = st.UpsertWorkflow(ctx, project.ID, 2, "Build", "build.yml", true)
	_ = st.UpsertWorkflow(ctx, project.ID, 3, "Release", "release.yml", false)
	// Release was selected by hand.
	if _, err := st.pool.Exec(ctx, `UPDATE project_workflows SET selected = true WHERE project_id = $1 AND workflow_id = 3`, project.ID); err != nil {
		t.Fatalf("manual update: %v", err)
	}
	if err := st.DeselectUnlistedWorkflows(ctx, project.ID, []int64{1}); err != nil {
		t.Fatalf("DeselectUnlistedWorkflows: %v", err)
	}
	selected, _ := st.ListSelectedWorkflows(ctx, project.ID)
	if len(selected) != 1 || selected[0].WorkflowID != 1 {
		t.Errorf("selected = %+v, want only the listed CI", selected)
	}
	// Build is listed again and the heuristic takes it back.
	_ = st.UpsertWorkflow(ctx, project.ID, 2, "Build", "build.yml", true)
	if selected, _ := st.ListSelectedWorkflows(ctx, project.ID); len(selected) != 2 {
		t.Errorf("selected after Build returned = %+v, want CI and Build", selected)
	}
	if err := st.DeselectUnlistedWorkflows(ctx, project.ID, nil); err != nil {
		t.Fatalf("DeselectUnlistedWorkflows with no workflows: %v", err)
	}
	if selected, _ := st.ListSelectedWorkflows(ctx, project.ID); len(selected) != 0 {
		t.Errorf("selected with no workflows listed = %+v", selected)
	}
}

func TestJobPlatformRowsCarryTheProject(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	end := start.Add(10 * time.Minute)
	metric := model.Metric{RunID: 7, WorkflowID: 42, Workflow: "CI", Status: "completed", Conclusion: "success",
		CreatedAt: start, StartedAt: &start, CompletedAt: &end, DurationSec: 600}
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":7}`), nil, metric); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	jobs := []model.Job{{JobID: 1, RunID: 7, WorkflowID: 42, Name: "test", Status: "completed", Conclusion: "success", StartedAt: &start, CompletedAt: &end, DurationSec: 600}}
	if err := st.SaveJobs(ctx, project.ID, 7, 1, 0, nil, jobs); err != nil {
		t.Fatalf("SaveJobs: %v", err)
	}
	rows, err := st.JobPlatformRows(ctx, start.Add(-time.Hour))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if rows[0].ProjectID != project.ID {
		t.Errorf("project = %d, want %d so the observatory can keep to its org", rows[0].ProjectID, project.ID)
	}
}

func TestReRunKeepsTheEarlierAttemptsResult(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	created := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	failed := completedRun(1, 42, "failure", created)
	failed.Event, failed.Branch, failed.RunAttempt = "push", "main", 1
	upsertTestRun(t, st, project.ID, failed)

	// "Re-run failed jobs": attempt 2 is running now.
	rerunStart := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	running := failed
	running.Status, running.Conclusion, running.RunAttempt = "in_progress", "", 2
	running.StartedAt, running.CompletedAt, running.DurationSec = &rerunStart, nil, 0
	upsertTestRun(t, st, project.ID, running)

	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	row := rows[0]
	if row.Event != "push" || row.Status != "in_progress" || row.PriorConclusion != "failure" ||
		row.PriorCompletedAt == nil || !row.PriorCompletedAt.Equal(*failed.CompletedAt) {
		t.Errorf("row = %+v, want the running re-run with the failed attempt kept as prior", row)
	}
	active, err := st.ListActiveRuns(ctx, time.Now().Add(-2*time.Hour))
	if err != nil || len(active) != 1 {
		t.Errorf("active = %+v, %v; want the re-run of a run created three hours ago", active, err)
	}

	// The re-run passes; the failed attempt stays as the prior result.
	rerunEnd := rerunStart.Add(4 * time.Minute)
	passed := running
	passed.Status, passed.Conclusion, passed.CompletedAt, passed.DurationSec = "completed", "success", &rerunEnd, 240
	upsertTestRun(t, st, project.ID, passed)
	// A later listing of the same attempt with a moved updated_at is not a new attempt.
	later := rerunEnd.Add(time.Hour)
	passed.CompletedAt = &later
	upsertTestRun(t, st, project.ID, passed)
	rows, _ = st.ListAllMetricRows(ctx)
	if rows[0].Conclusion != "success" || rows[0].PriorConclusion != "failure" || !rows[0].PriorCompletedAt.Equal(*failed.CompletedAt) {
		t.Errorf("row = %+v, want success with the failed attempt as prior", rows[0])
	}

	// A re-run that starts and finishes between two reads is recognised by its attempt number.
	third := passed
	third.RunAttempt, third.Conclusion = 3, "failure"
	thirdEnd := later.Add(time.Hour)
	third.CompletedAt = &thirdEnd
	upsertTestRun(t, st, project.ID, third)
	rows, _ = st.ListAllMetricRows(ctx)
	if rows[0].PriorConclusion != "success" || !rows[0].PriorCompletedAt.Equal(later) {
		t.Errorf("row = %+v, want attempt 2's success as prior", rows[0])
	}
}

func TestLatestCompletedRunsFollowCompletionTime(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	now := time.Now().Truncate(time.Second)
	upsertTestRun(t, st, project.ID, completedRun(1, 42, "success", now.Add(-2*time.Hour)))
	upsertTestRun(t, st, project.ID, completedRun(2, 42, "success", now.Add(-time.Hour)))
	// Run 3 was created two days ago and finished a minute ago.
	old := completedRun(3, 42, "failure", now.Add(-48*time.Hour))
	done := now.Add(-time.Minute)
	old.CompletedAt = &done
	upsertTestRun(t, st, project.ID, old)
	running := completedRun(4, 42, "", now)
	running.Status, running.CompletedAt = "in_progress", nil
	upsertTestRun(t, st, project.ID, running)

	runs, err := st.ListLatestCompletedRuns(ctx, "nsgo-dev", 2, 0)
	if err != nil || len(runs) != 2 || runs[0].RunID != 3 || runs[1].RunID != 2 {
		t.Errorf("runs = %+v, %v; want runs 3 and 2 by completion time", runs, err)
	}
}

func TestLatestCompletedRunsScopeToTheOrgBeforeTheLimit(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	busy := testProject(t, st, "nsgo-dev/busy")
	quiet := testProject(t, st, "nsgo-dev/quiet")
	otherOrg, _ := st.UpsertOrg(ctx, "other")
	other, err := st.UpsertProject(ctx, otherOrg, 0, "other/repo", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []model.Project{busy, quiet, other} {
		_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)
	}
	now := time.Now().Truncate(time.Second)
	upsertTestRun(t, st, quiet.ID, completedRun(1, 42, "success", now.Add(-72*time.Hour)))
	upsertTestRun(t, st, quiet.ID, completedRun(2, 42, "failure", now.Add(-71*time.Hour)))
	for i := int64(0); i < 3; i++ {
		upsertTestRun(t, st, busy.ID, completedRun(10+i, 42, "success", now.Add(-time.Duration(10-i)*time.Hour)))
		upsertTestRun(t, st, other.ID, completedRun(20+i, 42, "success", now.Add(-time.Duration(3-i)*time.Minute)))
	}

	runs, err := st.ListLatestCompletedRuns(ctx, "NSGO-DEV", 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, run := range runs {
		got = append(got, run.RunID)
	}
	if fmt.Sprint(got) != "[12 11 2]" {
		t.Errorf("runs = %v, want the org's two latest (12 11) and the quiet project's latest (2), with no other org's runs", got)
	}
}

func TestLatestCompletedRunsPerProjectSkipUndecidedRuns(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	busy := testProject(t, st, "nsgo-dev/busy")
	quiet := testProject(t, st, "nsgo-dev/quiet")
	for _, project := range []model.Project{busy, quiet} {
		_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)
	}
	now := time.Now().Truncate(time.Second)
	upsertTestRun(t, st, quiet.ID, completedRun(1, 42, "failure", now.Add(-72*time.Hour)))
	upsertTestRun(t, st, quiet.ID, completedRun(2, 42, "success", now.Add(-71*time.Hour)))
	// The quiet project's latest runs were cancelled by a concurrency group or skipped.
	upsertTestRun(t, st, quiet.ID, completedRun(3, 42, "cancelled", now.Add(-70*time.Hour)))
	upsertTestRun(t, st, quiet.ID, completedRun(4, 42, "skipped", now.Add(-69*time.Hour)))
	for i := int64(0); i < 3; i++ {
		upsertTestRun(t, st, busy.ID, completedRun(10+i, 42, "success", now.Add(-time.Duration(10-i)*time.Hour)))
	}

	runs, err := st.ListLatestCompletedRuns(ctx, "nsgo-dev", 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, run := range runs {
		got = append(got, run.RunID)
	}
	if fmt.Sprint(got) != "[12 11 2]" {
		t.Errorf("runs = %v, want the org's two latest (12 11) and the quiet project's latest passed or failed run (2)", got)
	}
}

func TestReRunFirstSeenAfterAnUnsyncedAttemptWantsThatAttempt(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	// A sync saw attempt 1 running; it failed and was re-run before the next sync, which sees attempt 2.
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	running := model.Metric{RunID: 900, WorkflowID: 42, Workflow: "CI", Event: "push", Branch: "main",
		Status: "in_progress", CreatedAt: created, StartedAt: &created, RunAttempt: 1}
	upsertTestRun(t, st, project.ID, running)
	if wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10); err != nil || len(wanted) != 0 {
		t.Fatalf("wanted = %+v, %v; want none for a first attempt", wanted, err)
	}
	rerun := running
	rerun.RunAttempt = 2
	upsertTestRun(t, st, project.ID, rerun)
	// A run first seen on a later attempt needs every attempt before it.
	fresh := completedRun(901, 42, "success", created.Add(time.Minute))
	fresh.RunAttempt = 3
	upsertTestRun(t, st, project.ID, fresh)

	wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10)
	if err != nil || fmt.Sprint(wanted) != "[{901 1} {901 2} {900 1}]" {
		t.Fatalf("wanted = %+v, %v; want attempts 1 and 2 of run 901 and attempt 1 of run 900, most recently wanted run first", wanted, err)
	}
	if err := st.SetPriorAttempt(ctx, project.ID, 901, 1, "", nil); err != nil {
		t.Fatal(err)
	}

	failedAt := created.Add(3 * time.Minute)
	if err := st.SetPriorAttempt(ctx, project.ID, 900, 1, "failure", &failedAt); err != nil {
		t.Fatal(err)
	}
	// A run whose earlier attempt cannot be read is no longer wanted and keeps no prior.
	if err := st.SetPriorAttempt(ctx, project.ID, 901, 2, "", nil); err != nil {
		t.Fatal(err)
	}
	// An answer for an attempt that is no longer the wanted one changes nothing.
	if err := st.SetPriorAttempt(ctx, project.ID, 900, 7, "success", &created); err != nil {
		t.Fatal(err)
	}
	if wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10); err != nil || len(wanted) != 0 {
		t.Errorf("wanted = %+v, %v; want none once answered", wanted, err)
	}
	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	for _, row := range rows {
		switch row.RunID {
		case 900:
			if row.PriorConclusion != "failure" || row.PriorCompletedAt == nil || !row.PriorCompletedAt.Equal(failedAt) {
				t.Errorf("run 900 prior = %q %v, want attempt 1's failure", row.PriorConclusion, row.PriorCompletedAt)
			}
		case 901:
			if row.PriorConclusion != "" || row.PriorCompletedAt != nil {
				t.Errorf("run 901 prior = %q %v, want none", row.PriorConclusion, row.PriorCompletedAt)
			}
		}
	}

	// Attempt 2 completes; the same attempt seen again wants nothing new.
	done := rerun
	end := created.Add(20 * time.Minute)
	done.Status, done.Conclusion, done.CompletedAt = "completed", "success", &end
	upsertTestRun(t, st, project.ID, done)
	if wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10); err != nil || len(wanted) != 0 {
		t.Errorf("wanted = %+v, %v; want none for the same attempt", wanted, err)
	}
}

func TestMigrationBackfillsRunAttempts(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if _, err := st.UpsertRun(ctx, project.ID, []byte(`{"id":1,"run_attempt":1}`), nil, completedRun(1, 42, "success", day)); err != nil {
		t.Fatalf("UpsertRun: %v", err)
	}
	upsertTestRun(t, st, project.ID, completedRun(2, 42, "success", day))
	if _, err := st.pool.Exec(ctx, `UPDATE ci_metrics SET run_attempt = 0`); err != nil {
		t.Fatalf("reset attempts: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `DROP INDEX ci_metrics_completed_idx; DROP INDEX ci_metrics_project_completed_idx;
		ALTER TABLE ci_metrics DROP COLUMN run_attempt, DROP COLUMN prior_conclusion, DROP COLUMN prior_completed_at;
		DELETE FROM schema_migrations WHERE version = '0008_run_attempts.sql'`); err != nil {
		t.Fatalf("forget migration: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	// The next listing of the same attempt is no re-run, with or without a stored attempt number.
	for _, id := range []int64{1, 2} {
		metric := completedRun(id, 42, "success", day)
		metric.RunAttempt = 1
		upsertTestRun(t, st, project.ID, metric)
	}
	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	for _, row := range rows {
		if row.PriorConclusion != "" || row.PriorCompletedAt != nil {
			t.Errorf("run %d prior = %q %v, want none", row.RunID, row.PriorConclusion, row.PriorCompletedAt)
		}
	}
	var attempt int
	_ = st.pool.QueryRow(ctx, `SELECT run_attempt FROM ci_metrics WHERE run_id = 1`).Scan(&attempt)
	if attempt != 1 {
		t.Errorf("run 1 attempt = %d, want 1 from its stored payload", attempt)
	}
}

// The game tells re-runs apart by their attempt, so the run listings carry it.
func TestRunListingsCarryTheAttempt(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	run := completedRun(1, 42, "failure", created)
	run.Event, run.Branch, run.RunAttempt = "push", "main", 1
	upsertTestRun(t, st, project.ID, run)
	start := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	run.Status, run.Conclusion, run.RunAttempt = "in_progress", "", 2
	run.StartedAt, run.CompletedAt, run.DurationSec = &start, nil, 0
	upsertTestRun(t, st, project.ID, run)
	active, err := st.ListActiveRuns(ctx, time.Now().Add(-2*time.Hour))
	if err != nil || len(active) != 1 || active[0].RunAttempt != 2 {
		t.Fatalf("active = %+v, %v; want attempt 2", active, err)
	}
	end := start.Add(time.Minute)
	run.Status, run.Conclusion, run.CompletedAt, run.DurationSec = "completed", "failure", &end, 60
	upsertTestRun(t, st, project.ID, run)
	for name, list := range map[string]func(context.Context, int) ([]model.RunRow, error){
		"recent": st.ListRecentRuns,
		"latest": func(ctx context.Context, limit int) ([]model.RunRow, error) {
			return st.ListLatestCompletedRuns(ctx, "nsgo-dev", limit, 0)
		},
	} {
		runs, err := list(ctx, 5)
		if err != nil || len(runs) != 1 || runs[0].RunAttempt != 2 {
			t.Errorf("%s = %+v, %v; want attempt 2", name, runs, err)
		}
	}
}

// S3-B02: each further re-run keeps the results of every attempt before it, not only the last one.
func TestReRunsKeepEveryEarlierAttempt(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	created := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	first := completedRun(1, 42, "failure", created)
	first.RunAttempt = 1
	upsertTestRun(t, st, project.ID, first)
	second := first
	secondEnd := created.Add(time.Hour)
	second.RunAttempt, second.Conclusion, second.CompletedAt = 2, "success", &secondEnd
	upsertTestRun(t, st, project.ID, second)
	third := second
	thirdEnd := created.Add(2 * time.Hour)
	third.RunAttempt, third.CompletedAt = 3, &thirdEnd
	upsertTestRun(t, st, project.ID, third)

	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	row := rows[0]
	if row.PriorConclusion != "success" || !row.PriorCompletedAt.Equal(secondEnd) {
		t.Errorf("prior = %q %v, want attempt 2's success", row.PriorConclusion, row.PriorCompletedAt)
	}
	if len(row.EarlierAttempts) != 1 || row.EarlierAttempts[0].Conclusion != "failure" ||
		row.EarlierAttempts[0].CompletedAt == nil || !row.EarlierAttempts[0].CompletedAt.Equal(*first.CompletedAt) {
		t.Errorf("earlier attempts = %+v, want attempt 1's failure", row.EarlierAttempts)
	}

	// Attempt 4 is seen running, then attempt 5 after attempt 4 finished unseen; the result read for attempt 4 pushes attempt 3 back too.
	fourth := third
	fourth.RunAttempt, fourth.Status, fourth.Conclusion, fourth.CompletedAt = 4, "in_progress", "", nil
	upsertTestRun(t, st, project.ID, fourth)
	fifth := fourth
	fifth.RunAttempt = 5
	upsertTestRun(t, st, project.ID, fifth)
	fourthEnd := created.Add(150 * time.Minute)
	if err := st.SetPriorAttempt(ctx, project.ID, 1, 4, "failure", &fourthEnd); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ListAllMetricRows(ctx)
	row = rows[0]
	if row.PriorConclusion != "failure" || !row.PriorCompletedAt.Equal(fourthEnd) {
		t.Errorf("prior = %q %v, want attempt 4's failure", row.PriorConclusion, row.PriorCompletedAt)
	}
	var got []string
	for _, attempt := range row.EarlierAttempts {
		got = append(got, fmt.Sprintf("%s@%s", attempt.Conclusion, attempt.CompletedAt.UTC().Format(time.RFC3339)))
	}
	want := []string{
		"failure@" + first.CompletedAt.UTC().Format(time.RFC3339),
		"success@" + secondEnd.UTC().Format(time.RFC3339),
		"success@" + thirdEnd.UTC().Format(time.RFC3339),
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("earlier attempts = %v, want %v", got, want)
	}
}

func TestPendingEarlierAttemptSurvivesAnotherReRun(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	// Attempt 1 is seen running, attempt 2 running (attempt 1 now wanted), attempt 2 completed and attempt 3 seen, with no read of attempt 1 in between.
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	run := model.Metric{RunID: 7, WorkflowID: 42, Workflow: "CI", Event: "push", Branch: "main",
		Status: "in_progress", CreatedAt: created, StartedAt: &created, RunAttempt: 1}
	upsertTestRun(t, st, project.ID, run)
	run.RunAttempt = 2
	upsertTestRun(t, st, project.ID, run)
	secondEnd := created.Add(30 * time.Minute)
	run.Status, run.Conclusion, run.CompletedAt = "completed", "success", &secondEnd
	upsertTestRun(t, st, project.ID, run)
	run.RunAttempt, run.Status, run.Conclusion, run.CompletedAt = 3, "in_progress", "", nil
	upsertTestRun(t, st, project.ID, run)

	wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10)
	if err != nil || fmt.Sprint(wanted) != "[{7 1}]" {
		t.Fatalf("wanted = %+v, %v; want attempt 1 still wanted", wanted, err)
	}
	firstEnd := created.Add(10 * time.Minute)
	if err := st.SetPriorAttempt(ctx, project.ID, 7, 1, "failure", &firstEnd); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListAllMetricRows(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	row := rows[0]
	if row.PriorConclusion != "success" || !row.PriorCompletedAt.Equal(secondEnd) {
		t.Errorf("prior = %q %v, want attempt 2's success", row.PriorConclusion, row.PriorCompletedAt)
	}
	if len(row.EarlierAttempts) != 1 || row.EarlierAttempts[0].Conclusion != "failure" || !row.EarlierAttempts[0].CompletedAt.Equal(firstEnd) {
		t.Errorf("earlier attempts = %+v, want attempt 1's failure", row.EarlierAttempts)
	}
}

func TestEveryAttemptSkippedByAJumpIsWanted(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	// Attempt 1 is seen running; it fails, attempt 2 is cancelled and attempt 3 passes before the next sync.
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	run := model.Metric{RunID: 8, WorkflowID: 42, Workflow: "CI", Event: "push", Branch: "main",
		Status: "in_progress", CreatedAt: created, StartedAt: &created, RunAttempt: 1}
	upsertTestRun(t, st, project.ID, run)
	end := created.Add(50 * time.Minute)
	run.RunAttempt, run.Status, run.Conclusion, run.CompletedAt = 3, "completed", "success", &end
	upsertTestRun(t, st, project.ID, run)

	wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10)
	if err != nil || fmt.Sprint(wanted) != "[{8 1} {8 2}]" {
		t.Fatalf("wanted = %+v, %v; want attempts 1 and 2", wanted, err)
	}
	firstEnd, secondEnd := created.Add(10*time.Minute), created.Add(20*time.Minute)
	// Answers arriving out of order still land in attempt order.
	if err := st.SetPriorAttempt(ctx, project.ID, 8, 2, "cancelled", &secondEnd); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPriorAttempt(ctx, project.ID, 8, 1, "failure", &firstEnd); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListAllMetricRows(ctx)
	row := rows[0]
	if row.PriorConclusion != "cancelled" || !row.PriorCompletedAt.Equal(secondEnd) {
		t.Errorf("prior = %q %v, want attempt 2's cancellation", row.PriorConclusion, row.PriorCompletedAt)
	}
	if len(row.EarlierAttempts) != 1 || row.EarlierAttempts[0].Conclusion != "failure" {
		t.Errorf("earlier attempts = %+v, want attempt 1's failure", row.EarlierAttempts)
	}
	if wanted, _ := st.PriorAttemptsWanted(ctx, project.ID, 10); len(wanted) != 0 {
		t.Errorf("wanted = %+v, want none once both are read", wanted)
	}
}

func TestWantedAttemptsFavourFreshReRunsAndRotateFailures(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	project := testProject(t, st, "nsgo-dev/nsgo")
	_ = st.UpsertWorkflow(ctx, project.ID, 42, "CI", "ci.yml", true)

	now := time.Now().Truncate(time.Second)
	// A re-run of a run older than the horizon, first seen by a catch-up, wants nothing.
	historic := completedRun(1, 42, "success", now.Add(-30*24*time.Hour))
	historic.RunAttempt = 2
	upsertTestRun(t, st, project.ID, historic)
	// A recent run first seen on attempt 2, then an older run re-run just now.
	recent := completedRun(2, 42, "success", now.Add(-2*time.Hour))
	recent.RunAttempt = 2
	upsertTestRun(t, st, project.ID, recent)
	oldCreated := now.Add(-20 * 24 * time.Hour)
	rerunStart := now.Add(-time.Minute)
	older := model.Metric{RunID: 3, WorkflowID: 42, Workflow: "CI", Event: "push", Branch: "main",
		Status: "completed", Conclusion: "failure", CreatedAt: oldCreated, StartedAt: &oldCreated, CompletedAt: &oldCreated, RunAttempt: 1}
	upsertTestRun(t, st, project.ID, older)
	older.Status, older.Conclusion, older.CompletedAt, older.StartedAt, older.RunAttempt = "in_progress", "", nil, &rerunStart, 3
	upsertTestRun(t, st, project.ID, older)

	wanted, err := st.PriorAttemptsWanted(ctx, project.ID, 10)
	if err != nil || fmt.Sprint(wanted) != "[{3 2} {2 1}]" {
		t.Fatalf("wanted = %+v, %v; want the fresh re-run's unseen attempt 2 first, then the recent run's attempt 1, and nothing for the old run", wanted, err)
	}
	if err := st.DeferPriorAttempts(ctx, project.ID, 3); err != nil {
		t.Fatal(err)
	}
	if wanted, _ := st.PriorAttemptsWanted(ctx, project.ID, 10); fmt.Sprint(wanted) != "[{2 1} {3 2}]" {
		t.Errorf("wanted = %+v, want the run whose read failed behind the other", wanted)
	}
}
