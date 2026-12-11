package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

type fakeSource struct {
	snapshot Snapshot
	err      error
}

func (f fakeSource) Load(context.Context) (Snapshot, error) {
	if f.err != nil {
		return Snapshot{}, f.err
	}
	return f.snapshot, nil
}

func floatPtr(v float64) *float64 { return &v }

func fixture() Snapshot {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	points := make([]float64, 144)
	for i := range points {
		points[i] = 10 + float64(i%20)
	}
	points[60] = 40
	repos := []Entry{{
		ID: "repo:nsgo-dev/nsgo", Kind: "repo", Name: "nsgo", Project: "nsgo-dev/nsgo",
		RunsPerDay: 10, HoursPerDay: 20, AverageMinutes: floatPtr(5), SuccessRate: floatPtr(0.8),
		ShareHours: 40, ShareRuns: floatPtr(10),
	}}
	flows := []Entry{
		{ID: "flow:nsgo-dev/nsgo/Test", Kind: "flow", Name: "Test", Project: "nsgo",
			RunsPerDay: 8, HoursPerDay: 18, AverageMinutes: floatPtr(9), SuccessRate: floatPtr(0.75),
			ShareHours: 36, ShareRuns: floatPtr(8)},
		{ID: "flow:nsgo-dev/nsgo/Check", Kind: "flow", Name: "Check", Project: "nsgo",
			RunsPerDay: 4, HoursPerDay: 9, AverageMinutes: floatPtr(7), SuccessRate: floatPtr(0.9),
			ShareHours: 18, ShareRuns: floatPtr(4)},
	}
	platforms := []Entry{{ID: "plat:Linux", Kind: "plat", Name: "Linux", Sub: "job 时长",
		HoursPerDay: 30, ShareHours: 60}}
	ledger := append(append(append([]Entry{}, repos...), flows...), platforms...)
	return Snapshot{FetchedAt: now, Observatory: Observatory{
		WindowDays: 7, From: now.AddDate(0, 0, -7), To: now, Org: "nsgo-dev",
		ReposTotal: 10, ReposActive: 4,
		Readouts: Readouts{RunsPerDay: 100, HoursPerDay: 50, AverageConcurrency: 12.5, PeakConcurrency: 40},
		Pulse: Pulse{Points: points, Max: 40, Lanes: []Lane{{
			Name: "Test", Project: "nsgo", RunsPerDay: 12, HoursPerDay: 8,
			Runs: []LaneRun{{Start: 0.1, Duration: 0.01, Conclusion: "success"},
				{Start: 0.5, Duration: 0.02, Conclusion: "failure"}},
		}}},
		Anatomy: map[string][]Entry{"repos": repos, "flows": flows},
		Findings: []Finding{
			{Severity: "crit", Title: "Test 在窗口内从未成功", Body: "nsgo：3 次失败、1 次取消、0 次成功。",
				Evidence: "0 / 3", EvidenceCaption: "成功 / 失败", Check: "→ 查失败原因",
				Target: "flow:nsgo-dev/nsgo/Test"},
			{Severity: "high", Title: "Test 一项占全组织约 36% 的时长", Body: "每天约 8 次、18 小时。",
				Evidence: "18 h", EvidenceCaption: "/ 天", Check: "→ 查触发条件",
				Target: "flow:nsgo-dev/nsgo/Test"},
		},
		WhatIf: WhatIf{TotalHoursPerDay: 50, Levers: []Lever{
			{ID: "flow:nsgo-dev/nsgo/Test", Name: "Test", Project: "nsgo", RunsPerDay: 8, AverageMinutes: 9, HoursPerDay: 18},
			{ID: "flow:nsgo-dev/nsgo/Check", Name: "Check", Project: "nsgo", RunsPerDay: 4, AverageMinutes: 7, HoursPerDay: 9},
		}},
		Ledger: ledger, Notes: "窗口内 run 时长来自已同步运行。",
		Game: Game{
			Org: "nsgo-dev", Initials: "NS", Level: 3, XP: 420, Coins: 128, Combo: 4,
			BestCombo: 9, RunsToday: 36,
			SuccessRate: 0.82, MedianSeconds: 420, Running: 3, Queued: 2, BestBuild: 75, Kills: 4,
			Repos: []GameRepo{
				{ID: "nsgo-dev/nsgo", Name: "nsgo", FullName: "nsgo-dev/nsgo", Level: 4, XP: 420, Status: "success",
					Streak: 3, OKTotal: 35, Rate: 0.8, Decided: 7, AverageSeconds: 610, Running: 2, Accent: "#4493F8",
					History: []string{"success", "failure", "success", "success", "success", "failure", "success"},
					Workflows: []GameWorkflow{{Name: "Test", State: "running", DurationSec: 540, Progress: 0.4},
						{Name: "Check", State: "success", DurationSec: 300}},
					Recent: []GameEvent{{ID: "1:139", Repo: "nsgo", Workflow: "Check", Branch: "main", Title: "fix: cache",
						RunNumber: 139, Actor: "dependabot", Kind: "success", At: now.Add(-10 * time.Minute), DurationSec: 300, XP: 15}}},
				{ID: "nsgo-dev/spruce-app", Name: "spruce-app", FullName: "nsgo-dev/spruce-app", Level: 2, XP: 120, Status: "running",
					Streak: 0, OKTotal: 10, Rate: 0.5, Decided: 7, AverageSeconds: 420, Running: 1, Boss: true, Accent: "#AB7DF8",
					History:   []string{"success", "failure", "failure", "success", "failure", "success", "failure"},
					Workflows: []GameWorkflow{{Name: "CI", State: "running", DurationSec: 420, Progress: 0.2}},
					Recent: []GameEvent{{ID: "2:140", Repo: "spruce-app", Workflow: "CI", Branch: "main", Title: "feat: site",
						RunNumber: 140, Actor: "haduki", Kind: "failure", At: now.Add(-5 * time.Minute), DurationSec: 420}}},
			},
			Events: []GameEvent{
				{ID: "2:141", Repo: "spruce-app", Workflow: "CI", Branch: "main", Title: "feat: site", RunNumber: 141,
					Actor: "haduki", Kind: "start", At: now.Add(-2 * time.Minute), Progress: 0.2},
				{ID: "2:140", Repo: "spruce-app", Workflow: "CI", Branch: "main", Title: "feat: site", RunNumber: 140,
					Actor: "haduki", Kind: "failure", At: now.Add(-5 * time.Minute), DurationSec: 420},
				{ID: "1:139", Repo: "nsgo", Workflow: "Check", Branch: "main", Title: "fix: cache", RunNumber: 139,
					Actor: "dependabot", Kind: "success", At: now.Add(-10 * time.Minute), DurationSec: 300, XP: 15},
			},
			Boss: &GameBoss{Repo: "spruce-app", Workflow: "CI", Name: "构建虫", Since: now.Add(-2 * time.Hour), HP: 60, FixRun: 141},
			Quests: []GameQuest{
				{Key: "ok", Title: "成功跑完 40 次 workflow", Current: 36, Goal: 40, Reward: 50},
				{Key: "fix", Title: "修好 3 个失败的 workflow", Current: 3, Goal: 3, Reward: 80, Done: true},
				{Key: "ship", Title: "发版 / 发布站点成功 4 次", Current: 0, Goal: 4, Reward: 60},
				{Key: "kill", Title: "击杀 1 只 BUG Boss", Current: 1, Goal: 1, Reward: 120, Done: true},
			},
			Heat:       [][]int{{0, 1, 2}, {3, 4, 5}},
			PeaceSince: nil,
		},
	}}
}

