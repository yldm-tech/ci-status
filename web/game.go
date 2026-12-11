package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	uikit "github.com/nsgo-dev/nsgo/ui"
	"github.com/nsgo-dev/nsgo/web"
)

var (
	gBg      = core.RGB(0x0D1117)
	gSurface = core.RGB(0x161B22)
	gPanel   = core.RGBA(0x0D1117, 0.92)
	gBorder  = core.RGB(0x30363D)
	gLine    = core.RGB(0x21262D)
	gTrack   = core.RGB(0x21262D)
	gInk     = core.RGB(0xE6EDF3)
	gMuted   = core.RGB(0x9198A1)
	gFaint   = core.RGB(0x6E7681)
	gDim     = core.RGB(0x484F58)
	gGreen   = core.RGB(0x3FB950)
	gGreenD  = core.RGB(0x238636)
	gGreenDD = core.RGB(0x0E4429)
	gYellow  = core.RGB(0xE3B341)
	gAmber   = core.RGB(0xD29922)
	gRed     = core.RGB(0xF85149)
	gRedSoft = core.RGB(0xFF7B72)
	gRedPale = core.RGB(0xFFA198)
	gBlue    = core.RGB(0x4493F8)
	gPurple  = core.RGB(0xAB7DF8)
	gGame    = `"Noto Sans SC", -apple-system, BlinkMacSystemFont, "Segoe UI", system-ui, sans-serif`
	gMono    = "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace"
)

const (
	sceneFPS   = 33
	sceneFrame = time.Second / sceneFPS

	// The city spins in on the first snapshot: one turn, fast to rest.
	introSeconds = 2.6
	introFrom    = -2 * math.Pi
)

type gameUI struct {
	cx          *core.Scope
	state       *core.Signal[viewState]
	selected    *core.Signal[string]
	left        *core.Signal[bool]
	right       *core.Signal[bool]
	bottom      *core.Signal[bool]
	hud         *core.Signal[bool]
	boss        *core.Signal[bool]
	anim        *core.Signal[int]
	rotation    *core.Signal[float32]
	clock       *core.Signal[int]
	panStart    float32
	fling       float32
	introActive bool
	introStart  bool
	introTime   float32
	frames      int
	toasts      toastQueue
	focus       focusKeeper

	toastRev   *core.Signal[int]
	scene      *cityScene
	seenEvents map[string]int
	doneQuests map[string]string
	seeded     bool
	// midTop is where the wide HUD's middle row starts, below the top bar, as last laid out; 0 before the first layout.
	midTop *core.Signal[float32]
	// avatarLoaded is the org avatar URL that has finished loading, so the org card drops its initials tile only under a picture that is really there.
	avatarLoaded *core.Signal[string]
	// fetching is true while a snapshot request is in flight.
	fetching *core.Signal[bool]
	// reload asks for a snapshot now, in place of the scheduled one; it does nothing while a request is in flight.
	reload func()
}

// GameRoot builds the single-screen construction game over the live CI data.
func GameRoot(cx *core.Scope, source Source) core.Node {
	cx.SetTheme(gameTheme())
	cx.SetSubtreeAppearance(core.AppearanceDark)
	ui := newGameUI(cx)

	var load func()
	var next func() bool
	load = func() {
		if ui.fetching.Get() {
			return
		}
		if next != nil {
			next()
			next = nil
		}
		ui.fetching.Set(true)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			snapshot, err := source.Load(ctx)
			cx.Post(func() {
				current := ui.state.Get()
				if err != nil {
					current.err = err.Error()
				} else {
					current.snapshot = &snapshot
					current.err = ""
					ui.absorb(snapshot)
				}
				ui.state.Set(current)
				ui.fetching.Set(false)
				next = cx.AfterFunc(30*time.Second, load)
			})
		}()
	}
	ui.reload = load
	cx.AfterFunc(time.Millisecond, load)

	var tick func()
	tick = func() {
		if cx.Env().Lifecycle() == core.LifecycleBackground {
			cx.AfterFunc(sceneFrame, tick)
			return
		}
		ui.frame(ui.Reduce())
		cx.AfterFunc(sceneFrame, tick)
	}
	cx.AfterFunc(sceneFrame, tick)

	// The root rebuilds only for the window and the HUD switch. Each part that shows the snapshot or a toast is a region of its own, so a refresh every 30 seconds keeps the panels, their scroll offsets and the open detail card.
	return core.Dynamic(func(cx *core.Scope) core.Node {
		window := cx.Env().Window()
		children := []core.Node{web.Head{TitleFunc: func() string { return pageTitle(gameData(ui).Org) }, Description: pageDescription}}
		// Narrow layouts draw the city inside the scrolling column, beside its legend.
		if window.Width > 900 || !ui.hud.Get() {
			children = append(children, cityStage(ui, false))
		}
		// The panels wait for the first snapshot, as before it they would show zeros that read like real data.
		children = append(children,
			core.Show{When: func() bool { return ui.state.Get().snapshot != nil }, Then: func(cx *core.Scope) core.Node {
				return core.Show{When: func() bool { return ui.hud.Get() }, Then: func(cx *core.Scope) core.Node {
					return gameHUD(cx, ui, window.Width)
				}, Else: func(cx *core.Scope) core.Node {
					return hiddenHUD(ui)
				}}
			}, Else: func(cx *core.Scope) core.Node {
				return core.Dynamic(func(cx *core.Scope) core.Node { return loadCard(ui) })
			}},
			core.Dynamic(func(cx *core.Scope) core.Node { return loadNotice(ui) }))
		return core.View{Style: core.Style{Width: core.Pct(100), Height: core.Pct(100),
			Background: gBg, Color: gInk, Position: core.Relative, Overflow: core.Hidden},
			Children: children}
	})
}

func newGameUI(cx *core.Scope) *gameUI {
	saved := storedPanels()
	return &gameUI{
		cx:           cx,
		state:        core.NewSignal(cx, viewState{}),
		selected:     core.NewSignal(cx, ""),
		left:         core.NewSignal(cx, saved.Left),
		right:        core.NewSignal(cx, saved.Right),
		bottom:       core.NewSignal(cx, saved.Bottom),
		hud:          core.NewSignal(cx, saved.HUD),
		boss:         core.NewSignal(cx, saved.Boss),
		anim:         core.NewSignal(cx, 0),
		rotation:     core.NewSignal(cx, float32(0)),
		clock:        core.NewSignal(cx, 0),
		toastRev:     core.NewSignal(cx, 0),
		midTop:       core.NewSignal(cx, float32(0)),
		fetching:     core.NewSignal(cx, false),
		avatarLoaded: core.NewSignal(cx, ""),
		scene:        &cityScene{},
		seenEvents:   map[string]int{},
		doneQuests:   map[string]string{},
	}
}

// frame moves the scene on by one frame. Reduced motion stops the animation clock, so it also settles what was moving when it turned on: the intro ends at the design angle, a fling stops and the celebrations are dropped, which would otherwise stay painted mid-flight.
func (u *gameUI) frame(reduce bool) {
	u.frames++
	if reduce {
		if u.introActive {
			u.introActive = false
			u.rotation.Set(0)
		}
		u.fling = 0
		u.scene.clearEffects()
	} else {
		u.anim.Set(u.anim.Get() + 1)
		if u.introActive {
			u.introTime += 1 / float32(sceneFPS)
			u.rotation.Set(introAngle(u.introTime))
			if u.introTime >= introSeconds {
				u.introActive = false
				u.rotation.Set(0)
			}
		} else if u.fling != 0 {
			u.rotation.Set(u.rotation.Get() + u.fling/float32(sceneFPS))
			u.fling *= 0.92
			if math.Abs(float64(u.fling)) < 0.01 {
				u.fling = 0
			}
		}
	}
	// The clock reads the wall clock's second, since frames come later than their interval and counting them drifts.
	if second := int(u.now().Unix()); second != u.clock.Get() {
		u.clock.Set(second)
	}
	if u.frames%4 == 0 {
		queue, changed := advanceToasts(u.toasts, time.Now())
		u.toasts = queue
		if changed {
			u.toastRev.Set(u.toastRev.Get() + 1)
		}
	}
}

// now is the time the HUD and the city show.
func (u *gameUI) now() time.Time { return u.cx.WallTime() }

// liveNow is now for a part of the HUD that follows the clock: reading it makes the part update every second.
func (u *gameUI) liveNow() time.Time {
	_ = u.clock.Get()
	return u.now()
}

// focusKeeper hands the keyboard focus on to a control built again: a refresh rebuilds the HUD's parts and a toggle swaps a control for its counterpart, and neither should drop a keyboard user's place. Controls are known by their test IDs: key is the one holding the keyboard focus and owner its Ref, and pending is the one a toggle hands the focus to.
type focusKeeper struct {
	key     string
	owner   *core.Ref
	pending string
	// refs holds each control's latest Ref, for handing the focus to a control that stays in the tree.
	refs map[string]*core.Ref
}

// keep makes v the control key: it follows the keyboard focus to and from v and focuses v once it is in the tree when the control it replaces held the focus or a toggle handed the focus to it.
func (u *gameUI) keep(key string, v core.View) core.View {
	v.Ref, v.OnFocus, v.OnBlur = u.keepRef(key)
	return v
}

// keepText is keep for a link text, which hears the focus through a view around it shaped by style.
func (u *gameUI) keepText(key string, text core.Text, style core.Style) core.Node {
	var view core.View
	text.Ref, view.OnFocusIn, view.OnFocusOut = u.keepRef(key)
	view.Style = style
	view.Children = []core.Node{text}
	return view
}

func (u *gameUI) keepRef(key string) (*core.Ref, func(), func()) {
	ref := &core.Ref{}
	if u.focus.refs == nil {
		u.focus.refs = map[string]*core.Ref{}
	}
	u.focus.refs[key] = ref
	if u.focus.pending == key || (u.focus.key == key && u.focus.owner != nil) {
		u.focus.pending = ""
		u.cx.Post(ref.Focus)
	}
	focus := func() { u.focus.key, u.focus.owner = key, ref }
	// A replaced control hears its blur after the commit that removed it, which may come after its successor took the focus.
	blur := func() {
		if u.focus.owner == ref {
			u.focus.key, u.focus.owner = "", nil
		}
	}
	return ref, focus, blur
}

// handFocus passes the keyboard focus from the control from to the control to that a toggle builds in its place, when from has it.
func (u *gameUI) handFocus(from, to string) {
	if u.focus.key == from {
		u.focus.pending = to
	}
}

// returnFocus moves the keyboard focus from the control from, which is going away, to the first of the controls to that is in the tree, when from has it. A control's Ref outlives its unmounting in refs, so each is checked for being mounted.
func (u *gameUI) returnFocus(from string, to ...string) {
	if u.focus.key != from {
		return
	}
	for _, key := range to {
		if ref := u.focus.refs[key]; ref != nil {
			if _, mounted := ref.Bounds(); mounted {
				u.cx.Post(ref.Focus)
				return
			}
		}
	}
}

// absorb turns fresh events and completed quests into toasts. The first
// snapshot only records what was already there.
func (u *gameUI) absorb(snapshot Snapshot) {
	game := snapshot.Observatory.Game
	fresh, seen := freshEvents(game.Events, u.seenEvents)
	u.seenEvents = seen
	done, quests := newlyDone(game.Quests, u.doneQuests, questDay(snapshot))
	u.doneQuests = quests
	if !u.seeded {
		u.seeded = true
		u.beginIntro()
		return
	}
	if u.scene != nil && !u.Reduce() {
		u.scene.addCelebrations(fresh, game, u.anim.Get())
	}
	var items []toastItem
	for _, event := range fresh {
		items = append(items, eventToasts(event)...)
	}
	for _, quest := range done {
		items = append(items, questToast(quest))
	}
	if len(items) == 0 {
		return
	}
	u.toasts = enqueueToasts(u.toasts, items...)
	u.toastRev.Set(u.toastRev.Get() + 1)
}

