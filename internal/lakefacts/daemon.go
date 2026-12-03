package lakefacts

import (
	"context"
	"fmt"
	"image"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

// Daemon rotates the library onto the card and tops it up from Gemini.
type Daemon struct {
	Store  *Store
	Game   *Game
	Gemini *Gemini
	Layout *layout.Store
	// Call replaces the Gemini API (tests); nil uses Gemini.
	Call func(Settings) Caller
	Rand *rand.Rand
	// Tick is the wait granularity (1 s; tests shorten it).
	Tick time.Duration

	lastID          string
	refilling       bool
	refillDone      chan struct{}
	lastAttempt     time.Time
	cardsSinceBoard int
	blankSize       image.Point
}

func (d *Daemon) rng() *rand.Rand {
	if d.Rand == nil {
		d.Rand = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return d.Rand
}

func (d *Daemon) tick() time.Duration {
	if d.Tick > 0 {
		return d.Tick
	}
	return time.Second
}

// BoxSize is the facts slot's size in the overlay layout.
func (d *Daemon) BoxSize() (int, int) {
	if d.Layout != nil {
		if b, ok := d.Layout.Load()["facts"]; ok && b.W > 0 && b.H > 0 {
			return b.W, b.H
		}
	}
	return 1100, 420
}

func (d *Daemon) caller(set Settings) Caller {
	if d.Call != nil {
		return d.Call(set)
	}
	if d.Gemini == nil || d.Store.key() == "" {
		return nil
	}
	return d.Gemini.Caller(set)
}

// writePNG puts a card on air (atomic: FFmpeg re-reads it every second).
func (d *Daemon) writePNG(img image.Image) {
	if err := render.SavePNG(d.Store.OutputPNG(), img); err != nil {
		d.Store.log("could not write the card: %v", err)
	}
}

// WritePlaylist makes FFmpeg re-read the card every second (so the quiz
// countdown ticks on stream).
func (s *Store) WritePlaylist() error {
	q := "'" + strings.ReplaceAll(filepath.ToSlash(s.OutputPNG()), "'", `'\''`) + "'"
	return render.WriteFileAtomic(s.Playlist(), []byte(fmt.Sprintf("file %s\nduration 1\nfile %s\n", q, q)))
}

// Init is the boot step: a transparent card and the playlist.
func (d *Daemon) Init() error {
	w, h := d.BoxSize()
	if err := render.Blank(d.Store.OutputPNG(), w, h); err != nil {
		return err
	}
	d.blankSize = image.Pt(w, h)
	return d.Store.WritePlaylist()
}

type stamp struct {
	mtime int64
	w, h  int
}

func (d *Daemon) stamp() stamp {
	w, h := d.BoxSize()
	st := stamp{w: w, h: h}
	if fi, err := os.Stat(d.Store.SettingsFile()); err == nil {
		st.mtime = fi.ModTime().UnixNano()
	}
	return st
}

// wait sleeps, returning early (true) on "next" or a settings or layout
// change.
func (d *Daemon) wait(ctx context.Context, dur time.Duration) bool {
	end := time.Now().Add(dur)
	start := d.stamp()
	for {
		left := time.Until(end)
		if left <= 0 {
			return false
		}
		t := time.NewTimer(min(d.tick(), max(50*time.Millisecond, left)))
		select {
		case <-ctx.Done():
			t.Stop()
			return true
		case <-t.C:
		}
		if _, err := os.Stat(d.Store.NextFlag()); err == nil {
			_ = os.Remove(d.Store.NextFlag())
			return true
		}
		if d.stamp() != start {
			return true
		}
	}
}

func (d *Daemon) blank() {
	w, h := d.BoxSize()
	if d.blankSize != image.Pt(w, h) {
		_ = render.Blank(d.Store.OutputPNG(), w, h)
		d.blankSize = image.Pt(w, h)
	}
}

func (d *Daemon) show(img image.Image) {
	d.writePNG(img)
	d.blankSize = image.Point{}
}

func (d *Daemon) maybeRefill(ctx context.Context, set Settings, b Bank) {
	if d.refillDone != nil {
		select {
		case <-d.refillDone:
			d.refillDone = nil
		default:
			return // a batch is still being written
		}
	}
	call := d.caller(set)
	if call == nil {
		return
	}
	now := d.Store.now()
	if yes, _ := NeedsRefill(set, b, now); !yes {
		return
	}
	// A failed attempt (bad key, cap reached, Google down) leaves no batch
	// record, so space attempts out here or it would retry every card.
	if now.Sub(d.lastAttempt) < time.Duration(set.MinRefillMinutes)*time.Minute {
		return
	}
	// After a batch came back without a web search, don't keep paying for
	// more until the operator fixes the key (Test key clears this).
	if now.Unix()-d.Store.statusInt("search_failed_at") < 6*3600 {
		return
	}
	d.lastAttempt = now
	done := make(chan struct{})
	d.refillDone = done
	go func() {
		defer close(done)
		r := d.Store.Generate(ctx, set, false, call, d.Store.now())
		if r.OK {
			d.Store.log("%s", r.Message)
		}
	}()
}

// Step shows one card (or the blank one) and waits out its time.
func (d *Daemon) Step(ctx context.Context) {
	set := d.Store.LoadSettings()
	if !set.Enabled || set.LakeName == "" {
		d.Store.SetStatus(map[string]any{"state": "off", "current": nil})
		d.blank()
		d.wait(ctx, 10*time.Second)
		return
	}
	bank := d.Store.LoadBank().ForLake(set)
	d.maybeRefill(ctx, set, bank)
	it := ChooseNext(bank, set, d.rng(), d.lastID)
	if it == nil {
		note := "No facts yet"
		if d.Store.key() == "" {
			note += " - add a Gemini API key"
		}
		d.Store.SetStatus(map[string]any{"state": "waiting", "current": nil, "note": note})
		d.blank()
		d.wait(ctx, 15*time.Second)
		return
	}
	w, h := d.BoxSize()
	if d.maybeLeaderboard(ctx, set, w, h) {
		return
	}
	d.lastID = it.ID
	d.Store.SetStatus(map[string]any{"state": "showing", "current": map[string]any{"id": it.ID, "kind": it.Kind, "text": it.Display()}})
	interrupted := false
	if it.Kind == "quiz" {
		var rooms []string
		if d.Game != nil {
			var note string
			rooms, note = d.Game.Ready(ctx, set, d.Store.now())
			d.Store.SetStatus(map[string]any{"chat_note": note})
		}
		shownAt := time.Now()
		// Countdown ring: follows "reveal the answer after" and is redrawn
		// every second until the answer shows.
		total := set.QuizRevealSeconds
		deadline := shownAt.Add(time.Duration(total) * time.Second)
		for !interrupted {
			left := time.Until(deadline)
			if left <= 0 {
				break
			}
			secs := int(math.Ceil(left.Seconds() - 1e-3))
			d.show(RenderCard(it, w, h, set, "show", len(rooms) > 0, &Countdown{secs, total}))
			interrupted = d.wait(ctx, min(time.Second, left))
		}
		if !interrupted {
			d.show(RenderCard(it, w, h, set, "answer", false, nil))
			if len(rooms) > 0 {
				d.scheduleChatRound(ctx, *it, rooms, shownAt, set)
			}
			interrupted = d.wait(ctx, time.Duration(set.AnswerSeconds)*time.Second)
		}
	} else {
		d.show(RenderCard(it, w, h, set, "show", false, nil))
		interrupted = d.wait(ctx, time.Duration(set.ShowSeconds)*time.Second)
	}
	d.Store.MarkShown(it.ID, d.Store.now())
	if set.HideSeconds > 0 && !interrupted {
		d.blank()
		d.wait(ctx, time.Duration(set.HideSeconds)*time.Second)
	}
}

// scheduleChatRound scores the round once the answer card has reached
// viewers (they see every frame a stream delay late), on a timer so the
// cards keep rotating meanwhile.
func (d *Daemon) scheduleChatRound(ctx context.Context, it Item, rooms []string, shownAt time.Time, set Settings) {
	delay, _ := d.Game.StreamDelay(ctx, set)
	closedAt := time.Now().Add(time.Duration(delay) * time.Second)
	time.AfterFunc(time.Duration(delay+postMargin)*time.Second, func() {
		if ctx.Err() != nil {
			return
		}
		r := d.Game.PlayRound(ctx, it, rooms, float64(shownAt.UnixNano())/1e9, float64(closedAt.UnixNano())/1e9, set, d.Store.now())
		if r.Answers > 0 || r.Error != "" {
			msg := fmt.Sprintf("Chat round: %d answers, %d correct", r.Answers, r.Correct)
			if r.Posted {
				msg += ", posted"
			}
			if r.Error != "" {
				msg += " (" + r.Error + ")"
			}
			d.Store.log("%s", msg)
		}
	})
}

// maybeLeaderboard shows the leaderboard every leaderboard_every cards.
func (d *Daemon) maybeLeaderboard(ctx context.Context, set Settings, w, h int) bool {
	if !set.ChatEnabled || set.LeaderboardEvery == 0 {
		return false
	}
	d.cardsSinceBoard++
	if d.cardsSinceBoard <= set.LeaderboardEvery {
		return false
	}
	d.cardsSinceBoard = 0
	rows := d.Store.Leaderboard(set.LeaderboardSize)
	if len(rows) == 0 {
		return false
	}
	d.Store.SetStatus(map[string]any{"state": "showing", "current": map[string]any{"id": "", "kind": "leaderboard", "text": BoardTitle(set)}})
	d.show(RenderLeaderboard(rows, w, h, set))
	d.wait(ctx, time.Duration(set.LeaderboardSeconds)*time.Second)
	return true
}

// Run keeps the card cycling until ctx ends; it never dies on an error.
func (d *Daemon) Run(ctx context.Context) {
	d.Store.log("Overlay daemon started")
	if err := d.Init(); err != nil {
		d.Store.log("init failed: %v", err)
	}
	for ctx.Err() == nil {
		func() {
			defer func() {
				if p := recover(); p != nil {
					d.Store.log("error: %v", p)
					d.Store.SetStatus(map[string]any{"last_error": fmt.Sprintf("overlay: %v", p)})
					d.wait(ctx, 10*time.Second)
				}
			}()
			d.Step(ctx)
		}()
	}
}

// View is everything the WebUI's Lake Facts tab shows.
func (d *Daemon) View(ctx context.Context) map[string]any {
	s := d.Store
	set := s.LoadSettings()
	now := s.now()
	usage := s.LoadUsage()
	bank := s.LoadBank().ForLake(set)
	daily, total := BudgetLeft(set, usage, now)
	p := set.Pricing()
	items := append([]Item(nil), bank.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Created > items[j].Created })
	var days []string
	for k := range usage.Days {
		days = append(days, k)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	dayRows := []map[string]any{}
	for _, k := range days[:min(14, len(days))] {
		b := usage.Days[k]
		dayRows = append(dayRows, map[string]any{"day": k, "calls": b.Calls, "input": b.Input, "output": b.Output,
			"thinking": b.Thinking, "search_queries": b.SearchQueries, "search_prompts": b.SearchPrompts, "cost": b.Cost})
	}
	models := []map[string]any{}
	for _, md := range Models {
		models = append(models, map[string]any{"id": md.ID, "label": md.Label, "in": md.In, "out": md.Out,
			"search": md.Search, "search_unit": md.SearchUnit, "free_search": []any{md.FreeSearch, md.FreePeriod}})
	}
	quizzes := 0
	for _, it := range bank.Items {
		if it.Kind == "quiz" {
			quizzes++
		}
	}
	last := []Batch{}
	for i := len(bank.Batches) - 1; i >= 0 && len(last) < 5; i-- {
		last = append(last, bank.Batches[i])
	}
	verifyMul := 1.0
	if set.Verify {
		verifyMul = 2
	}
	var calls struct {
		Calls []any `json:"calls"`
	}
	readJSON(s.LastCallFile(), &calls)
	if calls.Calls == nil {
		calls.Calls = []any{}
	}
	var chat map[string]any
	if d.Game != nil {
		chat = d.Game.ChatView(ctx, set, now)
	} else {
		chat = map[string]any{"connected": false, "reason": "YouTube API is not set up", "players": []any{},
			"player_count": 0, "quota_used": 0, "quota_budget": set.ChatQuotaDaily}
	}
	return map[string]any{
		"settings":       set,
		"models":         models,
		"categories":     Categories,
		"key_set":        s.key() != "",
		"pricing":        map[string]any{"in": p.In, "out": p.Out, "search": p.Search, "search_unit": p.SearchUnit, "free_search": []any{p.FreeSearch, p.FreePeriod}},
		"batch_estimate": round(WorstCaseCost(set, 6000)*verifyMul, 4),
		"usage": map[string]any{
			"today": usage.Days[Day(now)], "month": usage.Months[Month(now)],
			"total": usage.Total, "since": usage.Since, "days": dayRows,
		},
		"budget": map[string]any{"daily_left": daily, "total_left": total},
		"bank": map[string]any{
			"count": len(bank.Items), "fresh": bank.FreshCount(), "quizzes": quizzes,
			"batches_today": bank.BatchesOn(Day(now)), "last_batches": last,
			"items": items[:min(200, len(items))],
		},
		"status":     s.Status(),
		"chat":       chat,
		"last_calls": calls.Calls,
	}
}