func TestObservatoryShowsAPIError(t *testing.T) {
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return GameRoot(cx, fakeSource{err: errors.New("api down")})
	}, nsgotest.Size(1440, 900))

	app.WaitUntil(5*time.Second, func() bool { return app.Exists("text:无法读取观测数据：api down") })
	if !strings.Contains(app.Dump(), "无法读取观测数据") {
		t.Error("error message missing")
	}
}

func TestGameRendersLiveReposAndFocus(t *testing.T) {
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return GameRoot(cx, fakeSource{snapshot: fixture()})
	}, nsgotest.Size(1440, 900))

	app.WaitUntil(5*time.Second, func() bool { return app.Exists("id:repo-nsgo") })
	for _, selector := range []string{
		"id:repo-nsgo", "id:repo-spruce-app", "id:city-scene",
		"text:CI 建造大作战", "text:每日任务", "text:任务日志", "text:构建虫",
	} {
		if !app.Exists(selector) {
			t.Errorf("missing %s", selector)
		}
	}
	app.Press("id:repo-nsgo")
	app.WaitUntil(2*time.Second, func() bool { return app.Exists("id:focus-card") })
	if !strings.Contains(app.Dump(), "在 GitHub 查看 nsgo 的 Actions") {
		t.Error("focus card missing actions link")
	}
}