// Reduce reports the platform's reduced-motion setting.
func (u *gameUI) Reduce() bool { return uikit.ReduceMotion(u.cx) }

// beginIntro starts the one-turn entrance on the first snapshot.
func (u *gameUI) beginIntro() {
	if u.introStart {
		return
	}
	u.introStart = true
	if u.Reduce() {
		return
	}
	u.introActive = true
	u.introTime = 0
	u.rotation.Set(float32(introFrom))
}

// introAngle eases the entrance from one full turn back to the design angle.
func introAngle(elapsed float32) float32 {
	e := elapsed / introSeconds
	if e < 0 {
		e = 0
	}
	if e > 1 {
		e = 1
	}
	eased := 1 - (1-e)*(1-e)*(1-e)
	return float32(introFrom * (1 - eased))
}

// rotate turns the city with a horizontal drag and lets it coast after a
// fling. A vertical drag stays with the page.
func (u *gameUI) rotate(event core.PanEvent) {
	switch event.Phase {
	case core.GestureBegan:
		u.introActive = false
		u.panStart = u.rotation.Get()
		u.fling = 0
	case core.GestureChanged:
		u.rotation.Set(u.panStart + float32(event.Translation.X)*0.008)
	case core.GestureEnded:
		if u.Reduce() {
			u.fling = 0
			return
		}
		u.fling = float32(event.Velocity.X) * 0.0015
		r := float64(u.rotation.Get())
		r = math.Mod(r+math.Pi, 2*math.Pi) - math.Pi
		u.rotation.Set(float32(r))
	case core.GestureCancelled:
		u.fling = 0
	}
}

func (u *gameUI) pulse() core.KeyframeAnimation {
	if u.Reduce() {
		return core.KeyframeAnimation{}
	}
	return core.KeyframeAnimation{Keyframes: core.KeyframesPulse, Duration: 1200 * time.Millisecond}
}

// pop and rise are the design's entry keyframes: the toast drops in from
// 94% with a slight overshoot, and the detail card rises ten points.
func (u *gameUI) pop() core.KeyframeAnimation {
	if u.Reduce() {
		return core.KeyframeAnimation{}
	}
	return core.KeyframeAnimation{Keyframes: core.CustomKeyframes(
		core.KeyframeStep{Offset: 0, Opacity: core.Alpha(0), Scale: 0.94, TranslateY: -0.06},
		core.KeyframeStep{Offset: 0.6, Opacity: core.Alpha(1), Scale: 1.02, TranslateY: 0.01},
		core.KeyframeStep{Offset: 1, Opacity: core.Alpha(1), Scale: 1},
	), Duration: 500 * time.Millisecond, Iterations: 1, Easing: core.EaseOut}
}

func (u *gameUI) rise() core.KeyframeAnimation {
	if u.Reduce() {
		return core.KeyframeAnimation{}
	}
	return core.KeyframeAnimation{Keyframes: core.CustomKeyframes(
		core.KeyframeStep{Offset: 0, Opacity: core.Alpha(0), TranslateY: 0.035},
		core.KeyframeStep{Offset: 1, Opacity: core.Alpha(1)},
	), Duration: 350 * time.Millisecond, Iterations: 1, Easing: core.EaseOut}
}

func (u *gameUI) hotIf(on bool) core.KeyframeAnimation {
	if !on {
		return core.KeyframeAnimation{}
	}
	return u.hot()
}

func (u *gameUI) hot() core.KeyframeAnimation {
	if u.Reduce() {
		return core.KeyframeAnimation{}
	}
	return core.KeyframeAnimation{Keyframes: core.KeyframesPulse, Duration: 1600 * time.Millisecond}
}

func (u *gameUI) spin() core.KeyframeAnimation {
	if u.Reduce() {
		return core.KeyframeAnimation{}
	}
	return core.KeyframeAnimation{Keyframes: core.KeyframesSpin, Duration: time.Second}
}

func (u *gameUI) toggleLeft() {
	value := !u.left.Get()
	u.handFocus(swapIDs(value, "expand-left", "collapse-left"))
	u.left.Set(value)
	storePanels(panelState{Left: value, Right: u.right.Get(), Bottom: u.bottom.Get(), HUD: u.hud.Get(), Boss: u.boss.Get()})
}

func (u *gameUI) toggleRight() {
	value := !u.right.Get()
	u.handFocus(swapIDs(value, "expand-right", "collapse-right"))
	u.right.Set(value)
	storePanels(panelState{Left: u.left.Get(), Right: value, Bottom: u.bottom.Get(), HUD: u.hud.Get(), Boss: u.boss.Get()})
}

func (u *gameUI) toggleBottom() {
	value := !u.bottom.Get()
	u.handFocus(swapIDs(value, "expand-bottom", "collapse-bottom"))
	u.bottom.Set(value)
	storePanels(panelState{Left: u.left.Get(), Right: u.right.Get(), Bottom: value, HUD: u.hud.Get(), Boss: u.boss.Get()})
}

func (u *gameUI) toggleHUD() {
	value := !u.hud.Get()
	u.handFocus(swapIDs(value, "show-hud", "hide-hud"))
	u.hud.Set(value)
	storePanels(panelState{Left: u.left.Get(), Right: u.right.Get(), Bottom: u.bottom.Get(), HUD: value, Boss: u.boss.Get()})
}

// toggleBoss folds the boss banner into a pill and back.
func (u *gameUI) toggleBoss() {
	value := !u.boss.Get()
	u.handFocus(swapIDs(value, "boss-pill", "boss-banner"))
	u.boss.Set(value)
	storePanels(panelState{Left: u.left.Get(), Right: u.right.Get(), Bottom: u.bottom.Get(), HUD: u.hud.Get(), Boss: value})
}

// swapIDs returns the control a toggle replaces and the one it shows: opening replaces closed with open, closing the reverse.
func swapIDs(opening bool, closed, open string) (string, string) {
	if opening {
		return closed, open
	}
	return open, closed
}

func gameHUD(cx *core.Scope, ui *gameUI, width core.Points) core.Node {
	if width <= 900 {
		return mobileHUD(cx, ui, width)
	}
	ratio := float32(2.3)
	if width <= 1180 {
		ratio = 1.6
	}
	return core.View{Style: core.Style{Position: core.Relative, ZIndex: 1, Width: core.Pct(100), Height: core.Pct(100), Direction: core.Column, Gap: 12,
		Padding: core.Edges{Top: 16, Right: 20, Bottom: 18, Left: 20}, PointerEvents: core.PointerEventsNone},
		Children: []core.Node{
			gameTop(cx, ui, width),
			gameMid(cx, ui, width),
			core.Show{When: func() bool { return ui.bottom.Get() },
				Then: func(cx *core.Scope) core.Node { return live(func() core.Node { return gameBottom(ui, ratio, width) }) },
				Else: func(cx *core.Scope) core.Node { return live(func() core.Node { return collapsedBottom(ui) }) }},
		}}
}

func mobileHUD(cx *core.Scope, ui *gameUI, width core.Points) core.Node {
	return uikit.ScrollView{TestID: "hud-scroll", Style: core.Style{Position: core.Relative, ZIndex: 1, Width: core.Pct(100), Height: core.Pct(100)},
		ContentStyle: core.Style{Width: core.Pct(100), Direction: core.Column, Gap: 12,
			Padding: core.Edges{Top: 16, Right: 20, Bottom: 18, Left: 20}},
		Children: []core.Node{
			live(func() core.Node { return gameTitleBlock(ui, gameData(ui), width) }),
			core.View{Style: core.Style{Direction: core.Row, Wrap: core.Wrap, JustifyContent: core.JustifySpaceBetween,
				Gap: 12, Width: core.Pct(100)}, Children: []core.Node{
				live(func() core.Node { return orgCard(ui, gameData(ui)) }), live(func() core.Node { return clockCard(cx, ui, gameData(ui), true) })}},
			repoPanel(ui, width),
			coreCenter(cx, ui, width, core.Pt(420)),
			eventPanel(ui, width),
			core.Show{When: func() bool { return ui.bottom.Get() },
				Then: func(cx *core.Scope) core.Node { return live(func() core.Node { return mobileBottom(ui, width) }) },
				Else: func(cx *core.Scope) core.Node { return live(func() core.Node { return collapsedBottom(ui) }) }},
		}}
}

// live builds a part of the HUD again whenever the snapshot or anything else it reads changes, leaving the views around it in place.
func live(build func() core.Node) core.Node {
	return core.Dynamic(func(*core.Scope) core.Node { return build() })
}

// pageDescription is the page's description while the app runs; nsgo.yaml's web.description is the same text for the static page.
const pageDescription = "CI 建造大作战：把 GitHub 组织的 Actions 实时画成一座工地城市，仓库是工地，运行是施工，失败着火，修好就打 BUG Boss。"

// pageTitle names the page after the org it shows. The static page title is nsgo.yaml's name until nsgo can set it apart (https://github.com/nsgo-dev/nsgo/issues/3707), so the running page sets its own.
func pageTitle(org string) string {
	if org == "" {
		return "CI 建造大作战"
	}
	return "CI 建造大作战 · " + org
}

// loadNotice reports a failed refresh over data already shown.
func loadNotice(ui *gameUI) core.Node {
	state := ui.state.Get()
	if state.snapshot == nil || state.err == "" {
		return core.View{}
	}
	return core.View{Style: core.Style{Position: core.Absolute, Top: core.Pct(44), Right: core.Pt(0), Left: core.Pt(0),
		AlignItems: core.AlignCenter, PointerEvents: core.PointerEventsNone}, Children: []core.Node{
		core.View{Style: panel(12).Merge(core.Style{Padding: core.Symmetric(10, 18), PointerEvents: core.PointerEventsOn}), Children: []core.Node{
			core.Text{Content: "无法读取观测数据：" + state.err, Style: core.Style{Color: gRedSoft, FontSize: 13}},
		}},
	}}
}

// loadCard stands in for the panels until the first snapshot arrives: it says what the page is waiting for, or why the first load failed with a way to try again.
func loadCard(ui *gameUI) core.Node {
	state := ui.state.Get()
	fetching := ui.fetching.Get()
	failed := state.err != "" && !fetching
	// The dots sit in a box of their own width, so the text does not shift as they fill.
	status := []core.Node{
		core.Text{Content: "正在读取 CI 数据", Style: core.Style{Color: gMuted, FontSize: 13}},
		core.Text{ContentFunc: func() string { return loadingDots(ui) }, Style: core.Style{Color: gMuted, FontSize: 13, Width: core.Pt(14)}},
	}
	if failed {
		status = []core.Node{
			core.Text{Content: "无法读取观测数据：" + state.err, Style: core.Style{Color: gRedSoft, FontSize: 13, TextAlign: core.TextAlignCenter}},
		}
	}
	children := []core.Node{
		loadingBuild(ui, failed),
		core.Text{Content: "CI 建造大作战", Role: core.RoleHeader, Style: core.Style{Color: gInk, FontSize: 24, FontWeight: core.FontWeight(800),
			LetterSpacing: 1.4, FontFamily: gGame, TextAlign: core.TextAlignCenter}},
		core.Text{Content: "GitHub Actions 实时工地", Style: core.Style{Color: gMuted, FontSize: 12, LetterSpacing: 0.96, TextAlign: core.TextAlignCenter}},
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter, Gap: 1,
			Wrap: core.Wrap, Margin: core.Edges{Top: 10}}, Children: status},
	}
	if failed {
		children = append(children, ui.keep("load-retry", core.View{TestID: "load-retry", Role: core.RoleButton, Label: "重试",
			OnPress: func(core.PressEvent) { ui.reload() },
			Style: core.Style{Margin: core.Edges{Top: 12}, Padding: core.Symmetric(7, 18), CornerRadius: 999, BorderWidth: 1,
				BorderColor: gBlue, Background: core.RGBA(0x4493F8, 0.14), Cursor: core.CursorPointer},
			Children: []core.Node{core.Text{Content: "重试", Style: core.Style{Color: gInk, FontSize: 13, FontWeight: core.FontWeight(600)}}}}))
	}
	return core.View{Style: core.Style{Position: core.Absolute, Top: core.Pt(0), Right: core.Pt(0), Bottom: core.Pt(0), Left: core.Pt(0),
		AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter, PointerEvents: core.PointerEventsNone}, Children: []core.Node{
		core.View{TestID: "load-card", Role: core.RoleStatus, Style: panel(16).Merge(core.Style{Background: gSurface, Padding: core.Symmetric(22, 30), MinWidth: core.Pt(280),
			MaxWidth: core.Pct(90), AlignItems: core.AlignCenter, Gap: 4, PointerEvents: core.PointerEventsOn}), Children: children},
	}}
}

