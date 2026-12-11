package api

import (
	"testing"
	"time"

	"github.com/yldm-tech/ci-status/internal/model"
)

// The web client needs to tell no decided runs from all failures, so the game carries how many runs its success rate rests on.
func TestGameCarriesTheDecidedCount(t *testing.T) {
	projects := gameRegressionProjects("app")
	cancelled := gameRow(1, 1, 10, "CI", "main", "cancelled", gameTestNow.Add(-time.Hour))
	game := buildGame(gameTestNow, 7, "o", projects, []model.MetricRow{cancelled}, nil, nil)
	if game.SuccessRate != 0 || game.Decided != 0 {
		t.Fatalf("only cancelled: rate %g decided %d, want 0 and 0", game.SuccessRate, game.Decided)
	}
	rows := []model.MetricRow{cancelled,
		gameRow(1, 2, 10, "CI", "main", "failure", gameTestNow.Add(-50*time.Minute)),
		gameRow(1, 3, 10, "CI", "main", "success", gameTestNow.Add(-40*time.Minute))}
	game = buildGame(gameTestNow, 7, "o", projects, rows, nil, nil)
	if game.SuccessRate != 0.5 || game.Decided != 2 {
		t.Fatalf("rate %g decided %d, want 0.5 and 2", game.SuccessRate, game.Decided)
	}
}

// Events and the boss name their repository by its full name and their workflow by ID, start events carry the expected run time from successful runs only, and completed events their attempt, so the web client can tell same-named repositories, workflows and re-runs apart.
func TestGameEventsIdentifyRepositoryWorkflowAndAttempt(t *testing.T) {
	projects := []model.Project{
		{ID: 1, OrgLogin: "o", FullName: "o/app", DefaultBranch: "main"},
		{ID: 2, OrgLogin: "p", FullName: "p/app", DefaultBranch: "main"},
	}
	slow := gameRow(1, 1, 10, "CI", "main", "success", gameTestNow.Add(-5*time.Hour))
	slow.DurationSec = 6000
	short := gameRow(1, 2, 10, "CI", "main", "cancelled", gameTestNow.Add(-2*time.Hour))
	short.DurationSec = 11
	failed := gameRow(1, 3, 20, "CI", "main", "failure", gameTestNow.Add(-90*time.Minute))
	rows := []model.MetricRow{slow, short, failed}

	start := gameActive(1, 4, 10, "o/app", "CI", "main", 7, gameTestNow.Add(-10*time.Minute))
	rerun := model.RunRow{RunID: 3, ProjectID: 1, WorkflowID: 20, Project: "o/app", Workflow: "CI", Branch: "main",
		Status: "completed", Conclusion: "failure", CreatedAt: gameTestNow.Add(-90 * time.Minute), DurationSec: 60, RunAttempt: 2}
	game := buildGame(gameTestNow, 7, "o", projects, rows, []model.RunRow{start}, []model.RunRow{rerun})

	var startEvent, doneEvent *gameEvent
	for i := range game.Events {
		switch game.Events[i].Kind {
		case "start":
			startEvent = &game.Events[i]
		case "failure":
			doneEvent = &game.Events[i]
		}
	}
	if startEvent == nil || doneEvent == nil {
		t.Fatalf("events = %+v", game.Events)
	}
	if startEvent.RepoID != "o/app" || startEvent.WorkflowID != 10 || startEvent.ExpectedSec != 6000 {
		t.Errorf("start event repo %q workflow %d expected %g, want o/app, 10 and 6000", startEvent.RepoID, startEvent.WorkflowID, startEvent.ExpectedSec)
	}
	if doneEvent.Attempt != 2 || doneEvent.WorkflowID != 20 {
		t.Errorf("re-run event attempt %d workflow %d, want 2 and 20", doneEvent.Attempt, doneEvent.WorkflowID)
	}
	if game.Boss == nil || game.Boss.RepoID != "o/app" || game.Boss.WorkflowID != 20 {
		t.Errorf("boss = %+v, want o/app workflow 20", game.Boss)
	}
	repo := findGameRepo(game, "app")
	if repo == nil {
		t.Fatal("repository app missing")
	}
	ids := map[int64]bool{}
	for _, flow := range repo.Workflows {
		ids[flow.ID] = true
	}
	if !ids[10] || !ids[20] {
		t.Errorf("workflows = %+v, want IDs 10 and 20", repo.Workflows)
	}
}