func TestGameCollapsesPanelsAndHud(t *testing.T) {
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return GameRoot(cx, fakeSource{snapshot: fixture()})
	}, nsgotest.Size(1440, 900))

	app.WaitUntil(5*time.Second, func() bool { return app.Exists("id:repo-nsgo") })
	app.Press("id:collapse-left")
	app.WaitUntil(2*time.Second, func() bool { return !app.Exists("id:repo-nsgo") })
	app.Press("id:expand-left")
	app.WaitUntil(2*time.Second, func() bool { return app.Exists("id:repo-nsgo") })

	app.Press("id:hide-hud")
	app.WaitUntil(2*time.Second, func() bool { return !app.Exists("id:repo-nsgo") && app.Exists("id:show-hud") })
	app.Press("id:show-hud")
	app.WaitUntil(2*time.Second, func() bool { return app.Exists("id:repo-nsgo") })
}

func TestOrgCardShowsLogoForNSGoOnly(t *testing.T) {
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return GameRoot(cx, fakeSource{snapshot: fixture()})
	}, nsgotest.Size(1440, 900))
	app.WaitUntil(5*time.Second, func() bool { return app.Exists("text:nsgo-dev") })
	if !app.Exists("label:NSGo") {
		t.Error("nsgo-dev org card has no NSGo logo")
	}
	if app.Exists("text:NS") {
		t.Error("nsgo-dev org card still shows its initials")
	}

	other := fixture()
	other.Observatory.Game.Org, other.Observatory.Game.Initials = "octo-org", "OO"
	app2 := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return GameRoot(cx, fakeSource{snapshot: other})
	}, nsgotest.Size(1440, 900))
	app2.WaitUntil(5*time.Second, func() bool { return app2.Exists("text:octo-org") })
	if !app2.Exists("text:OO") || app2.Exists("label:NSGo") {
		t.Error("other orgs should keep their initials tile under the avatar")
	}
	if !app2.Exists("id:org-avatar-image") {
		t.Error("other orgs should show their GitHub avatar")
	}
	// Once the avatar has loaded the initials go, so a transparent avatar does not show them through.
	app2.Load("id:org-avatar-image", core.Size{Width: 116, Height: 116})
	app2.WaitUntil(2*time.Second, func() bool { return !app2.Exists("text:OO") })
	if !app2.Exists("id:org-avatar-image") {
		t.Error("the avatar should stay after it loads")
	}
	if app.Exists("id:org-avatar-image") {
		t.Error("nsgo-dev should show its bundled logo, not a fetched avatar")
	}
}

func TestOrgAvatarURL(t *testing.T) {
	for org, want := range map[string]string{
		"everyapi-ai":           "https://github.com/everyapi-ai.png?size=116",
		"yldm-tech":             "https://github.com/yldm-tech.png?size=116",
		"Octo42":                "https://github.com/Octo42.png?size=116",
		"":                      "",
		"-lead":                 "",
		"trail-":                "",
		"a/b":                   "",
		"x?y=1":                 "",
		"../etc":                "",
		"名前":                    "",
		strings.Repeat("a", 40): "",
	} {
		if got := orgAvatarURL(org); got != want {
			t.Errorf("orgAvatarURL(%q) = %q, want %q", org, got, want)
		}
	}
}