func hiddenHUD(ui *gameUI) core.Node {
	return core.View{Style: core.Style{Position: core.Absolute, Top: core.Pt(16), Right: core.Pt(20), ZIndex: 2,
		Direction: core.Row, AlignItems: core.AlignCenter, Gap: 10, PointerEvents: core.PointerEventsNone},
		Children: []core.Node{
			core.Text{ContentFunc: func() string { return gameClockText(ui) },
				Style: core.Style{Color: core.RGBA(0x9198A1, 0.8), FontSize: 12, FontFamily: gGame}},
			ui.keep("show-hud", core.View{TestID: "show-hud", Role: core.RoleButton, Label: "显示界面", OnPress: func(core.PressEvent) { ui.toggleHUD() },
				Style: core.Style{Width: core.Pt(40), Height: core.Pt(40), CornerRadius: 20, BorderWidth: 1, BorderColor: gBorder,
					Background: core.RGBA(0x0D1117, 0.7), AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter,
					PointerEvents: core.PointerEventsOn},
				Children: []core.Node{eyeIcon(true, 16, gInk)}}),
		}}
}

func gameTop(cx *core.Scope, ui *gameUI, width core.Points) core.Node {
	return core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignStart, JustifyContent: core.JustifySpaceBetween,
		Gap: 12, Width: core.Pct(100), PointerEvents: core.PointerEventsNone},
		Children: []core.Node{
			live(func() core.Node { return orgCard(ui, gameData(ui)) }),
			live(func() core.Node { return gameTitleBlock(ui, gameData(ui), width) }),
			live(func() core.Node { return clockCard(cx, ui, gameData(ui), true) }),
		}}
}

func orgCard(ui *gameUI, game Game) core.Node {
	initials := game.Initials
	if initials == "" {
		initials = "GH"
	}
	if game.Level < 1 {
		game.Level = 1
	}
	xpPct, xpText := orgProgress(game.XP, game.Level)
	// The nsgo-dev org shows its bundled logo, which is also its GitHub avatar. Any other org shows its GitHub avatar over the initials tile. Once the picture has loaded the tile under it turns plain, because an avatar with a transparent background (everyapi-ai's) would otherwise show the initials and the green gradient through it; if it never loads (offline, blocked, an org without an avatar) the initials tile stays.
	var mark core.Node = core.Text{Content: initials, Style: core.Style{Color: gInk, FontSize: 22, FontWeight: core.FontWeight(800), FontFamily: gGame, LineHeight: 26}}
	var picture core.Node
	tile := core.Style{Width: core.Pt(58), Height: core.Pt(58), CornerRadius: 16,
		Gradients:  []core.Gradient{core.LinearGradient(160, gGreenD, gGreenDD)},
		AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter, Position: core.Relative,
		Shadows: []core.BoxShadow{{Inset: true, Spread: 1, Color: core.RGBA(0xF0F6FC, 0.15)}}}
	if strings.EqualFold(game.Org, "nsgo-dev") {
		mark = nsgoLogo(58)
		tile = core.Style{Width: core.Pt(58), Height: core.Pt(58), Position: core.Relative}
	} else if src := orgAvatarURL(game.Org); src != "" {
		if ui.avatarLoaded.Get() == src {
			mark = nil
			tile = core.Style{Width: core.Pt(58), Height: core.Pt(58), CornerRadius: 16, Background: gBg, Position: core.Relative,
				Shadows: []core.BoxShadow{{Inset: true, Spread: 1, Color: core.RGBA(0xF0F6FC, 0.15)}}}
		}
		// Its own clipping view, so the rounded corners do not also clip the level badge that hangs off the tile.
		picture = core.View{Style: core.Style{Position: core.Absolute, Left: core.Pt(0), Top: core.Pt(0), Width: core.Pt(58), Height: core.Pt(58), CornerRadius: 16, Overflow: core.Hidden},
			Children: []core.Node{core.Image{TestID: "org-avatar-image", ElementsHidden: true,
				Source: core.ImageSource{URI: src, Size: core.Size{Width: 58, Height: 58}},
				Style:  core.Style{Width: core.Pt(58), Height: core.Pt(58)},
				// Compared first: setting the same value again would rebuild the card, remount the picture and load it once more.
				OnLoad: func(core.Size) {
					if ui.avatarLoaded.Get() != src {
						ui.avatarLoaded.Set(src)
					}
				}}}}
	}
	avatar := core.View{TestID: "org-avatar", Style: tile,
		Children: []core.Node{
			mark,
			picture,
			core.View{Style: core.Style{Position: core.Absolute, Right: core.Pt(-6), Bottom: core.Pt(-6),
				MinWidth: core.Pt(22), Height: core.Pt(22), Padding: core.Symmetric(0, 5), CornerRadius: 999,
				Background: gYellow, BorderWidth: 2, BorderColor: gBg, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter},
				Children: []core.Node{core.Text{Content: fmt.Sprint(game.Level), Style: core.Style{Color: gBg, FontSize: 11, FontWeight: core.FontWeight(800), LineHeight: 13}}}},
		}}
	details := []core.Node{
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignBaseline, Gap: 10}, Children: []core.Node{
			core.Text{Content: game.Org, Style: core.Style{Color: gInk, FontSize: 20, FontWeight: core.FontWeightBold, FontFamily: gGame, LineHeight: 20}},
			core.Text{Content: fmt.Sprintf("LV %d · %s", game.Level, rankName(game.Level)),
				Style: core.Style{Color: gYellow, FontSize: 12, FontWeight: core.FontWeightSemibold, LineHeight: 16}},
		}},
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 10}, Children: []core.Node{
			core.View{Style: core.Style{FlexGrow: 1, Height: core.Pt(8), CornerRadius: 999, Background: gTrack, Overflow: core.Hidden},
				Children: []core.Node{core.View{Style: core.Style{Height: core.Pct(100), Width: core.Pct(float32(xpPct * 100)),
					CornerRadius: 999, Gradients: []core.Gradient{core.LinearGradient(90, gGreenD, gGreen)}}}}},
			core.Text{Content: xpText + " XP", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
		}},
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8}, Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, Padding: core.Edges{Top: 2, Right: 9, Bottom: 2, Left: 5},
				CornerRadius: 999, Background: core.RGBA(0xE3B341, 0.12)}, Children: []core.Node{
				coin(14),
				core.Text{Content: fmt.Sprint(game.Coins), Style: core.Style{Color: gYellow, FontSize: 13, FontWeight: core.FontWeightSemibold, LineHeight: 17}},
			}},
			core.View{Style: core.Style{Position: core.Relative}, Children: []core.Node{
				core.View{Style: core.Style{Position: core.Absolute, Top: core.Pt(-2), Right: core.Pt(-2), Bottom: core.Pt(-2), Left: core.Pt(-2),
					CornerRadius: 999, Background: core.RGBA(0xE3B341, 0.18), Animation: ui.hotIf(game.Combo >= 10)}},
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 5, Padding: core.Symmetric(2, 9),
					CornerRadius: 999, Background: comboBackground(game.Combo)}, Children: []core.Node{
					flameIcon(12, comboColor(game.Combo)),
					core.Text{Content: fmt.Sprintf("连击 ×%d", game.Combo), Style: core.Style{Color: comboColor(game.Combo), FontSize: 13, FontWeight: core.FontWeightSemibold, LineHeight: 17}},
				}},
			}},
		}},
	}
	return core.View{TestID: "org-card", Style: panel(14).Merge(core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 14,
		Padding: core.Edges{Top: 12, Right: 18, Bottom: 12, Left: 12}, PointerEvents: core.PointerEventsOn}),
		Children: []core.Node{avatar, core.View{Style: core.Style{Direction: core.Column, Gap: 7, MinWidth: core.Pt(214)}, Children: details}}}
}

func gameTitleBlock(ui *gameUI, game Game, width core.Points) core.Node {
	children := []core.Node{
		core.View{Style: core.Style{Direction: core.Column, AlignItems: core.AlignCenter, Gap: 2}, Children: []core.Node{
			core.Text{Content: "CI 建造大作战", Style: core.Style{Color: gInk, FontSize: 30, FontWeight: core.FontWeight(800),
				LetterSpacing: 1.8, LineHeight: 33, FontFamily: gGame, TextAlign: core.TextAlignCenter,
				TextShadowColor: core.RGBA(0x010409, 0.9), TextShadowOffset: core.Point{Y: 2}, TextShadowRadius: 16}},
			core.Text{Content: "GitHub Actions · " + game.Org, Style: core.Style{Color: gMuted, FontSize: 12, LetterSpacing: 0.96,
				LineHeight: 14, TextAlign: core.TextAlignCenter, TextShadowColor: core.RGBA(0x010409, 0.9),
				TextShadowOffset: core.Point{Y: 1}, TextShadowRadius: 8}},
		}},
	}
	if game.Boss != nil {
		children = append(children, core.Show{
			When: func() bool { return ui.boss.Get() },
			Then: func(cx *core.Scope) core.Node { return bossBanner(ui, game) },
			Else: func(cx *core.Scope) core.Node { return bossPill(ui, game) },
		})
	} else if game.PeaceSince != nil {
		children = append(children, core.View{Style: core.Style{Direction: core.Row, Wrap: core.Wrap, JustifyContent: core.JustifyCenter,
			AlignItems: core.AlignCenter, RowGap: 4, ColumnGap: 8, MaxWidth: core.Pct(100), Padding: core.Symmetric(5, 14),
			Background: core.RGBA(0x0D1117, 0.85), BorderWidth: 1, BorderColor: core.RGBA(0x2EA043, 0.6), CornerRadius: 999,
			PointerEvents: core.PointerEventsOn}, Children: []core.Node{
			checkCircle(13, gGreen),
			core.Text{Content: "和平时期", Style: core.Style{Color: gGreen, FontSize: 13, FontWeight: core.FontWeightBold, LineHeight: 18}},
			core.Text{ContentFunc: func() string {
				return "所有仓库的默认分支都是绿的 · 已持续 " + peaceText(game, ui.liveNow())
			},
				Style: core.Style{Color: gGreen, FontSize: 13, LineHeight: 18}},
		}})
	}
	return core.View{TestID: "game-title", Style: core.Style{FlexGrow: 1, FlexBasis: core.Pt(0), MinWidth: core.Pt(0), Direction: core.Column,
		AlignItems: core.AlignCenter, Gap: 10, TextAlign: core.TextAlignCenter}, Children: children}
}

