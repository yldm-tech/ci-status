package api

import (
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/yldm-tech/ci-status/internal/metrics"
	"github.com/yldm-tech/ci-status/internal/model"
)

const (
	gameHeatDays      = 7
	gameHeatHours     = 24
	gameHistory       = 14
	gameRateWindow    = 40
	gameMedianWindow  = 80
	gameAverageWindow = 12
	gameEventLimit    = 24
	gameRepoEvents    = 4
	gameRepoFlows     = 6
	gameRepoLimit     = 8
	gameLevelStep     = 12
	gameMaxLevel      = 6
	gameStreakCap     = 10
	gameComboCap      = 30
	gameBrokenCombo   = 8
	gameFixXP         = 40
	gameBossXP        = 60
	gameActiveWindow  = 2 * time.Hour
	// A default-branch failure stops being a boss candidate once its workflow has not failed again for this long, so a deleted, renamed or abandoned workflow cannot hold the boss forever.
	gameBossTTL = 7 * 24 * time.Hour
)

var (
	gameJST     = time.FixedZone("JST", 9*60*60)
	gameAccents = []string{
		"#4493F8", "#AB7DF8", "#F778BA", "#E3B341",
		"#3FB950", "#DB6D28", "#56D4DD", "#8B949E",
	}
	gameBugNames = map[string]string{
		"ci":                  "构建虫",
		"check":               "检查虫",
		"test":                "Flaky 虫",
		"codeql":              "漏洞虫",
		"release":             "发版虫",
		"package":             "打包虫",
		"site":                "404 虫",
		"website":             "404 虫",
		"pages":               "404 虫",
		"chrome":              "扩展虫",
		"admin browser smoke": "超时虫",
		"agent eval":          "幻觉虫",
	}
)

type observatoryGame struct {
	Org         string      `json:"org"`
	Initials    string      `json:"initials"`
	Level       int         `json:"level"`
	XP          int         `json:"xp"`
	Coins       int         `json:"coins"`
	Combo       int         `json:"combo"`
	BestCombo   int         `json:"best_combo"`
	Repos       []gameRepo  `json:"repos"`
	Events      []gameEvent `json:"events"`
	Boss        *gameBoss   `json:"boss,omitempty"`
	Quests      []gameQuest `json:"quests"`
	RunsToday   int         `json:"runs_today"`
	SuccessRate float64     `json:"success_rate"`
	// Decided is how many success and failure runs SuccessRate rests on, so a client tells no decided run from all failures.
	Decided       int        `json:"decided"`
	MedianSeconds int64      `json:"median_seconds"`
	Running       int        `json:"running"`
	Queued        int        `json:"queued"`
	BestBuild     int64      `json:"best_build"`
	Kills         int        `json:"kills"`
	Heat          [][]int    `json:"heat"`
	PeaceSince    *time.Time `json:"peace_since,omitempty"`
}

type gameRepo struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	FullName       string         `json:"full_name"`
	Level          int            `json:"level"`
	XP             int            `json:"xp"`
	Streak         int            `json:"streak"`
	OKTotal        int            `json:"ok_total"`
	Rate           float64        `json:"rate"`
	Decided        int            `json:"decided"`
	AverageSeconds float64        `json:"average_seconds"`
	Running        int            `json:"running"`
	Status         string         `json:"status"`
	Boss           bool           `json:"boss"`
	Accent         string         `json:"accent"`
	History        []string       `json:"history"`
	Workflows      []gameWorkflow `json:"workflows"`
	Recent         []gameEvent    `json:"recent"`
}

type gameWorkflow struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	State       string  `json:"state"`
	DurationSec int64   `json:"duration_sec"`
	Progress    float64 `json:"progress"`
}

