package api

import (
	"fmt"
	"testing"
	"time"

	"github.com/yldm-tech/ci-status/internal/model"
)

var gameTestNow = time.Date(2026, 12, 8, 12, 0, 0, 0, gameJST)

func gameTestProjects() map[int64]model.Project {
	return map[int64]model.Project{1: {ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", DefaultBranch: "main"}}
}

func gameTestRun(run, workflow int64, name, branch, conclusion string, seconds int64, at time.Time) model.MetricRow {
	return model.MetricRow{RunID: run, ProjectID: 1, WorkflowID: workflow, Workflow: name, Branch: branch,
		Conclusion: conclusion, Status: "completed", DurationSec: seconds, CreatedAt: at}
}

func TestGameLevelFormulas(t *testing.T) {
	for ok, want := range map[int]int{0: 1, 11: 1, 12: 2, 60: 6, 120: 6} {
		if got := gameLevel(ok); got != want {
			t.Errorf("gameLevel(%d) = %d, want %d", ok, got, want)
		}
	}
	for xp, want := range map[int]int{0: 1, 2159: 6, 2160: 7, 2678: 7} {
		if got := orgLevel(xp); got != want {
			t.Errorf("orgLevel(%d) = %d, want %d", xp, got, want)
		}
	}
}

func TestGameXPStreakFixAndLevelUp(t *testing.T) {
	var rows []model.MetricRow
	for i := int64(1); i <= 12; i++ {
		rows = append(rows, gameTestRun(i, 10, "Test", "main", "success", 100, gameTestNow.Add(-time.Duration(21-i)*time.Hour)))
	}
	rows = append(rows, gameTestRun(100, 10, "Test", "feat", "failure", 100, gameTestNow.Add(-5*time.Hour)))
	rows = append(rows, gameTestRun(101, 10, "Test", "main", "success", 100, gameTestNow.Add(-4*time.Hour)))
	ledger := playGame(gameTestNow, gameTestProjects(), rows)

	if got := ledger.facts[gameRunKey{project: 1, run: 1}].xp; got != 13 {
		t.Errorf("first success xp = %d, want 13", got)
	}
	twelfth := ledger.facts[gameRunKey{project: 1, run: 12}]
	if twelfth.xp != 22 || twelfth.levelUp != 2 || twelfth.combo != 12 {
		t.Errorf("twelfth success = %+v", twelfth)
	}
	fix := ledger.facts[gameRunKey{project: 1, run: 101}]
	if !fix.fix || fix.xp != 12+1+40 {
		t.Errorf("fix success = %+v", fix)
	}
	if ledger.boss != nil {
		t.Errorf("failure on a branch other than main created a boss: %+v", ledger.boss)
	}
}

func TestGameBossLifecycle(t *testing.T) {
	rows := []model.MetricRow{
		gameTestRun(1, 10, "Test", "main", "failure", 600, gameTestNow.Add(-3*time.Hour)),
		gameTestRun(2, 11, "Check", "main", "success", 200, gameTestNow.Add(-2*time.Hour)),
		gameTestRun(3, 10, "Test", "main", "success", 500, gameTestNow.Add(-time.Hour)),
	}
	ledger := playGame(gameTestNow, gameTestProjects(), rows)

	if ledger.boss != nil {
		t.Errorf("boss still alive: %+v", ledger.boss)
	}
	if ledger.kills != 1 || ledger.lastKill.IsZero() {
		t.Errorf("kills = %d, lastKill = %v", ledger.kills, ledger.lastKill)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 3}]; !fact.bossKill || fact.xp != 14+40+60 {
		t.Errorf("boss kill fact = %+v", fact)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 2}]; fact.bossKill {
		t.Errorf("another workflow ended the boss: %+v", fact)
	}
}

func TestGameBossHPFollowsFix(t *testing.T) {
	rows := []model.MetricRow{gameTestRun(1, 10, "CI", "main", "failure", 600, gameTestNow.Add(-time.Hour))}
	ledger := playGame(gameTestNow, gameTestProjects(), rows)
	if boss := ledger.bossView(nil); boss == nil || boss.HP != 100 || boss.Name != "构建虫" || boss.FixRun != 0 {
		t.Errorf("idle boss = %+v", boss)
	}
	starts := map[gameFlowKey]gameEvent{{project: 1, workflow: 10}: {RunNumber: 9, Progress: 0.5}}
	if boss := ledger.bossView(starts); boss == nil || boss.HP != 53 || boss.FixRun != 9 {
		t.Errorf("boss under fix = %+v", boss)
	}
}