// bossBanner is the expanded boss alert. Pressing it folds it into a pill. Its hit points follow the fix run's live progress every second.
func bossBanner(ui *gameUI, game Game) core.Node {
	boss := game.Boss
	location := fmt.Sprintf("盘踞在 %s / %s", boss.Repo, boss.Workflow)
	if boss.Branch != "" {
		location += " · " + boss.Branch
	}
	state := func() (int, string, float64) { return bossState(game, ui.liveNow()) }
	return ui.keep("boss-banner", core.View{TestID: "boss-banner", Role: core.RoleButton, Hint: "收起 BOSS 信息",
		LabelFunc: func() string {
			hp, hint, _ := state()
			return fmt.Sprintf("BOSS %s，HP %d，%s，%s", boss.Name, hp, location, hint)
		},
		OnPress: func(core.PressEvent) { ui.toggleBoss() },
		Style: core.Style{Width: core.Pct(100), MaxWidth: core.Pt(380), Direction: core.Column, Gap: 7,
			Padding: core.Edges{Top: 10, Right: 14, Bottom: 11, Left: 14}, CornerRadius: 14,
			Gradients:   []core.Gradient{core.LinearGradient(180, core.RGBA(0x400E0E, 0.95), core.RGBA(0x240A0A, 0.95))},
			BorderWidth: 1, BorderColor: core.RGBA(0xF85149, 0.7), PointerEvents: core.PointerEventsOn,
			Shadows: []core.BoxShadow{{Offset: core.Point{Y: 10}, Blur: 30, Color: core.RGBA(0x010409, 0.55)},
				{Blur: 30, Color: core.RGBA(0xF85149, 0.18)}}},
		Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter, Gap: 12}, Children: []core.Node{
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8}, Children: []core.Node{
					core.View{Style: core.Style{Padding: core.Edges{Top: 1, Right: 7, Bottom: 1, Left: 7}, CornerRadius: 6, Background: gRed},
						Children: []core.Node{core.Text{Content: "BOSS", Style: core.Style{Color: gBg, FontSize: 11, FontWeight: core.FontWeight(800), LetterSpacing: 0.88, LineHeight: 15}}}},
					core.Text{Content: boss.Name, Style: core.Style{Color: gRedPale, FontSize: 16, FontWeight: core.FontWeightBold, LineHeight: 20}},
				}},
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6}, Children: []core.Node{
					core.Text{ContentFunc: func() string { hp, _, _ := state(); return fmt.Sprintf("HP %d", hp) },
						Style: core.Style{Color: gRedPale, FontSize: 13, FontWeight: core.FontWeightBold, LineHeight: 17}},
					chevron("up", 12, gRedPale),
				}},
			}},
			liveGradientBar(func() float64 { _, _, fraction := state(); return fraction }, 10, gRed, gRedSoft, core.RGB(0x3D1D1D)),
			core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, Gap: 10}, Children: []core.Node{
				core.Text{Content: location, MaxLines: 1, EllipsizeMode: core.EllipsizeTail,
					Style: core.Style{Color: gRedPale, FontSize: 12, LineHeight: 16, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)}},
				core.Text{ContentFunc: func() string { _, hint, _ := state(); return hint }, MaxLines: 1,
					Style: core.Style{Color: gRedPale, FontSize: 12, LineHeight: 16, FlexShrink: core.Shrink(0)}},
			}},
		}})
}

// bossPill is the folded boss alert. Pressing it restores the banner.
func bossPill(ui *gameUI, game Game) core.Node {
	boss := game.Boss
	hp := func() int { hp, _, _ := bossState(game, ui.liveNow()); return hp }
	return ui.keep("boss-pill", core.View{TestID: "boss-pill", Role: core.RoleButton, Hint: "展开 BOSS 信息",
		LabelFunc: func() string { return fmt.Sprintf("BOSS %s，HP %d", boss.Name, hp()) },
		OnPress:   func(core.PressEvent) { ui.toggleBoss() },
		Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, Padding: core.Symmetric(5, 12),
			Background: core.RGBA(0x0D1117, 0.85), BorderWidth: 1, BorderColor: core.RGBA(0xF85149, 0.6), CornerRadius: 999,
			PointerEvents: core.PointerEventsOn}, Children: []core.Node{
			core.View{Style: core.Style{Padding: core.Symmetric(1, 7), CornerRadius: 6, Background: gRed},
				Children: []core.Node{core.Text{Content: "BOSS", Style: core.Style{Color: gBg, FontSize: 11, FontWeight: core.FontWeight(800), LetterSpacing: 0.88, LineHeight: 15}}}},
			core.Text{Content: boss.Name, Style: core.Style{Color: gRedPale, FontSize: 13, FontWeight: core.FontWeightBold, LineHeight: 18}},
			core.Text{ContentFunc: func() string { return fmt.Sprintf("HP %d", hp()) }, Style: core.Style{Color: gRedPale, FontSize: 12, LineHeight: 17}},
			chevron("down", 12, gRedPale),
		}})
}

func clockCard(cx *core.Scope, ui *gameUI, game Game, showLinks bool) core.Node {
	children := []core.Node{
		core.Text{ContentFunc: func() string { return gameClockText(ui) },
			Style: core.Style{Color: gInk, FontSize: 26, FontWeight: core.FontWeight(600), FontVariant: core.FontTabularNums, LineHeight: 26}},
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6}, Children: []core.Node{
			core.View{Style: core.Style{Width: core.Pt(7), Height: core.Pt(7), CornerRadius: 4, Background: gGreen, Animation: ui.pulse()}},
			core.Text{Content: "JST · 实时数据", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 17}},
		}},
	}
	if showLinks {
		children = append(children, core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8,
			Width: core.Pct(100), JustifyContent: core.JustifyEnd}, Children: []core.Node{
			ui.keepText("org-link", core.Text{TestID: "org-link", Content: "在 GitHub 打开 " + game.Org, Role: core.RoleLink, MaxLines: 1, EllipsizeMode: core.EllipsizeTail,
				Style: core.Style{Color: gBlue, FontSize: 11, LineHeight: 16, TextDecoration: core.TextDecorationUnderline,
					FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)},
				OnPress: func(core.PressEvent) {
					if game.Org != "" {
						cx.OpenURL("https://github.com/"+game.Org, nil)
					}
				}}, core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)}),
			ui.keep("hide-hud", core.View{TestID: "hide-hud", Role: core.RoleButton, Label: "隐藏界面，只看场景",
				OnPress: func(core.PressEvent) { ui.toggleHUD() },
				Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 5, Height: core.Pt(26), FlexShrink: core.Shrink(0),
					Padding: core.Symmetric(0, 9), BorderWidth: 1, BorderColor: gBorder, CornerRadius: 999},
				Children: []core.Node{
					eyeIcon(false, 14, gMuted),
					core.Text{Content: "隐藏界面", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
				}}),
		}})
	}
	return core.View{TestID: "clock-card", Style: panel(14).Merge(core.Style{Width: core.Pt(268), MinHeight: core.Pt(107),
		Direction: core.Column, AlignItems: core.AlignEnd, Gap: 6,
		Padding: core.Edges{Top: 12, Right: 16, Bottom: 12, Left: 16}, PointerEvents: core.PointerEventsOn}), Children: children}
}

func gameMid(cx *core.Scope, ui *gameUI, width core.Points) core.Node {
	children := []core.Node{
		core.Show{When: func() bool { return ui.left.Get() },
			Then: func(cx *core.Scope) core.Node { return repoPanel(ui, width) },
			Else: func(cx *core.Scope) core.Node { return live(func() core.Node { return collapsedLeft(ui) }) }},
		coreCenter(cx, ui, width, core.Pt(0)),
		core.Show{When: func() bool { return ui.right.Get() },
			Then: func(cx *core.Scope) core.Node { return eventPanel(ui, width) },
			Else: func(cx *core.Scope) core.Node { return live(func() core.Node { return collapsedRight(ui) }) }},
	}
	// The city fits itself below the top bar, whose height changes as the boss banner opens and folds.
	return core.View{Style: core.Style{FlexGrow: 1, MinHeight: core.Pt(0), Direction: core.Row,
		AlignItems: core.AlignStretch, Gap: 14, PointerEvents: core.PointerEventsNone},
		OnLayout: func(b core.Bounds) { ui.midTop.Set(float32(b.Origin.Y)) }, Children: children}
}

func repoPanel(ui *gameUI, width core.Points) core.Node {
	basis, minWidth := core.Points(302), core.Points(252)
	if width <= 1180 {
		basis, minWidth = 252, 212
	}
	style := panel(14).Merge(core.Style{FlexBasis: core.Pt(basis), FlexGrow: 0, FlexShrink: core.Shrink(0), MinWidth: core.Pt(minWidth),
		MaxHeight: core.Pct(100), AlignSelf: core.AlignStart, Direction: core.Column, Overflow: core.Hidden,
		PointerEvents: core.PointerEventsOn})
	mobile := width <= 900
	if mobile {
		style = panel(14).Merge(core.Style{Width: core.Pct(100), Direction: core.Column, Overflow: core.Hidden,
			PointerEvents: core.PointerEventsOn})
	}
	rows := core.Each(func() []GameRepo { return visibleRepos(gameData(ui).Repos) }, func(repo GameRepo) string { return repo.ID },
		func(cx *core.Scope, repo func() GameRepo, index func() int) core.Node {
			return live(func() core.Node { return repoRow(ui, repo()) })
		})
	body := core.Node(core.View{Children: []core.Node{rows}})
	if !mobile {
		body = uikit.ScrollView{Style: core.Style{FlexGrow: 1, MinHeight: core.Pt(0)}, ContentStyle: core.Style{Width: core.Pct(100)}, Children: []core.Node{rows}}
	}
	return core.View{TestID: "repo-panel", Style: style, Children: []core.Node{
		core.View{TestID: "repo-header", Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter,
			Padding: core.Symmetric(10, 14), Borders: core.Edges{Bottom: 1}, BorderColor: gLine}, Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignBaseline, Gap: 6}, Children: []core.Node{
				core.Text{Content: "工地", Style: core.Style{Color: gInk, FontSize: 15, FontWeight: core.FontWeightBold, LineHeight: 20}},
				core.Text{ContentFunc: func() string { return fmt.Sprintf("· %d", len(gameData(ui).Repos)) }, Style: core.Style{Color: gMuted, FontSize: 15, FontWeight: core.FontWeight(500), LineHeight: 20}},
			}},
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8}, Children: collapsible(mobile,
				core.Text{Content: "血条 = 最近 14 次", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
				headerButton(ui, "collapse-left", "收起工地列表", "left", ui.toggleLeft))},
		}},
		body,
		core.Text{Content: "点列表或场景里的工地看详情 · ×N = 连续成功", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 18,
			Padding: core.Symmetric(9, 14), BorderColors: core.EdgeColors{Top: gLine}, BorderWidth: 0}},
	}}
}