type gameEvent struct {
	ID string `json:"id"`
	// Attempt is the run's attempt, so a re-run is a new event; 0 when unknown.
	Attempt int    `json:"attempt,omitempty"`
	Repo    string `json:"repo"`
	// RepoID is the repository's full name, the ID of its game repository, since short names repeat across organizations.
	RepoID     string `json:"repo_id"`
	Workflow   string `json:"workflow"`
	WorkflowID int64  `json:"workflow_id"`
	// ExpectedSec is the average duration of the workflow's recent successful runs, which a start event's progress counts against; 0 when unknown.
	ExpectedSec float64   `json:"expected_sec,omitempty"`
	Branch      string    `json:"branch"`
	Title       string    `json:"title"`
	RunNumber   int64     `json:"run_number"`
	Actor       string    `json:"actor"`
	Kind        string    `json:"kind"`
	At          time.Time `json:"at"`
	DurationSec int64     `json:"duration_sec"`
	Progress    float64   `json:"progress"`
	XP          int       `json:"xp"`
	URL         string    `json:"url"`
	Fix         bool      `json:"fix,omitempty"`
	Record      bool      `json:"record,omitempty"`
	BossKill    bool      `json:"boss_kill,omitempty"`
	BossName    string    `json:"boss_name,omitempty"`
	LevelUp     int       `json:"level_up,omitempty"`
	Combo       int       `json:"combo,omitempty"`
	BrokenCombo int       `json:"broken_combo,omitempty"`
}

type gameBoss struct {
	Repo       string    `json:"repo"`
	RepoID     string    `json:"repo_id"`
	Workflow   string    `json:"workflow"`
	WorkflowID int64     `json:"workflow_id"`
	Branch     string    `json:"branch"`
	Name       string    `json:"name"`
	Since      time.Time `json:"since"`
	HP         int       `json:"hp"`
	FixRun     int64     `json:"fix_run,omitempty"`
}

type gameQuest struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	Current int    `json:"current"`
	Goal    int    `json:"goal"`
	Reward  int    `json:"reward"`
	Done    bool   `json:"done"`
}

type gameFlowKey struct {
	project  int64
	workflow int64
}

type gameRunKey struct {
	project int64
	run     int64
}

// gameOrder places a run by creation time, then run id: the order of the commits runs were started for, whatever order they finish in.
type gameOrder struct {
	created time.Time
	run     int64
}

func orderOf(created time.Time, run int64) gameOrder {
	return gameOrder{created: created, run: run}
}

func (o gameOrder) before(other gameOrder) bool {
	if !o.created.Equal(other.created) {
		return o.created.Before(other.created)
	}
	return o.run < other.run
}

type gameFlow struct {
	// name is the workflow's current name, taken from its newest run, so a renamed workflow is shown and scored under its new name.
	name      string
	last      string
	lastDur   int64
	lastAt    time.Time
	durations []int64
	// result is the latest success or failure, and resultOrder the place of the run that set it; cancelled and skipped runs leave it unchanged, and so does a success or failure of an older run than the one that set it.
	result      string
	resultOrder gameOrder
	// boss is the outstanding default-branch failure of this workflow, cleared by a default-branch success of the same or a newer run; bossLast is its latest failure and bossOrder the newest failing run.
	boss      *gameBoss
	bossLast  time.Time
	bossOrder gameOrder
	// cleanOrder is the place of the newest default-branch success; a default-branch failure of an older run finishing after it is already fixed and raises no boss.
	cleanOrder gameOrder
}

type gameDay struct {
	ok   int
	fail int
	fix  int
	ship int
	kill int
}

type gameRepoTally struct {
	id        int64
	project   model.Project
	okTotal   int
	streak    int
	xp        int
	history   []string
	durations []int64
	lastAt    time.Time
}

type gameRunFact struct {
	xp          int
	combo       int
	brokenCombo int
	levelUp     int
	fix         bool
	record      bool
	bossKill    bool
	bossName    string
}

type gameLedger struct {
	now       time.Time
	todayAt   time.Time
	repos     map[int64]*gameRepoTally
	flows     map[gameFlowKey]*gameFlow
	facts     map[gameRunKey]gameRunFact
	best      map[string]int64
	orgDurs   []int64
	orgRecent []string
	bestCI    int64
	xp        int
	coins     int
	combo     int
	bestCombo int
	kills     int
	lastKill  time.Time
	// bossEnd is the latest time a boss candidate ended: killed, cleared or expired; firstAt is the earliest completion replayed.
	bossEnd  time.Time
	firstAt  time.Time
	names    map[gameFlowKey]string
	days     map[time.Time]*gameDay
	boss     *gameBoss
	bossRepo int64
	bossFlow gameFlowKey
}

type gameCandidate struct {
	project int64
	event   gameEvent
}