func TestGameComboAndCoins(t *testing.T) {
	var rows []model.MetricRow
	want := 0
	for i := int64(1); i <= 31; i++ {
		rows = append(rows, gameTestRun(i, 10, "Test", "main", "success", 100, gameTestNow.Add(-time.Duration(40-i)*time.Hour)))
		combo := int(i)
		if combo > 30 {
			combo = 30
		}
		want += 3 + combo/3
	}
	rows = append(rows, gameTestRun(40, 10, "Test", "main", "failure", 100, gameTestNow.Add(-time.Hour)))
	ledger := playGame(gameTestNow, gameTestProjects(), rows)

	if ledger.coins != want {
		t.Errorf("coins = %d, want %d", ledger.coins, want)
	}
	if ledger.bestCombo != 31 || ledger.combo != 0 {
		t.Errorf("combo = %d, best = %d", ledger.combo, ledger.bestCombo)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 40}]; fact.brokenCombo != 31 {
		t.Errorf("broken combo = %d", fact.brokenCombo)
	}
}

func TestGameRecordAfterFirstBuild(t *testing.T) {
	rows := []model.MetricRow{
		gameTestRun(1, 10, "CI", "main", "success", 300, gameTestNow.Add(-3*time.Hour)),
		gameTestRun(2, 10, "CI", "main", "success", 250, gameTestNow.Add(-2*time.Hour)),
		gameTestRun(3, 10, "CI", "main", "success", 260, gameTestNow.Add(-time.Hour)),
	}
	ledger := playGame(gameTestNow, gameTestProjects(), rows)
	if ledger.facts[gameRunKey{project: 1, run: 1}].record {
		t.Error("first build counted as a record")
	}
	if !ledger.facts[gameRunKey{project: 1, run: 2}].record {
		t.Error("faster build did not count as a record")
	}
	if ledger.facts[gameRunKey{project: 1, run: 3}].record {
		t.Error("slower build counted as a record")
	}
	if ledger.bestCI != 250 {
		t.Errorf("best CI = %d", ledger.bestCI)
	}
}

func TestGameProgressUsesWorkflowAverage(t *testing.T) {
	rows := []model.MetricRow{gameTestRun(1, 10, "Test", "main", "success", 400, gameTestNow.Add(-time.Hour))}
	ledger := playGame(gameTestNow, gameTestProjects(), rows)
	key := gameFlowKey{project: 1, workflow: 10}
	if got := ledger.progressOf(key, gameTestNow.Add(-100*time.Second)); got != 0.25 {
		t.Errorf("progress = %v, want 0.25", got)
	}
	if got := ledger.progressOf(gameFlowKey{project: 1, workflow: 99}, gameTestNow); got != -1 {
		t.Errorf("unknown workflow progress = %v, want -1", got)
	}
}

func TestBugNamesFollowTheDesign(t *testing.T) {
	cases := map[string]string{
		"Admin browser smoke": "超时虫",
		"Chrome":              "扩展虫",
		"Agent Eval":          "幻觉虫",
		"Test":                "Flaky 虫",
		"CI":                  "构建虫",
		"docs":                "Bug 虫",
	}
	for workflow, want := range cases {
		if got := bugName(workflow); got != want {
			t.Errorf("bugName(%q) = %q, want %q", workflow, got, want)
		}
	}
}

func TestHeatBucketsUseJapanTime(t *testing.T) {
	rows := []model.MetricRow{
		{ProjectID: 1, RunID: 1, CreatedAt: time.Date(2026, 12, 2, 0, 10, 0, 0, gameJST)},
		{ProjectID: 1, RunID: 2, CreatedAt: time.Date(2026, 12, 8, 0, 30, 0, 0, gameJST)},
		{ProjectID: 1, RunID: 3, CreatedAt: time.Date(2026, 12, 1, 23, 30, 0, 0, gameJST)},
	}
	heat := buildHeat(gameTestNow, rows)
	if heat[0][0] != 1 || heat[6][0] != 1 {
		t.Errorf("heat = %v", heat)
	}
	total := 0
	for _, day := range heat {
		for _, count := range day {
			total += count
		}
	}
	if total != 2 {
		t.Errorf("total = %d, want 2 (the run before the window is excluded)", total)
	}
}