func repoRow(ui *gameUI, repo GameRepo) core.Node {
	status := repo.Status
	color := repoStatusColor(status)
	accent := hexColor(repo.Accent)
	label := fmt.Sprintf("工地 %s，LV%d，%s", repo.Name, repo.Level, repoStatusText(status))
	if repo.Boss {
		label += "，BOSS"
	}
	label += fmt.Sprintf("，连续成功 ×%d", repo.Streak)
	return ui.keep("repo-"+repo.ID, core.View{TestID: "repo-" + repo.Name, Role: core.RoleButton, Label: label,
		Selected: func() bool { return ui.selected.Get() == repo.ID },
		OnPress: func(core.PressEvent) {
			if ui.selected.Get() == repo.ID {
				ui.selected.Set("")
				return
			}
			ui.selected.Set(repo.ID)
		},
		StyleFunc: func() core.Style {
			s := core.Style{Direction: core.Column, Gap: 7, Width: core.Pct(100),
				Padding: core.Edges{Top: 9, Right: 14, Bottom: 9, Left: 12},
				Borders: core.Edges{Left: 3, Bottom: 1}, BorderColors: core.EdgeColors{Left: accent, Bottom: gLine}}
			if ui.selected.Get() == repo.ID {
				s.Background = gSurface
			}
			return s
		},
		Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter, Gap: 8, Width: core.Pct(100)}, Children: []core.Node{
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, MinWidth: core.Pt(0), FlexShrink: core.Shrink(1)}, Children: []core.Node{
					repoStatusIcon(status, 14, color, ui),
					core.Text{Content: repo.Name, MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gInk, FontSize: 14, FontWeight: core.FontWeightSemibold, LineHeight: 17, FlexShrink: core.Shrink(1)}},
					core.View{Style: core.Style{Padding: core.Symmetric(0, 6), CornerRadius: 6, Background: core.RGBA(0xE3B341, 0.14)},
						Children: []core.Node{core.Text{Content: fmt.Sprintf("LV%d", repo.Level), Style: core.Style{Color: gYellow, FontSize: 11, FontWeight: core.FontWeightBold, LineHeight: 17}}}},
					core.Show{When: func() bool { return repo.Boss }, Then: func(cx *core.Scope) core.Node {
						return core.View{Style: core.Style{Padding: core.Symmetric(0, 6), CornerRadius: 6, Background: core.RGBA(0xF85149, 0.16)},
							Children: []core.Node{core.Text{Content: "BOSS", Style: core.Style{Color: gRedSoft, FontSize: 11, FontWeight: core.FontWeightBold, LineHeight: 17}}}}
					}},
				}},
				core.Text{Content: fmt.Sprintf("×%d", repo.Streak), Style: core.Style{Color: streakColor(repo.Streak), FontSize: 12, FontWeight: core.FontWeightSemibold, LineHeight: 17}},
			}},
			healthBar(repo.History),
		}})
}

func repoStatusIcon(status string, size core.Points, color core.Color, ui *gameUI) core.Node {
	switch status {
	case "success":
		return checkCircle(size, gGreen)
	case "failure":
		return crossCircle(size, gRed)
	case "running":
		return core.View{Style: core.Style{Animation: ui.spin()}, Children: []core.Node{spinner(size, core.RGBA(0xD29922, 0.35), gAmber, 2)}}
	}
	return openRing(size, gDim, 1.5)
}

func healthBar(history []string) core.Node {
	segments := make([]core.Node, 0, 14)
	start := len(history) - 14
	if start < 0 {
		start = 0
	}
	recent := history[start:]
	for i := 0; i < 14; i++ {
		c := gTrack
		if i < len(recent) {
			switch recent[i] {
			case "success":
				c = gGreen
			case "failure":
				c = gRed
			default:
				c = gDim
			}
		}
		segments = append(segments, core.View{Style: core.Style{FlexGrow: 1, Height: core.Pt(5), CornerRadius: 3, Background: c}})
	}
	return core.View{Style: core.Style{Direction: core.Row, Gap: 2, Width: core.Pct(100)}, Children: segments}
}

// collapsible returns a panel header's trailing nodes with its collapse button, which narrow layouts leave out: they stack the panels in one scrolling column and never fold them.
func collapsible(mobile bool, content, button core.Node) []core.Node {
	if mobile {
		return []core.Node{content}
	}
	return []core.Node{content, button}
}

func headerButton(ui *gameUI, testID, label, direction string, action func()) core.Node {
	if direction == "" {
		direction = "left"
	}
	return ui.keep(testID, core.View{TestID: testID, Role: core.RoleButton, Label: label, OnPress: func(core.PressEvent) { action() },
		Style: core.Style{Width: core.Pt(28), Height: core.Pt(28), FlexShrink: core.Shrink(0), BorderWidth: 1, BorderColor: gBorder,
			CornerRadius: 8, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter}, Children: []core.Node{chevron(direction, 14, gMuted)}})
}

func collapsedLeft(ui *gameUI) core.Node {
	game := gameData(ui)
	dots := make([]core.Node, 0, len(game.Repos))
	failing, running := 0, 0
	for _, repo := range visibleRepos(game.Repos) {
		switch repo.Status {
		case "failure":
			failing++
		case "running":
			running++
		}
		ring := core.RGBA(0x6E7681, 0.25)
		if game.Boss != nil && matchesBoss(game.Boss, repo) {
			ring = core.RGBA(0xF85149, 0.55)
		}
		dots = append(dots, core.View{Style: core.Style{Width: core.Pt(10), Height: core.Pt(10), CornerRadius: 5,
			Background: repoStatusColor(repo.Status), Shadows: []core.BoxShadow{core.Ring(2, ring)}}})
	}
	// The label replaces the dots for assistive technology, so it carries what they show.
	label := fmt.Sprintf("工地 %d 个，失败 %d，施工中 %d", len(dots), failing, running)
	if game.Boss != nil {
		label += "，BOSS 在 " + game.Boss.Repo
	}
	return ui.keep("expand-left", core.View{TestID: "expand-left", Role: core.RoleButton, Label: label, Hint: "展开工地列表", OnPress: func(core.PressEvent) { ui.toggleLeft() },
		Style: panel(14).Merge(core.Style{Width: core.Pt(46), FlexShrink: core.Shrink(0), AlignSelf: core.AlignStart,
			Direction: core.Column, AlignItems: core.AlignCenter, Gap: 10, Padding: core.Edges{Top: 12, Right: 0, Bottom: 14, Left: 0},
			PointerEvents: core.PointerEventsOn}),
		Children: append([]core.Node{
			chevron("right", 14, gInk),
			core.Text{Content: "工\n地", Style: core.Style{Color: gInk, FontSize: 13, FontWeight: core.FontWeightBold, LineHeight: 20,
				LetterSpacing: 4, TextAlign: core.TextAlignCenter}},
		}, dots...)})
}

func collapsedRight(ui *gameUI) core.Node {
	game := gameData(ui)
	return ui.keep("expand-right", core.View{TestID: "expand-right", Role: core.RoleButton, Label: fmt.Sprintf("任务日志，施工中 %d", game.Running), Hint: "展开任务日志",
		OnPress: func(core.PressEvent) { ui.toggleRight() },
		Style: panel(14).Merge(core.Style{Width: core.Pt(46), FlexShrink: core.Shrink(0), AlignSelf: core.AlignStart,
			Direction: core.Column, AlignItems: core.AlignCenter, Gap: 10, Padding: core.Edges{Top: 12, Right: 0, Bottom: 14, Left: 0},
			PointerEvents: core.PointerEventsOn}),
		Children: []core.Node{
			chevron("left", 14, gInk),
			core.Text{Content: "任\n务\n日\n志", Style: core.Style{Color: gInk, FontSize: 13, FontWeight: core.FontWeightBold, LineHeight: 20,
				LetterSpacing: 4, TextAlign: core.TextAlignCenter}},
			core.View{Style: core.Style{Width: core.Pt(7), Height: core.Pt(7), CornerRadius: 4, Background: gGreen, Animation: ui.pulse()}},
			core.View{Style: core.Style{MinWidth: core.Pt(24), Height: core.Pt(24), Padding: core.Symmetric(0, 6), CornerRadius: 999,
				Background: core.RGBA(0xD29922, 0.18), AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter},
				Children: []core.Node{core.Text{Content: fmt.Sprint(game.Running), Style: core.Style{Color: gYellow, FontSize: 12, FontWeight: core.FontWeightBold, LineHeight: 16}}}},
		}})
}

func coreCenter(cx *core.Scope, ui *gameUI, width core.Points, minHeight core.Length) core.Node {
	style := core.Style{FlexGrow: 1, FlexBasis: core.Pt(0), MinWidth: core.Pt(0), MinHeight: core.Pt(0),
		AlignSelf: core.AlignStretch, Direction: core.Column, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter, Gap: 12}
	mobile := minHeight != core.Pt(0)
	if mobile {
		style.Position = core.Relative
		style.MinHeight = minHeight
	}
	// The card is built again only when another site is selected; a refresh rebuilds its content inside.
	focus := core.Dynamic(func(cx *core.Scope) core.Node {
		id := ui.selected.Get()
		if id == "" {
			return core.View{}
		}
		return core.Show{When: func() bool { return findRepo(gameData(ui).Repos, id) != nil },
			Then: func(cx *core.Scope) core.Node { return focusCard(cx, ui, id, width) }}
	})
	children := []core.Node{}
	if mobile {
		children = append(children, cityStage(ui, true))
	}
	return core.View{Style: style, Children: append(children,
		core.View{Style: core.Style{FlexShrink: core.Shrink(0), MinHeight: core.Pt(70), Width: core.Pct(100), JustifyContent: core.JustifyCenter, AlignItems: core.AlignCenter,
			PointerEvents: core.PointerEventsNone}, Children: []core.Node{toastView(ui)}},
		core.View{Style: core.Style{FlexGrow: 0, FlexShrink: core.Shrink(1), MinHeight: core.Pt(0), Direction: core.Column,
			JustifyContent: core.JustifyEnd, AlignItems: core.AlignCenter, Gap: 10, Width: core.Pct(100)}, Children: []core.Node{
			focus,
			legendPill(width),
		}},
	)}
}

// toastView is the status region toasts appear in. The region stays in place while its content comes and goes, so screen readers announce each toast.
func toastView(ui *gameUI) core.Node {
	return core.View{TestID: "toast-region", Role: core.RoleStatus, Style: core.Style{Width: core.Pct(100), AlignItems: core.AlignCenter},
		Children: []core.Node{core.Dynamic(func(*core.Scope) core.Node {
			_ = ui.toastRev.Get()
			return toastCard(ui)
		})}}
}

func toastCard(ui *gameUI) core.Node {
	item := ui.toasts.current
	if item == nil {
		return core.View{}
	}
	glow := core.RGBA(0x3FB950, 0.18)
	if item.glow != 0 {
		glow = item.glow
	}
	return core.View{TestID: "toast", Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 14, MaxWidth: core.Pct(100),
		Padding: core.Edges{Top: 10, Right: 22, Bottom: 10, Left: 10}, Background: core.RGBA(0x0D1117, 0.95), BorderWidth: 1,
		BorderColor: item.color, CornerRadius: 999, PointerEvents: core.PointerEventsOn, Animation: ui.pop(),
		Shadows: []core.BoxShadow{{Offset: core.Point{Y: 10}, Blur: 30, Color: core.RGBA(0x010409, 0.55)}, {Blur: 24, Color: glow}}},
		Children: []core.Node{
			core.View{Style: core.Style{Width: core.Pt(46), Height: core.Pt(46), CornerRadius: 23, Background: glow, BorderWidth: 2,
				BorderColor: item.color, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter},
				Children: []core.Node{trophyIcon(22, item.color)}},
			core.View{Style: core.Style{Direction: core.Column, Gap: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)}, Children: []core.Node{
				core.Text{Content: item.kicker, MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: item.color, FontSize: 11, FontWeight: core.FontWeightBold, LetterSpacing: 1.1, LineHeight: 15}},
				core.Text{Content: item.title, MaxLines: 2, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gInk, FontSize: 19, FontWeight: core.FontWeightBold, LineHeight: 23}},
				core.Text{Content: item.sub, MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
			}},
		}}
}