// buildGame derives the single-screen game view from completed runs in order,
// the runs in progress and the most recent completed runs.
func buildGame(now time.Time, days int, org string, projects []model.Project, all []model.MetricRow,
	active []model.RunRow, recent []model.RunRow) observatoryGame {
	projectByID := map[int64]model.Project{}
	for _, project := range projects {
		projectByID[project.ID] = project
	}
	ledger := playGame(now, projectByID, all)

	running := map[int64]int{}
	queued := 0
	starts := map[gameFlowKey]gameEvent{}
	// mainStarts holds the default-branch runs in progress; only those can fix the boss.
	mainStarts := map[gameFlowKey]gameEvent{}
	candidates := make([]gameCandidate, 0, len(active)+len(recent))
	for _, run := range active {
		if queuedStatus(run.Status) {
			queued++
			continue
		}
		running[run.ProjectID]++
		at := run.CreatedAt
		if run.StartedAt != nil {
			at = *run.StartedAt
		}
		event := ledger.event(run, "start", at)
		key := gameFlowKey{project: run.ProjectID, workflow: run.WorkflowID}
		if _, seen := starts[key]; !seen {
			starts[key] = event
		}
		if _, seen := mainStarts[key]; !seen && defaultBranchRun(run.Branch, run.Event, projectByID[run.ProjectID]) &&
			ledger.canFix(key, orderOf(run.CreatedAt, run.RunID)) {
			mainStarts[key] = event
		}
		candidates = append(candidates, gameCandidate{project: run.ProjectID, event: event})
	}
	for _, run := range recent {
		if run.Status != "completed" {
			continue
		}
		var kind string
		switch {
		case metrics.IsSuccess(run.Conclusion):
			kind = "success"
		case metrics.IsFailure(run.Conclusion):
			kind = "failure"
		default:
			continue
		}
		at := run.CreatedAt.Add(time.Duration(run.DurationSec) * time.Second)
		if run.CompletedAt != nil {
			at = *run.CompletedAt
		}
		candidates = append(candidates, gameCandidate{project: run.ProjectID, event: ledger.event(run, kind, at)})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].event.At.After(candidates[j].event.At)
	})
	events := make([]gameEvent, 0, gameEventLimit)
	for _, candidate := range candidates {
		if len(events) >= gameEventLimit {
			break
		}
		events = append(events, candidate.event)
	}

	for project := range running {
		if _, ok := ledger.repos[project]; !ok {
			ledger.repo(project, projectByID[project])
		}
	}
	windowStart := now.Add(-time.Duration(days) * 24 * time.Hour)
	type repoEntry struct {
		repo   gameRepo
		boss   bool
		lastAt time.Time
	}
	entries := make([]repoEntry, 0, len(ledger.repos))
	for id, tally := range ledger.repos {
		boss := ledger.boss != nil && ledger.bossRepo == id
		if running[id] == 0 && !boss && !tally.lastAt.After(windowStart) {
			continue
		}
		// A repository building right now counts as active now, so the cap keeps it.
		lastAt := tally.lastAt
		if running[id] > 0 {
			lastAt = now
		}
		entries = append(entries, repoEntry{boss: boss, lastAt: lastAt, repo: gameRepo{
			ID:             tally.project.FullName,
			Name:           shortRepo(tally.project.FullName),
			FullName:       tally.project.FullName,
			Level:          gameLevel(tally.okTotal),
			XP:             tally.xp,
			Streak:         tally.streak,
			OKTotal:        tally.okTotal,
			Rate:           gameRate(tally.history),
			Decided:        gameDecided(tally.history),
			AverageSeconds: meanSeconds(tally.durations),
			Running:        running[id],
			Status:         ledger.repoStatus(id, running[id]),
			Boss:           boss,
			Accent:         gameAccent(tally.project.FullName),
			History:        append([]string{}, tally.history...),
			Workflows:      ledger.workflowsOf(id, starts),
			Recent:         repoRecent(candidates, id, gameRepoEvents),
		}})
	}
	// The boss repository ranks first so the cap never hides it, then the most recently active ones.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].boss != entries[j].boss {
			return entries[i].boss
		}
		if !entries[i].lastAt.Equal(entries[j].lastAt) {
			return entries[i].lastAt.After(entries[j].lastAt)
		}
		return entries[i].repo.Name < entries[j].repo.Name
	})
	repos := make([]gameRepo, 0, len(entries))
	for _, entry := range entries {
		repos = append(repos, entry.repo)
	}
	if len(repos) > gameRepoLimit {
		repos = repos[:gameRepoLimit]
	}
	// Keep the eight sites in a stable order so the city does not reshuffle
	// whenever another run finishes.
	sort.Slice(repos, func(i, j int) bool {
		if repos[i].Name != repos[j].Name {
			return repos[i].Name < repos[j].Name
		}
		return repos[i].ID < repos[j].ID
	})

	quests := ledger.quests()
	coins := ledger.coins + ledger.questRewards()

	game := observatoryGame{
		Level:         orgLevel(ledger.xp),
		XP:            ledger.xp,
		Coins:         coins,
		Combo:         ledger.combo,
		BestCombo:     ledger.bestCombo,
		Repos:         repos,
		Events:        events,
		Boss:          ledger.bossView(mainStarts),
		Quests:        quests,
		RunsToday:     ledger.today().ok + ledger.today().fail,
		SuccessRate:   gameRate(ledger.orgRecent),
		Decided:       gameDecided(ledger.orgRecent),
		MedianSeconds: median(ledger.orgDurs),
		Running:       sumRunning(running),
		Queued:        queued,
		BestBuild:     ledger.bestCI,
		Kills:         ledger.kills,
		Heat:          buildHeat(now, all),
	}
	game.Org = org
	game.Initials = initials(game.Org)
	if ledger.boss == nil {
		// Peace runs from when the last boss was killed, cleared or expired, or else from the first run on record; it does not depend on the window.
		since := ledger.bossEnd
		if since.IsZero() {
			since = ledger.firstAt
		}
		if since.IsZero() {
			since = windowStart
		}
		game.PeaceSince = &since
	}
	return game
}