func TestGameCapsReposAtEightAndKeepsBoss(t *testing.T) {
	projects := make([]model.Project, 0, 10)
	rows := make([]model.MetricRow, 0, 11)
	for i := 1; i <= 10; i++ {
		id := int64(i)
		projects = append(projects, model.Project{ID: id, OrgLogin: "org", FullName: fmt.Sprintf("org/repo%d", i), DefaultBranch: "main"})
		rows = append(rows, model.MetricRow{RunID: id, ProjectID: id, WorkflowID: 1, Workflow: "CI",
			Branch: "main", Conclusion: "success", Status: "completed", DurationSec: 60,
			CreatedAt: gameTestNow.Add(-time.Duration(i) * time.Hour)})
	}
	// The oldest repository keeps an unresolved main failure, so it is a boss
	// outside the eight most recently active repositories.
	rows = append(rows, model.MetricRow{RunID: 100, ProjectID: 10, WorkflowID: 2, Workflow: "Test",
		Branch: "main", Conclusion: "failure", Status: "completed", DurationSec: 60,
		CreatedAt: gameTestNow.Add(-9*time.Hour - 30*time.Minute)})

	game := buildGame(gameTestNow, 7, "org", projects, rows, nil, nil)
	if len(game.Repos) != gameRepoLimit {
		t.Fatalf("repos = %d, want %d", len(game.Repos), gameRepoLimit)
	}
	foundBoss := false
	for _, repo := range game.Repos {
		if repo.Name == "repo10" {
			foundBoss = true
		}
	}
	if !foundBoss {
		t.Fatalf("boss repository missing: %+v", game.Repos)
	}
	if game.Repos[0].Name != "repo1" {
		t.Fatalf("most recent repository = %q, want repo1", game.Repos[0].Name)
	}
}

func TestGameRateCountsOnlyDecidedRuns(t *testing.T) {
	cases := []struct {
		name    string
		history []string
		rate    float64
		decided int
	}{
		{"empty", nil, 0, 0},
		{"only other", []string{"other", "other"}, 0, 0},
		{"mixed", []string{"success", "other", "failure", "other"}, 0.5, 2},
		{"successes", []string{"success", "other", "success"}, 1, 2},
	}
	for _, test := range cases {
		if got := gameRate(test.history); got != test.rate {
			t.Errorf("%s: rate = %g, want %g", test.name, got, test.rate)
		}
		if got := gameDecided(test.history); got != test.decided {
			t.Errorf("%s: decided = %d, want %d", test.name, got, test.decided)
		}
	}
}

func TestGameRepoRateIgnoresOtherRuns(t *testing.T) {
	project := gameTestProjects()[1]
	rows := []model.MetricRow{
		gameTestRun(1, 10, "Test", "main", "success", 100, gameTestNow.Add(-3*time.Hour)),
		gameTestRun(2, 10, "Test", "main", "cancelled", 100, gameTestNow.Add(-2*time.Hour)),
		gameTestRun(3, 10, "Test", "main", "failure", 100, gameTestNow.Add(-time.Hour)),
	}
	game := buildGame(gameTestNow, 7, "org", []model.Project{project}, rows, nil, nil)
	if len(game.Repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(game.Repos))
	}
	repo := game.Repos[0]
	if repo.Decided != 2 || repo.Rate != 0.5 {
		t.Fatalf("rate = %g with %d decided, want 0.5 with 2", repo.Rate, repo.Decided)
	}
}

func gameTestDone(row model.MetricRow, completed time.Time) model.MetricRow {
	row.CompletedAt = &completed
	row.DurationSec = int64(completed.Sub(row.CreatedAt).Seconds())
	return row
}

func TestGamePeaceStartsWhenTheLastBossExpired(t *testing.T) {
	day := 24 * time.Hour
	rows := []model.MetricRow{
		gameTestRun(1, 10, "Test", "main", "failure", 60, gameTestNow.Add(-21*day)),
		gameTestRun(2, 10, "Test", "main", "success", 60, gameTestNow.Add(-20*day)),
		// Workflow 11 breaks main and never runs again, so its boss expires seven days after the failure.
		gameTestRun(3, 11, "Check", "main", "failure", 60, gameTestNow.Add(-10*day)),
	}
	project := gameTestProjects()[1]
	for _, days := range []int{7, 30} {
		game := buildGame(gameTestNow, days, "org", []model.Project{project}, rows, nil, nil)
		if game.Boss != nil {
			t.Fatalf("days=%d: boss = %+v, want it expired", days, game.Boss)
		}
		want := gameTestNow.Add(-10*day + time.Minute + gameBossTTL)
		if game.PeaceSince == nil || !game.PeaceSince.Equal(want) {
			t.Errorf("days=%d: peace since = %v, want %v when the last boss expired", days, game.PeaceSince, want)
		}
	}
}