func legendPill(width core.Points) core.Node {
	swatches := core.View{Style: core.Style{Direction: core.Row, Gap: 2}, Children: []core.Node{
		core.View{Style: core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: 2, Background: gGreenDD}},
		core.View{Style: core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: 2, Background: core.RGB(0x26A641)}},
		core.View{Style: core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: 2, Background: core.RGB(0x39D353)}},
	}}
	items := []core.Node{
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6}, Children: []core.Node{swatches,
			core.Text{Content: "地面 = 近 7 天热力图", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}}}},
		core.Text{Content: "楼层 = 等级", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
		core.Text{Content: "工人 + 吊车 = 运行中", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
		core.Text{Content: "着火 = 失败", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
		core.Text{Content: "BUG = 默认分支红了", Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
	}
	return core.View{Style: core.Style{Direction: core.Row, Wrap: core.Wrap, JustifyContent: core.JustifyCenter, AlignItems: core.AlignCenter,
		RowGap: 6, ColumnGap: 16, Padding: core.Symmetric(6, 14), Background: core.RGBA(0x0D1117, 0.78), BorderWidth: 1,
		BorderColor: gLine, CornerRadius: 999, PointerEvents: core.PointerEventsOn}, Children: items}
}

// focusCard is the detail card of the selected site. Its content follows the snapshot inside a scroll view that keeps its offset.
func focusCard(cx *core.Scope, ui *gameUI, id string, width core.Points) core.Node {
	accent := gBorder
	if repo := findRepo(gameData(ui).Repos, id); repo != nil {
		accent = hexColor(repo.Accent)
	}
	body := core.Dynamic(func(cx *core.Scope) core.Node {
		game := gameData(ui)
		repo := findRepo(game.Repos, id)
		if repo == nil {
			return core.View{}
		}
		return focusBody(cx, ui, *repo, game, width)
	})
	return core.View{TestID: "focus-card", Style: panel(14).Merge(core.Style{Width: core.Pt(540), MaxWidth: core.Pct(100), FlexShrink: core.Shrink(1),
		MaxHeight: core.Pct(100), Padding: core.Edges{Top: 14, Right: 16, Bottom: 14, Left: 16}, Borders: core.Edges{Top: 3},
		BorderColors: core.EdgeColors{Top: accent}, PointerEvents: core.PointerEventsOn, Animation: ui.rise()}),
		Children: []core.Node{uikit.ScrollView{Style: core.Style{FlexGrow: 1, MinHeight: core.Pt(0)},
			ContentStyle: core.Style{Width: core.Pct(100)}, Children: []core.Node{body}}}}
}

func focusBody(cx *core.Scope, ui *gameUI, repo GameRepo, game Game, width core.Points) core.Node {
	status := repo.Status
	statusColor := repoStatusColor(status)
	children := []core.Node{
		core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter, Gap: 10}, Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, MinWidth: core.Pt(0), FlexShrink: core.Shrink(1)}, Children: []core.Node{
				core.Text{Content: "工地", Style: core.Style{Color: gMuted, FontSize: 12, FontWeight: core.FontWeightSemibold, LineHeight: 16}},
				core.Text{Content: repo.Name, MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gInk, FontSize: 19, FontWeight: core.FontWeightBold, LineHeight: 23, FlexShrink: core.Shrink(1)}},
				core.View{Style: core.Style{Padding: core.Symmetric(0, 7), CornerRadius: 6, Background: core.RGBA(0xE3B341, 0.14)},
					Children: []core.Node{core.Text{Content: fmt.Sprintf("LV%d", repo.Level), Style: core.Style{Color: gYellow, FontSize: 12, FontWeight: core.FontWeightBold, LineHeight: 19}}}},
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 5}, Children: []core.Node{
					core.View{Style: core.Style{Width: core.Pt(7), Height: core.Pt(7), CornerRadius: 4, Background: statusColor}},
					core.Text{Content: repoStatusText(status), Style: core.Style{Color: statusColor, FontSize: 12, LineHeight: 16}},
				}},
			}},
			ui.keep("close-focus", core.View{TestID: "close-focus", Role: core.RoleButton, Label: "关闭工地详情，回到全景", OnPress: func(core.PressEvent) {
				// The card goes with the button, so the focus goes back to the site's row, or to the strip that unfolds the list while the row is folded away.
				ui.returnFocus("close-focus", "repo-"+repo.ID, "expand-left")
				ui.selected.Set("")
			},
				Style: core.Style{Width: core.Pt(32), Height: core.Pt(32), FlexShrink: core.Shrink(0), BorderWidth: 1, BorderColor: gBorder,
					CornerRadius: 8, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter},
				Children: []core.Node{closeIcon(14, gMuted)}}),
		}},
	}
	if repo.Boss && game.Boss != nil {
		children = append(children, core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8,
			Padding: core.Symmetric(7, 10), CornerRadius: 10, Background: core.RGBA(0xF85149, 0.12),
			BorderWidth: 1, BorderColor: core.RGBA(0xF85149, 0.45), PointerEvents: core.PointerEventsOn},
			Children: []core.Node{
				core.View{Style: core.Style{Padding: core.Symmetric(0, 6), CornerRadius: 5, Background: gRed},
					Children: []core.Node{core.Text{Content: "BOSS", Style: core.Style{Color: gBg, FontSize: 10, FontWeight: core.FontWeight(800), LineHeight: 14}}}},
				core.Text{ContentFunc: func() string {
					hp, hint, _ := bossState(game, ui.liveNow())
					return fmt.Sprintf("%s 盘踞在这里 · HP %d · %s", game.Boss.Name, hp, hint)
				},
					Style: core.Style{Color: gRedPale, FontSize: 12, LineHeight: 16}},
			}})
	}
	children = append(children, focusStats(repo, width))
	next, fraction := nextLevelText(repo)
	children = append(children, core.View{Style: core.Style{Direction: core.Column, Gap: 5}, Children: []core.Node{
		core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween}, Children: []core.Node{
			core.Text{Content: next, Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 17}},
			core.Text{Content: fmt.Sprintf("累计成功 %d 次", repo.OKTotal), Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 17}},
		}},
		gradientBar(fraction, 7, core.RGB(0x9E6A03), gYellow, gTrack),
	}})

	flows := make([]core.Node, 0, len(repo.Workflows))
	for _, flow := range repo.Workflows {
		color := repoStatusColor(flow.State)
		// The API reports cancelled, skipped and other conclusions as "other".
		state := func() string {
			switch flow.State {
			case "success":
				return "通过"
			case "running":
				if progress := workflowProgress(game, repo, flow, ui.liveNow()); progress >= 0 {
					return percentText(progress)
				}
				return "运行中"
			case "failure":
				return "失败"
			}
			return "其他"
		}
		duration := fmtDur(flow.DurationSec)
		flows = append(flows, core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, MinHeight: core.Pt(24)}, Children: []core.Node{
			core.View{Style: core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: 4, Background: color}},
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 4, FlexGrow: 1, MinWidth: core.Pt(0)}, Children: []core.Node{
				core.Text{Content: flow.Name, MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gInk, FontSize: 13, LineHeight: 18, FlexShrink: core.Shrink(1)}},
				core.Text{ContentFunc: state, Style: core.Style{Color: color, FontSize: 12, LineHeight: 16}},
			}},
			core.Text{Content: duration, Style: core.Style{Color: gMuted, FontSize: 12, FontVariant: core.FontTabularNums, LineHeight: 16}},
		}})
	}
	logs := make([]core.Node, 0, len(repo.Recent))
	for _, event := range repo.Recent {
		if len(logs) >= 4 {
			break
		}
		color := eventColor(event.Kind)
		result := func() string {
			switch event.Kind {
			case "start":
				if progress := liveProgress(game, event, ui.liveNow()); progress >= 0 {
					return percentText(progress)
				}
				return "运行中"
			case "success":
				return fmt.Sprintf("+%d XP", event.XP)
			}
			return "失败"
		}
		logs = append(logs, core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, MinHeight: core.Pt(24)}, Children: []core.Node{
			core.View{Style: core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: 4, Background: color}},
			core.Text{MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16,
				FlexGrow: 1, MinWidth: core.Pt(0)}, Spans: []core.Span{
				{Content: fmt.Sprintf("%s #%d", event.Workflow, event.RunNumber), Style: core.Style{Color: gInk, FontWeight: core.FontWeightSemibold}},
				{Content: " " + event.Branch, Style: core.Style{Color: gBlue, FontFamily: gMono}},
				{Content: " " + event.Title},
			}},
			core.Text{ContentFunc: result, Style: core.Style{Color: color, FontSize: 12, FontWeight: core.FontWeightSemibold, FontVariant: core.FontTabularNums, LineHeight: 16}},
		}})
	}
	children = append(children, core.View{Style: core.Style{Direction: core.Row, Wrap: core.Wrap, ColumnGap: 18, RowGap: 12}, Children: []core.Node{
		core.View{Style: core.Style{FlexBasis: core.Pt(180), FlexGrow: 1, MinWidth: core.Pt(0), Direction: core.Column, Gap: 4}, Children: append([]core.Node{
			core.Text{Content: "流水线", Style: core.Style{Color: gMuted, FontSize: 12, FontWeight: core.FontWeightSemibold, LineHeight: 17}}}, flows...)},
		core.View{Style: core.Style{FlexBasis: core.Pt(260), FlexGrow: 2, MinWidth: core.Pt(0), Direction: core.Column, Gap: 4}, Children: append([]core.Node{
			core.Text{Content: "最近施工记录", Style: core.Style{Color: gMuted, FontSize: 12, FontWeight: core.FontWeightSemibold, LineHeight: 17}}}, logs...)},
	}})
	children = append(children, ui.keepText("actions-link", core.Text{TestID: "actions-link", Content: "在 GitHub 查看 " + repo.Name + " 的 Actions", Role: core.RoleLink, Style: core.Style{Color: gBlue, FontSize: 12, LineHeight: 17},
		OnPress: func(core.PressEvent) { cx.OpenURL("https://github.com/"+repo.FullName+"/actions", nil) }}, core.Style{}))

	return core.View{Style: core.Style{Direction: core.Column, Gap: 12, Width: core.Pct(100)}, Children: children}
}

func focusStats(repo GameRepo, width core.Points) core.Node {
	rate, rateTint := repoRate(repo)
	stats := []core.Node{
		statBox("近 14 次成功率", rate, rateTint),
		statBox("平均耗时", fmtDur(int64(repo.AverageSeconds)), gInk),
		statBox("连续成功", fmt.Sprintf("×%d", repo.Streak), gYellow),
		statBox("在场工人", fmt.Sprint(repo.Running), gAmber),
	}
	if width > 900 && width <= 1180 {
		return core.View{Style: core.Style{Direction: core.Column, Gap: 8}, Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, Gap: 8}, Children: stats[:2]},
			core.View{Style: core.Style{Direction: core.Row, Gap: 8}, Children: stats[2:]},
		}}
	}
	return core.View{Style: core.Style{Direction: core.Row, Gap: 8}, Children: stats}
}

// repoRate shows a dash until the recent window has a decided run.
func repoRate(repo GameRepo) (string, core.Color) {
	if repo.Decided == 0 {
		return "—", gMuted
	}
	return percentText(repo.Rate), rateColor(repo.Rate)
}

func statBox(label, value string, color core.Color) core.Node {
	return core.View{Style: core.Style{FlexGrow: 1, FlexBasis: core.Pt(0), MinWidth: core.Pt(0), Direction: core.Column, Gap: 2,
		Padding: core.Symmetric(8, 10), CornerRadius: 10, Background: gSurface}, Children: []core.Node{
		core.Text{Content: label, Style: core.Style{Color: gMuted, FontSize: 11, LineHeight: 16}},
		core.Text{Content: value, Style: core.Style{Color: color, FontSize: 18, FontWeight: core.FontWeightBold, FontVariant: core.FontTabularNums, LineHeight: 23}},
	}}
}