func playGame(now time.Time, projects map[int64]model.Project, rows []model.MetricRow) *gameLedger {
	ledger := &gameLedger{
		now:     now,
		todayAt: jstDayStart(now),
		repos:   map[int64]*gameRepoTally{},
		flows:   map[gameFlowKey]*gameFlow{},
		facts:   map[gameRunKey]gameRunFact{},
		best:    map[string]int64{},
		days:    map[time.Time]*gameDay{},
		names:   map[gameFlowKey]string{},
	}
	// Streaks, fixes and bosses follow the order runs finished in, while rows arrive in creation order; sort a copy so the caller's slice keeps its order.
	completed := make([]model.MetricRow, 0, len(rows))
	nameOrders := map[gameFlowKey]gameOrder{}
	for _, row := range rows {
		key := gameFlowKey{project: row.ProjectID, workflow: row.WorkflowID}
		if order := orderOf(row.CreatedAt, row.RunID); ledger.names[key] == "" || !order.before(nameOrders[key]) {
			ledger.names[key] = row.Workflow
			nameOrders[key] = order
		}
		// A re-run replaced the stored result; the attempts before it are replayed first, so the failure a re-run is fixing stays a boss while it runs and its success is a fix, and a further re-run does not erase what the earlier attempts did.
		attempts := append(append([]model.AttemptResult{}, row.EarlierAttempts...),
			model.AttemptResult{Conclusion: row.PriorConclusion, CompletedAt: row.PriorCompletedAt})
		for _, attempt := range attempts {
			if attempt.Conclusion == "" || attempt.CompletedAt == nil {
				continue
			}
			prior := row
			prior.Status = "completed"
			prior.Conclusion = attempt.Conclusion
			prior.CompletedAt = attempt.CompletedAt
			prior.DurationSec = 0
			prior.EarlierAttempts = nil
			completed = append(completed, prior)
		}
		if row.Status == "completed" {
			completed = append(completed, row)
		}
	}
	sort.SliceStable(completed, func(i, j int) bool {
		return completedAt(completed[i]).Before(completedAt(completed[j]))
	})
	for _, row := range completed {
		ledger.record(row, projects[row.ProjectID])
	}
	ledger.boss, ledger.bossFlow = ledger.currentBoss(now)
	ledger.bossRepo = ledger.bossFlow.project
	for _, flow := range ledger.flows {
		if flow.boss != nil && flow.bossLast.Before(now.Add(-gameBossTTL)) {
			ledger.endBoss(flow.bossLast.Add(gameBossTTL))
		}
	}
	return ledger
}

func (l *gameLedger) endBoss(at time.Time) {
	if at.After(l.bossEnd) {
		l.bossEnd = at
	}
}