func TestGamePeaceWithoutBossesDoesNotFollowTheWindow(t *testing.T) {
	project := gameTestProjects()[1]
	rows := []model.MetricRow{gameTestRun(1, 10, "Test", "main", "success", 60, gameTestNow.Add(-40*24*time.Hour))}
	short := buildGame(gameTestNow, 7, "org", []model.Project{project}, rows, nil, nil)
	long := buildGame(gameTestNow, 30, "org", []model.Project{project}, rows, nil, nil)
	if short.PeaceSince == nil || long.PeaceSince == nil || !short.PeaceSince.Equal(*long.PeaceSince) {
		t.Errorf("peace since = %v with days=7 and %v with days=30, want the same start", short.PeaceSince, long.PeaceSince)
	}
}

func TestGameReRunOfTheBossKeepsItAndKillsIt(t *testing.T) {
	created := gameTestNow.Add(-3 * time.Hour)
	failedAt := created.Add(10 * time.Minute)
	running := model.MetricRow{RunID: 50, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main",
		Status: "in_progress", CreatedAt: created, PriorConclusion: "failure", PriorCompletedAt: &failedAt}
	ledger := playGame(gameTestNow, gameTestProjects(), []model.MetricRow{running})
	if ledger.boss == nil {
		t.Fatal("re-running the failed run removed the boss while the re-run is running")
	}
	project := gameTestProjects()[1]
	started := gameTestNow.Add(-5 * time.Minute)
	active := []model.RunRow{{RunID: 50, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main", Status: "in_progress",
		CreatedAt: created, StartedAt: &started, RunNumber: 50}}
	game := buildGame(gameTestNow, 7, "org", []model.Project{project}, []model.MetricRow{running}, active, nil)
	if game.Boss == nil || game.Boss.FixRun != 50 {
		t.Errorf("boss = %+v, want the re-run attacking it", game.Boss)
	}

	passed := running
	passed.Status = "completed"
	passed.Conclusion = "success"
	passed = gameTestDone(passed, gameTestNow.Add(-time.Minute))
	ledger = playGame(gameTestNow, gameTestProjects(), []model.MetricRow{passed})
	if ledger.boss != nil || ledger.kills != 1 || ledger.lastKill.IsZero() {
		t.Errorf("boss = %+v, kills = %d, last kill = %v; want the passing re-run to kill the boss", ledger.boss, ledger.kills, ledger.lastKill)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 50}]; !fact.fix || !fact.bossKill {
		t.Errorf("re-run fact = %+v, want a fix and a kill", fact)
	}
	if got := ledger.today().kill; got != 1 {
		t.Errorf("kill quest = %d, want 1", got)
	}
}

func TestGameUsesTheCurrentWorkflowName(t *testing.T) {
	rows := []model.MetricRow{
		gameTestRun(1, 10, "Build", "main", "success", 100, gameTestNow.Add(-3*time.Hour)),
		gameTestRun(2, 10, "CI", "main", "success", 200, gameTestNow.Add(-time.Hour)),
	}
	ledger := playGame(gameTestNow, gameTestProjects(), rows)
	flows := ledger.workflowsOf(1, nil)
	if len(flows) != 1 || flows[0].Name != "CI" {
		t.Errorf("workflows = %+v, want the renamed workflow as CI", flows)
	}
	if ledger.bestCI != 100 {
		t.Errorf("best CI = %d, want 100 from the workflow's runs before and after the rename", ledger.bestCI)
	}
}

func TestGamePullRequestsFromMainDoNotTouchTheBoss(t *testing.T) {
	fork := gameTestRun(1, 10, "Test", "main", "failure", 60, gameTestNow.Add(-3*time.Hour))
	fork.Event = "pull_request"
	if ledger := playGame(gameTestNow, gameTestProjects(), []model.MetricRow{fork}); ledger.boss != nil {
		t.Errorf("a failing pull request from a fork's main created a boss: %+v", ledger.boss)
	}

	green := gameTestRun(3, 10, "Test", "main", "success", 60, gameTestNow.Add(-time.Hour))
	green.Event = "pull_request"
	rows := []model.MetricRow{gameTestRun(2, 10, "Test", "main", "failure", 60, gameTestNow.Add(-2*time.Hour)), green}
	ledger := playGame(gameTestNow, gameTestProjects(), rows)
	if ledger.boss == nil || ledger.kills != 0 {
		t.Errorf("boss = %+v, kills = %d; a green pull request from main ended the boss", ledger.boss, ledger.kills)
	}

	project := gameTestProjects()[1]
	started := gameTestNow.Add(-5 * time.Minute)
	active := []model.RunRow{{RunID: 4, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main", Event: "pull_request",
		Status: "in_progress", CreatedAt: started, StartedAt: &started, RunNumber: 4}}
	game := buildGame(gameTestNow, 7, "org", []model.Project{project}, rows[:1], active, nil)
	if game.Boss == nil || game.Boss.FixRun != 0 || game.Boss.HP != 100 {
		t.Errorf("boss = %+v, want a pull request run not to attack it", game.Boss)
	}
}