func eventPanel(ui *gameUI, width core.Points) core.Node {
	basis, minWidth := core.Points(352), core.Points(262)
	if width <= 1180 {
		basis, minWidth = 252, 212
	}
	style := panel(14).Merge(core.Style{FlexBasis: core.Pt(basis), FlexGrow: 0, FlexShrink: core.Shrink(0), MinWidth: core.Pt(minWidth),
		MaxHeight: core.Pct(100), AlignSelf: core.AlignStart, Direction: core.Column, Overflow: core.Hidden,
		PointerEvents: core.PointerEventsOn})
	mobile := width <= 900
	if mobile {
		style = panel(14).Merge(core.Style{Width: core.Pct(100), Direction: core.Column, Overflow: core.Hidden,
			PointerEvents: core.PointerEventsOn})
	}
	events := func() []GameEvent {
		events := gameData(ui).Events
		if len(events) > 8 {
			events = events[:8]
		}
		return events
	}
	rows := core.Each(events, func(event GameEvent) string { return eventKey(event) },
		func(cx *core.Scope, event func() GameEvent, index func() int) core.Node {
			return live(func() core.Node { return eventRow(event(), index(), gameData(ui), ui) })
		})
	body := core.Node(core.View{Children: []core.Node{rows}})
	if !mobile {
		body = uikit.ScrollView{Style: core.Style{FlexGrow: 1, MinHeight: core.Pt(0)}, ContentStyle: core.Style{Width: core.Pct(100)}, Children: []core.Node{rows}}
	}
	return core.View{TestID: "event-panel", Style: style, Children: []core.Node{
		core.View{TestID: "event-header", Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter,
			Padding: core.Symmetric(10, 14), Borders: core.Edges{Bottom: 1}, BorderColor: gLine}, Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignBaseline, Gap: 6}, Children: []core.Node{
				core.Text{Content: "任务日志", Style: core.Style{Color: gInk, FontSize: 15, FontWeight: core.FontWeightBold, LineHeight: 20}},
				core.Text{Content: "· runs", Style: core.Style{Color: gMuted, FontSize: 15, FontWeight: core.FontWeight(500), LineHeight: 20}},
			}},
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 10}, Children: collapsible(mobile,
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6}, Children: []core.Node{
					core.View{Style: core.Style{Width: core.Pt(7), Height: core.Pt(7), CornerRadius: 4, Background: gGreen, Animation: ui.pulse()}},
					core.Text{Content: "LIVE", Style: core.Style{Color: gGreen, FontSize: 12, FontWeight: core.FontWeightSemibold, LineHeight: 16}},
				}},
				headerButton(ui, "collapse-right", "收起任务日志", "right", ui.toggleRight))},
		}},
		body,
	}}
}

func eventRow(event GameEvent, index int, game Game, ui *gameUI) core.Node {
	color := eventColor(event.Kind)
	height := core.Points(55)
	style := core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 10,
		Padding: core.Edges{Top: 8, Right: 14, Bottom: 8, Left: 12}, Borders: core.Edges{Bottom: 1}, BorderColor: gLine}
	if index == 0 {
		height = 52
		style.Padding = core.Edges{Top: 7.5, Right: 14, Bottom: 7.5, Left: 12}
		style.Background = core.RGBA(0xD29922, 0.07)
	}
	style.MinHeight = core.Pt(height)
	return core.View{TestID: "event-" + event.ID, Style: style, Children: []core.Node{
		core.View{Style: core.Style{Width: core.Pt(26), Height: core.Pt(26), Position: core.Relative, FlexShrink: core.Shrink(0)}, Children: []core.Node{
			core.View{Style: core.Style{Width: core.Pt(26), Height: core.Pt(26), CornerRadius: 13, Background: actorColor(event.Actor),
				AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter}, Children: []core.Node{
				core.Text{Content: initialOf(event.Actor), Style: core.Style{Color: gBg, FontSize: 12, FontWeight: core.FontWeight(800), LineHeight: 14}},
			}},
			core.View{Style: core.Style{Position: core.Absolute, Right: core.Pt(-4), Bottom: core.Pt(-4), Width: core.Pt(14), Height: core.Pt(14),
				CornerRadius: 7, Background: gBg, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter},
				Children: []core.Node{eventBadge(event.Kind, ui)}},
		}},
		core.View{Style: core.Style{Direction: core.Column, Gap: 2, FlexGrow: 1, MinWidth: core.Pt(0)}, Children: []core.Node{
			eventHeadline(event, color),
			eventDetail(event),
		}},
		// A long actor, such as a bot account, gives up its start rather than squeeze the headline away; the time stays.
		core.View{Style: core.Style{Direction: core.Column, AlignItems: core.AlignEnd, Gap: 2, FlexShrink: core.Shrink(0), MaxWidth: core.Pct(45)}, Children: []core.Node{
			core.Text{ContentFunc: func() string { return rewardText(game, event, ui.liveNow()) }, Style: core.Style{Color: color, FontSize: 13, FontWeight: core.FontWeightBold, FontVariant: core.FontTabularNums, LineHeight: 18}},
			core.Text{ContentFunc: func() string { return eventAgo(event, ui.liveNow()) }, MaxLines: 1, EllipsizeMode: core.EllipsizeHead, Style: core.Style{Color: gMuted, FontSize: 11, LineHeight: 15}},
		}},
	}}
}

// eventHeadline is the row's first line: repository, verb, workflow and run.
// Spans keep the styling inline so a long line ellipsizes like the design.
func eventHeadline(event GameEvent, color core.Color) core.Node {
	return core.Text{MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gInk, FontSize: 13,
		FontWeight: core.FontWeightSemibold, LineHeight: 18}, Spans: []core.Span{
		{Content: event.Repo},
		{Content: " " + eventVerb(event.Kind), Style: core.Style{Color: color, FontWeight: core.FontWeight(400)}},
		{Content: " " + event.Workflow},
		{Content: fmt.Sprintf(" #%d", event.RunNumber), Style: core.Style{Color: gMuted, FontWeight: core.FontWeight(400)}},
	}}
}

func eventDetail(event GameEvent) core.Node {
	return core.Text{MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16},
		Spans: []core.Span{
			{Content: event.Branch, Style: core.Style{Color: gBlue, FontFamily: gMono}},
			{Content: " · " + event.Title},
		}}
}

func eventBadge(kind string, ui *gameUI) core.Node {
	switch kind {
	case "success":
		return checkCircle(12, gGreen)
	case "failure":
		return crossCircle(12, gRed)
	}
	return core.View{Style: core.Style{Animation: ui.spin()}, Children: []core.Node{spinner(12, core.RGBA(0xD29922, 0.35), gAmber, 2.4)}}
}

func gameBottom(ui *gameUI, questGrow float32, width core.Points) core.Node {
	game := gameData(ui)
	inner := width - 40 - 36
	questWidth := inner * core.Points(questGrow) / core.Points(questGrow+3)
	statWidth := inner / core.Points(questGrow+3)
	return core.View{Style: core.Style{Direction: core.Row, Gap: 12, Width: core.Pct(100), AlignItems: core.AlignStretch,
		PointerEvents: core.PointerEventsNone}, Children: []core.Node{
		sizedCard(questCard(ui, game, questGrow, false), questWidth),
		sizedCard(statCard("今日运行", fmt.Sprint(game.RunsToday), runsSub(game), gInk), statWidth),
		sizedCard(statCard("施工中", fmt.Sprint(game.Running), fmt.Sprintf("排队 %d · CI 纪录 %s", game.Queued, fmtDur(game.BestBuild)), gAmber), statWidth),
		sizedCard(statCard("最高连击", fmt.Sprintf("×%d", game.BestCombo), fmt.Sprintf("已击杀 BUG %d 只", game.Kills), gYellow), statWidth),
	}}
}

func sizedCard(node core.Node, width core.Points) core.Node {
	return core.View{Style: core.Style{Width: core.Pt(width), FlexGrow: 0, FlexShrink: core.Shrink(0), MinWidth: core.Pt(0)},
		Children: []core.Node{node}}
}

func mobileBottom(ui *gameUI, width core.Points) core.Node {
	game := gameData(ui)
	cellWidth := (width - 40 - 12) / 2
	cell := func(node core.Node) core.Node {
		return core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignStretch, Width: core.Pt(cellWidth),
			FlexGrow: 0, MinWidth: core.Pt(0)}, Children: []core.Node{node}}
	}
	return core.View{Style: core.Style{Direction: core.Column, Gap: 12, Width: core.Pct(100), PointerEvents: core.PointerEventsNone},
		Children: []core.Node{
			questCard(ui, game, 1, true),
			core.View{Style: core.Style{Direction: core.Row, Wrap: core.Wrap, Gap: 12, Width: core.Pct(100)}, Children: []core.Node{
				cell(statCard("今日运行", fmt.Sprint(game.RunsToday), runsSub(game), gInk)),
				cell(statCard("施工中", fmt.Sprint(game.Running), fmt.Sprintf("排队 %d · CI 纪录 %s", game.Queued, fmtDur(game.BestBuild)), gAmber)),
				cell(statCard("最高连击", fmt.Sprintf("×%d", game.BestCombo), fmt.Sprintf("已击杀 BUG %d 只", game.Kills), gYellow)),
			}},
		}}
}

func runsSub(game Game) string {
	rate, _ := orgRate(game)
	return fmt.Sprintf("成功率 %s · 中位 %s", rate, fmtDur(game.MedianSeconds))
}

// orgRate shows a dash until the recent window has a decided run, as repoRate does for one repository.
func orgRate(game Game) (string, core.Color) {
	if game.Decided == 0 {
		return "—", gMuted
	}
	return decimalPercent(game.SuccessRate), healthColor(game.SuccessRate)
}

func questCard(ui *gameUI, game Game, grow float32, narrow bool) core.Node {
	quests := game.Quests
	for len(quests) < 4 {
		quests = append(quests, GameQuest{Title: "—"})
	}
	done := questCounts(game.Quests)
	return core.View{TestID: "quest-card", Style: panel(14).Merge(core.Style{FlexGrow: grow, FlexBasis: core.Pt(0), MinWidth: core.Pt(0), Direction: core.Column, Gap: 10,
		Padding: core.Symmetric(12, 16), PointerEvents: core.PointerEventsOn}),
		Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignBaseline, Gap: 10}, Children: []core.Node{
				core.Text{Content: "每日任务", Style: core.Style{Color: gInk, FontSize: 15, FontWeight: core.FontWeightBold, LineHeight: 20}},
				core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 10}, Children: []core.Node{
					core.Text{Content: fmt.Sprintf("已完成 %d/4 · 0 点刷新", done), Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
					headerButton(ui, "collapse-bottom", "收起底栏", "down", ui.toggleBottom),
				}},
			}},
			questRows(quests, narrow),
		}}
}

func questRows(quests []GameQuest, narrow bool) core.Node {
	if narrow {
		rows := make([]core.Node, 0, len(quests))
		for _, quest := range quests {
			rows = append(rows, questRow(quest))
		}
		return core.View{Style: core.Style{Direction: core.Column, Gap: 10, Width: core.Pct(100)}, Children: rows}
	}
	pair := func(a, b GameQuest) core.Node {
		return core.View{Style: core.Style{Direction: core.Row, Gap: 20, Width: core.Pct(100)}, Children: []core.Node{questRow(a), questRow(b)}}
	}
	return core.View{Style: core.Style{Direction: core.Column, Gap: 10, Width: core.Pct(100)}, Children: []core.Node{
		pair(quests[0], quests[1]),
		pair(quests[2], quests[3]),
	}}
}