// canFix reports whether a run in the given place can fix the workflow's boss: a run of an older commit than the newest failure cannot.
func (l *gameLedger) canFix(key gameFlowKey, order gameOrder) bool {
	flow := l.flows[key]
	return flow == nil || !order.before(flow.bossOrder)
}

func (l *gameLedger) day(at time.Time) *gameDay {
	start := jstDayStart(at)
	day := l.days[start]
	if day == nil {
		day = &gameDay{}
		l.days[start] = day
	}
	return day
}

// currentBoss returns the latest outstanding default-branch failure that is still fresh at the given time.
func (l *gameLedger) currentBoss(at time.Time) (*gameBoss, gameFlowKey) {
	var best *gameFlow
	var bestKey gameFlowKey
	for key, flow := range l.flows {
		if flow.boss == nil || flow.bossLast.Before(at.Add(-gameBossTTL)) {
			continue
		}
		if best == nil || flow.bossLast.After(best.bossLast) ||
			(flow.bossLast.Equal(best.bossLast) && (key.project < bestKey.project ||
				(key.project == bestKey.project && key.workflow < bestKey.workflow))) {
			best, bestKey = flow, key
		}
	}
	if best == nil {
		return nil, gameFlowKey{}
	}
	boss := *best.boss
	return &boss, bestKey
}

func (l *gameLedger) repo(project int64, info model.Project) *gameRepoTally {
	tally := l.repos[project]
	if tally == nil {
		tally = &gameRepoTally{id: project, project: info}
		l.repos[project] = tally
	}
	return tally
}

func (l *gameLedger) record(row model.MetricRow, project model.Project) {
	repo := l.repo(row.ProjectID, project)
	key := gameFlowKey{project: row.ProjectID, workflow: row.WorkflowID}
	flow := l.flows[key]
	if flow == nil {
		flow = &gameFlow{name: l.names[key]}
		if flow.name == "" {
			flow.name = row.Workflow
		}
		l.flows[key] = flow
	}
	at := completedAt(row)
	if l.firstAt.IsZero() || at.Before(l.firstAt) {
		l.firstAt = at
	}
	if at.After(repo.lastAt) {
		repo.lastAt = at
	}
	if at.After(flow.lastAt) {
		flow.lastAt = at
	}
	category := conclusionCategory(row.Conclusion)
	run := gameRunKey{project: row.ProjectID, run: row.RunID}
	order := orderOf(row.CreatedAt, row.RunID)
	// A success or failure of an older commit finishing late does not overturn the result of a newer one.
	newer := !order.before(flow.resultOrder)
	switch category {
	case "success":
		l.facts[run] = l.succeed(row, repo, flow, key, at, order, newer)
	case "failure":
		l.facts[run] = l.fail(row, repo, flow, at, order)
	}
	repo.history = appendCapped(repo.history, category, gameHistory)
	flow.last = category
	if (category == "failure" || category == "success") && newer {
		flow.result = category
		flow.resultOrder = order
	}
	if row.DurationSec > 0 {
		flow.lastDur = row.DurationSec
	}
}

func (l *gameLedger) succeed(row model.MetricRow, repo *gameRepoTally, flow *gameFlow,
	key gameFlowKey, at time.Time, order gameOrder, newer bool) gameRunFact {
	var fact gameRunFact
	oldLevel := gameLevel(repo.okTotal)
	repo.okTotal++
	repo.streak++
	newLevel := gameLevel(repo.okTotal)
	l.combo++
	if l.combo > l.bestCombo {
		l.bestCombo = l.combo
	}
	fact.combo = l.combo
	xp := 12 + minInt(repo.streak, gameStreakCap)
	if flow.result == "failure" && newer {
		fact.fix = true
		xp += gameFixXP
		l.day(at).fix++
	}
	// Only a default-branch success of the failing run or a newer one clears a default-branch failure, and it is a kill only when that failure is the boss at this moment.
	if defaultBranchRun(row.Branch, row.Event, repo.project) {
		if flow.boss != nil && !order.before(flow.bossOrder) {
			end := at
			if boss, bossKey := l.currentBoss(at); boss != nil && bossKey == key {
				fact.bossKill = true
				fact.bossName = boss.Name
				xp += gameBossXP
				l.kills++
				l.lastKill = at
				l.day(at).kill++
			} else if flow.bossLast.Before(at.Add(-gameBossTTL)) {
				end = flow.bossLast.Add(gameBossTTL)
			}
			l.endBoss(end)
			flow.boss = nil
		}
		if !order.before(flow.cleanOrder) {
			flow.cleanOrder = order
		}
	}
	if newLevel > oldLevel {
		fact.levelUp = newLevel
	}
	fact.xp = xp
	repo.xp += xp
	l.xp += xp
	l.coins += 3 + minInt(l.combo, gameComboCap)/3
	if d := row.DurationSec; d > 0 {
		prev, seen := l.best[flow.name]
		fact.record = seen && d < prev
		if !seen || d < prev {
			l.best[flow.name] = d
		}
		repo.durations = appendCapped(repo.durations, d, gameAverageWindow)
		flow.durations = appendCapped(flow.durations, d, gameAverageWindow)
		l.orgDurs = appendCapped(l.orgDurs, d, gameMedianWindow)
		if flow.name == "CI" && (l.bestCI == 0 || d < l.bestCI) {
			l.bestCI = d
		}
	}
	l.orgRecent = appendCapped(l.orgRecent, "success", gameRateWindow)
	day := l.day(at)
	day.ok++
	if isShipWorkflow(flow.name) {
		day.ship++
	}
	return fact
}