func TestGameLateFailureOfAnOlderCommitRaisesNoBoss(t *testing.T) {
	at := func(hour, minute int) time.Time { return time.Date(2026, 12, 8, hour, minute, 0, 0, gameJST) }
	olderFail := gameTestDone(gameTestRun(1, 10, "Test", "main", "failure", 0, at(11, 0)), at(11, 30))
	newerPass := gameTestDone(gameTestRun(2, 10, "Test", "main", "success", 0, at(11, 5)), at(11, 7))
	next := gameTestDone(gameTestRun(3, 10, "Test", "main", "success", 0, at(11, 40)), at(11, 45))

	ledger := playGame(gameTestNow, gameTestProjects(), []model.MetricRow{olderFail, newerPass, next})
	if ledger.boss != nil || ledger.kills != 0 {
		t.Errorf("boss = %+v, kills = %d; an older commit's late failure raised a boss over a newer green run", ledger.boss, ledger.kills)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 3}]; fact.fix || fact.bossKill {
		t.Errorf("next success fact = %+v, want no fix and no kill for an already fixed failure", fact)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 1}]; fact.brokenCombo != 1 {
		t.Errorf("late failure fact = %+v, want it still to break the combo", fact)
	}

	// Re-running the old commit's failed run after a newer run went green, and failing again, raises no boss either.
	firstFail := at(11, 2)
	rerun := olderFail
	rerun.PriorConclusion, rerun.PriorCompletedAt = "failure", &firstFail
	ledger = playGame(gameTestNow, gameTestProjects(), []model.MetricRow{rerun, newerPass})
	if ledger.boss != nil {
		t.Errorf("boss = %+v; a failed re-run of an older commit raised a boss over a newer green run", ledger.boss)
	}

	// A failure of the newer commit itself is still a boss.
	newerFail := gameTestDone(gameTestRun(4, 10, "Test", "main", "failure", 0, at(11, 50)), at(11, 55))
	if ledger := playGame(gameTestNow, gameTestProjects(), []model.MetricRow{olderFail, newerPass, newerFail}); ledger.boss == nil {
		t.Error("boss = nil, want a newer commit's failure to raise one")
	}
}

func TestGameOlderCommitCannotEndANewerBoss(t *testing.T) {
	at := func(hour, minute int) time.Time { return time.Date(2026, 12, 8, hour, minute, 0, 0, gameJST) }
	older := gameTestDone(gameTestRun(1, 10, "Test", "main", "success", 0, at(11, 0)), at(11, 30))
	newer := gameTestDone(gameTestRun(2, 10, "Test", "main", "failure", 0, at(11, 5)), at(11, 7))
	ledger := playGame(gameTestNow, gameTestProjects(), []model.MetricRow{older, newer})
	if ledger.boss == nil || ledger.kills != 0 {
		t.Errorf("boss = %+v, kills = %d; an older commit's success ended the newer commit's boss", ledger.boss, ledger.kills)
	}
	if fact := ledger.facts[gameRunKey{project: 1, run: 1}]; fact.fix || fact.bossKill {
		t.Errorf("older success fact = %+v, want no fix and no kill", fact)
	}

	// A success of the newer commit still kills it.
	fix := gameTestDone(gameTestRun(3, 10, "Test", "main", "success", 0, at(11, 10)), at(11, 40))
	if ledger := playGame(gameTestNow, gameTestProjects(), []model.MetricRow{older, newer, fix}); ledger.boss != nil || ledger.kills != 1 {
		t.Errorf("boss = %+v, kills = %d; want the newer commit's success to kill it", ledger.boss, ledger.kills)
	}

	// A run of the older commit still in progress is not a fix attacking the newer boss.
	project := gameTestProjects()[1]
	started := at(11, 1)
	active := []model.RunRow{{RunID: 1, ProjectID: 1, WorkflowID: 10, Workflow: "Test", Branch: "main",
		Status: "in_progress", CreatedAt: at(11, 0), StartedAt: &started, RunNumber: 1}}
	now := at(11, 20)
	game := buildGame(now, 7, "org", []model.Project{project}, []model.MetricRow{newer}, active, nil)
	if game.Boss == nil || game.Boss.FixRun != 0 {
		t.Errorf("boss = %+v, want no fix run from a commit older than the failure", game.Boss)
	}
}