func questRow(quest GameQuest) core.Node {
	pct := 0.0
	if quest.Goal > 0 {
		pct = math.Min(1, float64(quest.Current)/float64(quest.Goal))
	}
	barColor := gYellow
	textColor := gInk
	reward := fmt.Sprintf("+%d", quest.Reward)
	icon := openRing(14, gDim, 2)
	if quest.Done {
		barColor = gGreen
		textColor = gMuted
		reward = "已领取"
		icon = checkCircle(14, gGreen)
	}
	return core.View{TestID: "quest-item", Style: core.Style{FlexGrow: 1, FlexBasis: core.Pt(0), MinWidth: core.Pt(0), Direction: core.Column, Gap: 5}, Children: []core.Node{
		core.View{Style: core.Style{Direction: core.Row, JustifyContent: core.JustifySpaceBetween, AlignItems: core.AlignCenter, Gap: 8}, Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, MinWidth: core.Pt(0), FlexShrink: core.Shrink(1)}, Children: []core.Node{
				icon,
				core.Text{Content: quest.Title, MaxLines: 1, EllipsizeMode: core.EllipsizeTail, Style: core.Style{Color: textColor, FontSize: 13, LineHeight: 19, FlexShrink: core.Shrink(1)}},
			}},
			core.Text{Content: reward, Style: core.Style{Color: gYellow, FontSize: 12, FontWeight: core.FontWeightBold, LineHeight: 16}},
		}},
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8}, Children: []core.Node{
			core.View{Style: core.Style{FlexGrow: 1, Height: core.Pt(6), CornerRadius: 999, Background: gTrack, Overflow: core.Hidden}, Children: []core.Node{
				core.View{Style: core.Style{Height: core.Pct(100), Width: core.Pct(float32(pct * 100)), CornerRadius: 999, Background: barColor}},
			}},
			core.Text{Content: fmt.Sprintf("%d/%d", quest.Current, quest.Goal), Style: core.Style{Color: gMuted, FontSize: 12, FontVariant: core.FontTabularNums, MinWidth: core.Pt(40), TextAlign: core.TextAlignRight, LineHeight: 14}},
		}},
	}}
}

func statCard(label, value, sub string, color core.Color) core.Node {
	id := map[string]string{"今日运行": "stat-runs", "施工中": "stat-running", "最高连击": "stat-combo"}[label]
	return core.View{TestID: id, Style: panel(14).Merge(core.Style{FlexGrow: 1, FlexBasis: core.Pt(0), MinWidth: core.Pt(0), Direction: core.Column, JustifyContent: core.JustifyCenter, Gap: 5,
		Padding: core.Symmetric(12, 16), PointerEvents: core.PointerEventsOn}),
		Children: []core.Node{
			core.Text{Content: label, Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
			core.Text{Content: value, Style: core.Style{Color: color, FontSize: 30, FontWeight: core.FontWeightBold, FontVariant: core.FontTabularNums, LineHeight: 30}},
			core.Text{Content: sub, Style: core.Style{Color: gMuted, FontSize: 12, LineHeight: 16}},
		}}
}

func collapsedBottom(ui *gameUI) core.Node {
	game := gameData(ui)
	done := questCounts(game.Quests)
	rate, rateTint := orgRate(game)
	items := []core.Node{
		chevron("up", 14, gInk),
		segText("每日任务 ", fmt.Sprintf("%d/4", done), gYellow),
		segText("今日运行 ", fmt.Sprint(game.RunsToday), gInk),
		segText("成功率 ", rate, rateTint),
		segText("施工中 ", fmt.Sprint(game.Running), gAmber),
		segText("最高连击 ", fmt.Sprintf("×%d", game.BestCombo), gYellow),
	}
	return core.View{Style: core.Style{JustifyContent: core.JustifyCenter, PointerEvents: core.PointerEventsNone}, Children: []core.Node{
		ui.keep("expand-bottom", core.View{TestID: "expand-bottom", Role: core.RoleButton, Hint: "展开底栏",
			Label: fmt.Sprintf("每日任务 %d/4，今日运行 %d，成功率 %s，施工中 %d，最高连击 ×%d",
				done, game.RunsToday, rate, game.Running, game.BestCombo),
			OnPress: func(core.PressEvent) { ui.toggleBottom() },
			Style: panel(999).Merge(core.Style{Direction: core.Row, Wrap: core.Wrap, JustifyContent: core.JustifyCenter, AlignItems: core.AlignCenter,
				RowGap: 6, ColumnGap: 18, Padding: core.Symmetric(8, 18), CornerRadius: 999, PointerEvents: core.PointerEventsOn}),
			Children: items}),
	}}
}

func segText(label, value string, color core.Color) core.Node {
	return core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 4}, Children: []core.Node{
		core.Text{Content: label, Style: core.Style{Color: gMuted, FontSize: 13, LineHeight: 18}},
		core.Text{Content: value, Style: core.Style{Color: color, FontSize: 13, FontWeight: core.FontWeightBold, LineHeight: 18}},
	}}
}

func hexColor(s string) core.Color {
	c, err := core.ParseColor(s)
	if err != nil {
		return gMuted
	}
	return c
}

func panel(radius core.Points) core.Style {
	return core.Style{Background: gPanel, BorderWidth: 1, BorderColor: gBorder, CornerRadius: radius,
		Shadows: []core.BoxShadow{{Offset: core.Point{Y: 10}, Blur: 30, Color: core.RGBA(0x010409, 0.55)}}}
}

func gradientBar(fraction float64, height core.Points, from, to, track core.Color) core.Node {
	fraction = math.Min(1, math.Max(0, fraction))
	children := []core.Node{}
	if fraction > 0 {
		children = append(children, core.View{Style: core.Style{Height: core.Pct(100), Width: core.Pct(float32(fraction * 100)),
			CornerRadius: 999, Gradients: []core.Gradient{core.LinearGradient(90, from, to)}}})
	}
	return core.View{Style: core.Style{Height: core.Pt(height), CornerRadius: 999, Background: track, Overflow: core.Hidden}, Children: children}
}

// liveGradientBar is gradientBar with a fill that follows fraction.
func liveGradientBar(fraction func() float64, height core.Points, from, to, track core.Color) core.Node {
	return core.View{Style: core.Style{Height: core.Pt(height), CornerRadius: 999, Background: track, Overflow: core.Hidden}, Children: []core.Node{
		core.View{StyleFunc: func() core.Style {
			f := math.Min(1, math.Max(0, fraction()))
			return core.Style{Height: core.Pct(100), Width: core.Pct(float32(f * 100)), CornerRadius: 999,
				Gradients: []core.Gradient{core.LinearGradient(90, from, to)}}
		}},
	}}
}

func eventColor(kind string) core.Color {
	switch kind {
	case "start":
		return gAmber
	case "success":
		return gGreen
	case "failure":
		return gRed
	}
	return gMuted
}

// liveProgress turns a start event into the fraction of its expected run time, the average of its workflow's recent successful runs, that has elapsed. Unknown durations keep the snapshot's value.
func liveProgress(game Game, event GameEvent, now time.Time) float64 {
	if event.Kind != "start" || event.ExpectedSec <= 0 || event.At.IsZero() {
		return event.Progress
	}
	fraction := now.Sub(event.At).Seconds() / event.ExpectedSec
	return math.Min(1, math.Max(0, fraction))
}

// workflowProgress is a running workflow's live progress from its latest start event, the snapshot's value without one, and -1 when unknown.
func workflowProgress(game Game, repo GameRepo, flow GameWorkflow, now time.Time) float64 {
	for _, events := range [][]GameEvent{game.Events, repo.Recent} {
		for _, event := range events {
			if event.Kind == "start" && sameWorkflow(event.WorkflowID, event.Workflow, flow.ID, flow.Name) && inRepo(event.RepoID, event.Repo, repo) {
				return liveProgress(game, event, now)
			}
		}
	}
	return flow.Progress
}

// inRepo reports whether an event or the boss belongs to repo: by full name when the server sends it, since short names repeat across organizations, else by the name it carries.
func inRepo(repoID, name string, repo GameRepo) bool {
	if repoID != "" {
		return repoID == repo.ID || repoID == repo.FullName
	}
	return name == repo.Name || name == repo.ID || name == repo.FullName
}

// sameWorkflow compares workflows by ID when both sides carry one, since one repository can have two workflows of one name, else by name.
func sameWorkflow(id int64, name string, otherID int64, otherName string) bool {
	if id != 0 && otherID != 0 {
		return id == otherID
	}
	return name == otherName
}

func rewardText(game Game, event GameEvent, now time.Time) string {
	if event.Kind != "start" {
		return eventReward(event)
	}
	fraction := liveProgress(game, event, now)
	if fraction < 0 {
		return "—"
	}
	return percentText(fraction)
}

// sameBossRepo reports whether an event is in the boss's repository, by full name when both carry it.
func sameBossRepo(boss *GameBoss, event GameEvent) bool {
	if boss.RepoID != "" && event.RepoID != "" {
		return boss.RepoID == event.RepoID
	}
	return boss.Repo == event.Repo
}

// bossState reports the boss's live hit points while its fix run is active.
func bossState(game Game, now time.Time) (int, string, float64) {
	if game.Boss == nil {
		return 0, "", 0
	}
	if game.Boss.FixRun > 0 {
		for _, event := range game.Events {
			// Run numbers count per repository and workflow names repeat across them, so the fix run is the boss repository's own.
			if event.Kind != "start" || event.RunNumber != game.Boss.FixRun || !sameWorkflow(event.WorkflowID, event.Workflow, game.Boss.WorkflowID, game.Boss.Workflow) ||
				!sameBossRepo(game.Boss, event) {
				continue
			}
			fraction := liveProgress(game, event, now)
			if fraction >= 0 {
				hp := int(math.Max(5, math.Round(100*(1-0.95*fraction))))
				return hp, fmt.Sprintf("修复 #%d 正在攻击", game.Boss.FixRun), (100 - float64(hp)) / 95
			}
		}
		return game.Boss.HP, fmt.Sprintf("修复 #%d 正在攻击", game.Boss.FixRun), (100 - float64(game.Boss.HP)) / 95
	}
	return 100, "已存活 " + fmtSpan(now.Sub(game.Boss.Since)), 0
}

func gameData(ui *gameUI) Game {
	state := ui.state.Get()
	if state.snapshot == nil {
		return Game{}
	}
	return state.snapshot.Observatory.Game
}

func statusColor(status string) core.Color { return repoStatusColor(status) }

func statusOf(repo GameRepo) string {
	if repo.Status != "" {
		return repo.Status
	}
	if repo.Running > 0 {
		return "running"
	}
	if repo.Boss {
		return "failure"
	}
	if len(repo.History) > 0 {
		return repo.History[len(repo.History)-1]
	}
	return "idle"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func gameClockText(ui *gameUI) string {
	return fmtClock(ui.liveNow())
}

func gameTheme() *core.Theme {
	theme := core.DefaultTheme().Clone()
	palette := core.Palette{
		Background: gBg, Surface: gSurface, SurfaceHover: gLine, SurfacePressed: gLine,
		Border: gBorder, Text: gInk, TextMuted: gMuted,
		Accent: gBlue, AccentHover: gBlue, AccentPressed: gBlue, AccentText: gBg,
		Danger: gRed, Warning: gAmber, Success: gGreen,
		Selection: core.RGBA(0x4493F8, 0.25), Focus: gAmber, Scrollbar: gBorder,
		Colors: map[string]core.Color{
			"line": gLine, "track": gTrack, "knob": gInk, "accentFill": gBlue,
			"inset": gSurface, "raised": gPanel, "field": gSurface, "fieldBorder": gBorder,
			"faint": gFaint, "code": gSurface, "info": gBlue, "warn": gAmber,
			"danger": gRed, "up": gGreen, "down": gRed,
		},
	}
	theme.Light = palette
	theme.Dark = palette
	theme.Mono = "SFMono-Regular"
	return theme
}