func (l *gameLedger) fail(row model.MetricRow, repo *gameRepoTally, flow *gameFlow, at time.Time, order gameOrder) gameRunFact {
	fact := gameRunFact{brokenCombo: l.combo}
	l.combo = 0
	repo.streak = 0
	l.orgRecent = appendCapped(l.orgRecent, "failure", gameRateWindow)
	l.day(at).fail++
	// A default-branch success of the same or a newer run has already fixed this failure, so it raises no boss.
	if defaultBranchRun(row.Branch, row.Event, repo.project) && !order.before(flow.cleanOrder) {
		if flow.boss == nil {
			flow.boss = &gameBoss{
				Repo:       shortRepo(repo.project.FullName),
				RepoID:     repo.project.FullName,
				Workflow:   flow.name,
				WorkflowID: row.WorkflowID,
				Branch:     row.Branch,
				Name:       bugName(flow.name),
				Since:      at,
			}
			flow.bossOrder = order
		} else if !order.before(flow.bossOrder) {
			flow.bossOrder = order
		}
		flow.bossLast = at
	}
	return fact
}

func (l *gameLedger) event(run model.RunRow, kind string, at time.Time) gameEvent {
	event := gameEvent{
		ID:         fmt.Sprintf("%d:%d", run.ProjectID, run.RunID),
		Attempt:    run.RunAttempt,
		Repo:       shortRepo(run.Project),
		RepoID:     run.Project,
		Workflow:   run.Workflow,
		WorkflowID: run.WorkflowID,
		Branch:     run.Branch,
		Title:      run.DisplayTitle,
		RunNumber:  run.RunNumber,
		Actor:      run.Actor,
		Kind:       kind,
		At:         at,
		URL:        run.HTMLURL,
		Progress:   -1,
	}
	key := gameFlowKey{project: run.ProjectID, workflow: run.WorkflowID}
	if kind == "start" {
		event.Progress = l.progressOf(key, at)
		if flow := l.flows[key]; flow != nil {
			event.ExpectedSec = meanSeconds(flow.durations)
		}
		return event
	}
	event.DurationSec = run.DurationSec
	fact := l.facts[gameRunKey{project: run.ProjectID, run: run.RunID}]
	event.XP = fact.xp
	event.Fix = fact.fix
	event.Record = fact.record
	event.BossKill = fact.bossKill
	event.BossName = fact.bossName
	event.LevelUp = fact.levelUp
	if kind == "success" {
		event.Combo = fact.combo
	} else {
		event.BrokenCombo = fact.brokenCombo
	}
	return event
}

func (l *gameLedger) progressOf(key gameFlowKey, at time.Time) float64 {
	flow := l.flows[key]
	if flow == nil {
		return -1
	}
	average := meanSeconds(flow.durations)
	if average <= 0 {
		return -1
	}
	progress := l.now.Sub(at).Seconds() / average
	return math.Min(0.99, math.Max(0, progress))
}

func (l *gameLedger) repoStatus(project int64, running int) string {
	if running > 0 {
		return "running"
	}
	status := "idle"
	for key, flow := range l.flows {
		if key.project != project {
			continue
		}
		switch flow.result {
		case "failure":
			return "failure"
		case "success":
			status = "success"
		}
	}
	return status
}

func (l *gameLedger) workflowsOf(project int64, starts map[gameFlowKey]gameEvent) []gameWorkflow {
	keys := map[gameFlowKey]bool{}
	for key := range l.flows {
		if key.project == project {
			keys[key] = true
		}
	}
	for key := range starts {
		if key.project == project {
			keys[key] = true
		}
	}
	type ranked struct {
		item   gameWorkflow
		rank   int
		lastAt time.Time
	}
	all := make([]ranked, 0, len(keys))
	for key := range keys {
		flow := l.flows[key]
		var entry ranked
		entry.rank = 2
		if flow != nil {
			entry.item = gameWorkflow{ID: key.workflow, Name: flow.name, State: flow.last, DurationSec: flow.lastDur, Progress: -1}
			entry.lastAt = flow.lastAt
			if flow.result == "failure" {
				entry.rank = 1
			}
		}
		if event, ok := starts[key]; ok {
			entry.item.ID = key.workflow
			// The run in progress may be a re-run carrying the name from before a rename; the card shows the workflow's current name.
			entry.item.Name = l.names[key]
			if entry.item.Name == "" {
				entry.item.Name = event.Workflow
			}
			entry.item.State = "running"
			entry.item.Progress = event.Progress
			entry.rank = 0
		}
		all = append(all, entry)
	}
	// Running, then failing, then the most recently finished workflows survive the cut.
	sort.Slice(all, func(i, j int) bool {
		if all[i].rank != all[j].rank {
			return all[i].rank < all[j].rank
		}
		if !all[i].lastAt.Equal(all[j].lastAt) {
			return all[i].lastAt.After(all[j].lastAt)
		}
		return all[i].item.Name < all[j].item.Name
	})
	if len(all) > gameRepoFlows {
		all = all[:gameRepoFlows]
	}
	out := make([]gameWorkflow, 0, len(all))
	for _, entry := range all {
		out = append(out, entry.item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].State < out[j].State
	})
	return out
}

func (l *gameLedger) bossView(starts map[gameFlowKey]gameEvent) *gameBoss {
	if l.boss == nil {
		return nil
	}
	boss := *l.boss
	boss.HP = 100
	if event, ok := starts[l.bossFlow]; ok {
		boss.FixRun = event.RunNumber
		progress := math.Max(0, event.Progress)
		boss.HP = int(math.Max(5, math.Round(100*(1-0.95*progress))))
	}
	return &boss
}

func (l *gameLedger) today() gameDay {
	if day := l.days[l.todayAt]; day != nil {
		return *day
	}
	return gameDay{}
}

func (l *gameLedger) quests() []gameQuest {
	return questsOf(l.today())
}

// questRewards sums the rewards of every quest completed on any JST day, so the coin total does not drop when the day turns.
func (l *gameLedger) questRewards() int {
	total := 0
	for _, day := range l.days {
		for _, quest := range questsOf(*day) {
			if quest.Done {
				total += quest.Reward
			}
		}
	}
	return total
}

func questsOf(day gameDay) []gameQuest {
	quests := []gameQuest{
		{Key: "ok", Title: "成功跑完 40 次 workflow", Current: day.ok, Goal: 40, Reward: 50},
		{Key: "fix", Title: "修好 3 个失败的 workflow", Current: day.fix, Goal: 3, Reward: 80},
		{Key: "ship", Title: "发版 / 发布站点成功 4 次", Current: day.ship, Goal: 4, Reward: 60},
		{Key: "kill", Title: "击杀 1 只 BUG Boss", Current: day.kill, Goal: 1, Reward: 120},
	}
	for i := range quests {
		if quests[i].Current >= quests[i].Goal {
			quests[i].Current = quests[i].Goal
			quests[i].Done = true
		}
	}
	return quests
}

func repoRecent(candidates []gameCandidate, project int64, limit int) []gameEvent {
	out := []gameEvent{}
	for _, candidate := range candidates {
		if candidate.project != project {
			continue
		}
		out = append(out, candidate.event)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func queuedStatus(status string) bool {
	switch status {
	case "queued", "requested", "waiting", "pending":
		return true
	}
	return false
}

func conclusionCategory(conclusion string) string {
	switch {
	case metrics.IsSuccess(conclusion):
		return "success"
	case metrics.IsFailure(conclusion):
		return "failure"
	}
	return "other"
}

func completedAt(row model.MetricRow) time.Time {
	if row.CompletedAt != nil {
		return *row.CompletedAt
	}
	return row.CreatedAt.Add(time.Duration(row.DurationSec) * time.Second)
}

// defaultBranchRun reports whether a run tested the repository's default branch itself. A pull request whose head branch carries the default branch's name, such as one from a fork's main, did not.
func defaultBranchRun(branch, event string, project model.Project) bool {
	return branch != "" && branch == defaultBranch(project) && !strings.HasPrefix(event, "pull_request")
}

func defaultBranch(project model.Project) string {
	if project.DefaultBranch == "" {
		return "main"
	}
	return project.DefaultBranch
}

func jstDayStart(now time.Time) time.Time {
	year, month, day := now.In(gameJST).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, gameJST)
}

func gameLevel(okTotal int) int {
	level := 1 + okTotal/gameLevelStep
	if level > gameMaxLevel {
		level = gameMaxLevel
	}
	if level < 1 {
		level = 1
	}
	return level
}

func orgLevel(xp int) int {
	return int(math.Floor(math.Sqrt(float64(xp)/60))) + 1
}

// gameRate reports the success share of decided runs. Cancelled, skipped and
// other outcomes are not failures, so they stay out of the base.
func gameRate(history []string) float64 {
	success, failure := gameTally(history)
	if success+failure == 0 {
		return 0
	}
	return float64(success) / float64(success+failure)
}

// gameDecided counts the success and failure entries in a history.
func gameDecided(history []string) int {
	success, failure := gameTally(history)
	return success + failure
}

func gameTally(history []string) (success, failure int) {
	for _, value := range history {
		switch value {
		case "success":
			success++
		case "failure":
			failure++
		}
	}
	return success, failure
}

func meanSeconds(values []int64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum int64
	for _, value := range values {
		sum += value
	}
	return float64(sum) / float64(len(values))
}

func gameAccent(name string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(name))
	return gameAccents[int(hash.Sum32()%uint32(len(gameAccents)))]
}

func sumRunning(running map[int64]int) int {
	total := 0
	for _, count := range running {
		total += count
	}
	return total
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func appendCapped[T any](values []T, value T, limit int) []T {
	values = append(values, value)
	if len(values) > limit {
		values = values[len(values)-limit:]
	}
	return values
}

func median(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	copied := append([]int64(nil), values...)
	sort.Slice(copied, func(i, j int) bool { return copied[i] < copied[j] })
	return copied[len(copied)/2]
}

func buildHeat(now time.Time, rows []model.MetricRow) [][]int {
	start := jstDayStart(now).AddDate(0, 0, -(gameHeatDays - 1))
	heat := make([][]int, gameHeatDays)
	for i := range heat {
		heat[i] = make([]int, gameHeatHours)
	}
	for _, row := range rows {
		if row.CreatedAt.Before(start) || row.CreatedAt.After(now) {
			continue
		}
		day := int(row.CreatedAt.Sub(start) / (24 * time.Hour))
		if day < 0 || day >= gameHeatDays {
			continue
		}
		heat[day][row.CreatedAt.In(gameJST).Hour()]++
	}
	return heat
}

var gameBugSubstrings = []struct {
	match string
	name  string
}{
	{"test", "Flaky 虫"},
	{"check", "检查虫"},
	{"codeql", "漏洞虫"},
	{"security", "漏洞虫"},
	{"release", "发版虫"},
	{"package", "打包虫"},
	{"site", "404 虫"},
	{"pages", "404 虫"},
	{"website", "404 虫"},
	{"build", "构建虫"},
}

func bugName(workflow string) string {
	lower := strings.ToLower(strings.TrimSpace(workflow))
	if name, ok := gameBugNames[lower]; ok {
		return name
	}
	for _, item := range gameBugSubstrings {
		if strings.Contains(lower, item.match) {
			return item.name
		}
	}
	return "Bug 虫"
}

func isShipWorkflow(name string) bool {
	lower := strings.ToLower(name)
	for _, token := range []string{"release", "deploy", "publish", "pages", "site", "website", "package"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func initials(org string) string {
	var letters []rune
	for _, r := range strings.ToUpper(org) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			letters = append(letters, r)
		}
	}
	if len(letters) >= 2 {
		return string(letters[:2])
	}
	if len(letters) == 1 {
		return string(letters[0])
	}
	return "CI"
}
