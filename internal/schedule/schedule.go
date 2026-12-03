// Package schedule is the optional scene scheduler: take a card to air (or
// return the camera) at a clock time or at real sunrise/sunset. Off by
// default; the flag is re-read every tick. A port of scene_schedule.py with
// the same scene_schedule.json.
//
// Rules are edge-triggered: a rule fires once, at its moment, and then stays
// out of the way, so taking the camera back by hand is never fought. A sun
// lookup failure falls back to the cached times (sunrise moves about four
// minutes a day) instead of skipping the rule.
package schedule

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sun"
)

// Timing.
const (
	Tick = 30 * time.Second
	// DueWindow is how far back a rule may be "due": longer than a tick, so
	// a slow tick cannot lose a rule; short enough that an old one is not
	// re-applied.
	DueWindow = 300 * time.Second
	MaxRules  = 40
)

// DayNames index like Python's weekday(): 0 = Monday.
var DayNames = []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

var allDays = []int{0, 1, 2, 3, 4, 5, 6}

// Rule is one scheduled take.
type Rule struct {
	ID            string `json:"id"`
	Enabled       bool   `json:"enabled"`
	Type          string `json:"type"`   // sun | clock
	Action        string `json:"action"` // a scene id, live, away, ...
	OffsetMinutes int    `json:"offset_minutes"`
	Days          []int  `json:"days"`
	Event         string `json:"event"` // sunrise | sunset (sun rules)
	Time          string `json:"time"`  // HH:MM (clock rules)
}

// Store is scene_schedule.json.
type Store struct {
	Enabled      bool    `json:"enabled"`
	ApplyOnStart bool    `json:"apply_on_start"`
	Rules        []Rule  `json:"rules"`
	LastTick     float64 `json:"last_tick"`
}

func truthy(v any, def bool) bool {
	switch x := v.(type) {
	case nil:
		return def
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

func pyInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case bool:
		return map[bool]int{true: 1}[x], true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(x))
		return i, err == nil
	}
	return 0, false
}

func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return map[bool]string{true: "True", false: "False"}[x]
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// CleanRule validates one rule from the WebUI or the file.
func CleanRule(raw any, index int) (Rule, bool) {
	r, ok := raw.(map[string]any)
	if !ok {
		return Rule{}, false
	}
	typ, _ := r["type"].(string)
	if typ != "sun" && typ != "clock" {
		return Rule{}, false
	}
	action := strings.ToLower(strings.TrimSpace(pyStr(r["action"])))
	if action == "" {
		return Rule{}, false
	}
	offset := 0
	if truthy(r["offset_minutes"], false) {
		offset, _ = pyInt(r["offset_minutes"])
	}
	offset = max(-720, min(720, offset))
	set := map[int]bool{}
	if days, ok := r["days"].([]any); ok {
		for _, d := range days {
			if f, ok := d.(float64); ok && int(f) >= 0 && int(f) <= 6 {
				set[int(f)] = true
			}
		}
	}
	var days []int
	for d := range set {
		days = append(days, d)
	}
	sort.Ints(days)
	if len(days) == 0 {
		days = append([]int(nil), allDays...)
	}
	id := pyStr(r["id"])
	if !truthy(r["id"], false) {
		id = fmt.Sprintf("rule%d", index)
	}
	if rr := []rune(id); len(rr) > 40 {
		id = string(rr[:40])
	}
	c := Rule{ID: id, Enabled: true, Type: typ, Action: action, OffsetMinutes: offset, Days: days}
	if v, has := r["enabled"]; has {
		c.Enabled = truthy(v, false)
	}
	if typ == "sun" {
		c.Event = "sunset"
		if ev, _ := r["event"].(string); ev == "sunrise" || ev == "sunset" {
			c.Event = ev
		}
		return c, true
	}
	parts := strings.Split(strings.TrimSpace(pyStr(r["time"])), ":")
	if len(parts) != 2 {
		return Rule{}, false
	}
	hh, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	mm, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return Rule{}, false
	}
	c.Time = fmt.Sprintf("%02d:%02d", max(0, min(23, hh)), max(0, min(59, mm)))
	c.OffsetMinutes = 0
	return c, true
}

func fromRaw(data map[string]any) Store {
	st := Store{Enabled: truthy(data["enabled"], false), ApplyOnStart: true, Rules: []Rule{}}
	if v, has := data["apply_on_start"]; has {
		st.ApplyOnStart = truthy(v, false)
	}
	rules, _ := data["rules"].([]any)
	for i, raw := range rules {
		if c, ok := CleanRule(raw, i); ok {
			st.Rules = append(st.Rules, c)
		}
		if len(st.Rules) >= MaxRules {
			break
		}
	}
	if f, ok := data["last_tick"].(float64); ok {
		st.LastTick = f
	}
	return st
}

// Scheduler evaluates the rules.
type Scheduler struct {
	Dir    string
	Scenes *scenes.Library
	Sun    *sun.Resolver
	Logf   func(string)
	Event  func(typ, msg, level string)
	Now    func() time.Time

	sunWarned bool
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scheduler) log(format string, a ...any) {
	if s.Logf != nil {
		s.Logf("[Schedule] " + fmt.Sprintf(format, a...))
	}
}

// File is scene_schedule.json.
func (s *Scheduler) File() string { return filepath.Join(s.Dir, "scene_schedule.json") }

// Load reads the store (defaults when missing or broken).
func (s *Scheduler) Load() Store {
	var data map[string]any
	raw, err := os.ReadFile(s.File())
	if err != nil || json.Unmarshal(raw, &data) != nil || data == nil {
		return Store{ApplyOnStart: true, Rules: []Rule{}}
	}
	return fromRaw(data)
}

// SaveRaw validates and stores what the WebUI sent.
func (s *Scheduler) SaveRaw(data map[string]any) (Store, error) {
	st := fromRaw(data)
	// Python keeps every valid rule on save (the cap applies when loading)
	st.Rules = []Rule{}
	rules, _ := data["rules"].([]any)
	for i, raw := range rules {
		if c, ok := CleanRule(raw, i); ok {
			st.Rules = append(st.Rules, c)
		}
	}
	return st, s.save(st)
}

func (s *Scheduler) save(st Store) error {
	if st.Rules == nil {
		st.Rules = []Rule{}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return render.WriteFileAtomic(s.File(), data)
}

// ---- sun times ------------------------------------------------------------------

func parseWall(s string, day time.Time) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			// Cached times carry their own date; move them onto the day asked about
			return time.Date(day.Year(), day.Month(), day.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.Local), true
		}
	}
	return time.Time{}, false
}

// SunTimes is (sunrise, sunset) on day, from the cache when the lookup
// fails (a few minutes stale beats a rule that never fires).
func (s *Scheduler) SunTimes(ctx context.Context, day time.Time) (time.Time, time.Time, bool) {
	if s.Sun == nil {
		return time.Time{}, time.Time{}, false
	}
	t, err := s.Sun.Fetch(ctx, day.Format("2006-01-02"))
	if err == nil {
		s.sunWarned = false
	} else {
		t = s.Sun.Cached()
		if t.Sunrise == "" {
			if !s.sunWarned {
				s.log("sun times unavailable and nothing cached (%v) - sun rules cannot fire", err)
				s.sunWarned = true
			}
			return time.Time{}, time.Time{}, false
		}
		if !s.sunWarned {
			s.log("sun lookup failed (%v); using cached times from %s - accurate to a few minutes", err, t.Date)
			s.sunWarned = true
		}
	}
	rise, ok1 := parseWall(t.Sunrise, day)
	set, ok2 := parseWall(t.Sunset, day)
	return rise, set, ok1 && ok2
}

func weekday(t time.Time) int { return (int(t.Weekday()) + 6) % 7 }

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// RuleTimeOn is when the rule fires on day, if it does.
func (s *Scheduler) RuleTimeOn(ctx context.Context, r Rule, day time.Time) (time.Time, bool) {
	wd, ok := weekday(day), false
	for _, d := range r.Days {
		ok = ok || d == wd
	}
	if !ok {
		return time.Time{}, false
	}
	if r.Type == "clock" {
		var hh, mm int
		if _, err := fmt.Sscanf(r.Time, "%d:%d", &hh, &mm); err != nil {
			return time.Time{}, false
		}
		return time.Date(day.Year(), day.Month(), day.Day(), hh, mm, 0, 0, time.Local), true
	}
	rise, set, ok := s.SunTimes(ctx, day)
	if !ok {
		return time.Time{}, false
	}
	base := set
	if r.Event == "sunrise" {
		base = rise
	}
	return base.Add(time.Duration(r.OffsetMinutes) * time.Minute), true
}

// NextFire is the rule's next moment after now (within searchDays).
func (s *Scheduler) NextFire(ctx context.Context, r Rule, now time.Time, searchDays int) (time.Time, bool) {
	for i := 0; i < searchDays; i++ {
		if when, ok := s.RuleTimeOn(ctx, r, midnight(now.AddDate(0, 0, i))); ok && when.After(now) {
			return when, true
		}
	}
	return time.Time{}, false
}

// LastFire is the rule's latest moment at or before now.
func (s *Scheduler) LastFire(ctx context.Context, r Rule, now time.Time, searchDays int) (time.Time, bool) {
	for i := 0; i < searchDays; i++ {
		if when, ok := s.RuleTimeOn(ctx, r, midnight(now.AddDate(0, 0, -i))); ok && !when.After(now) {
			return when, true
		}
	}
	return time.Time{}, false
}

// Describe is the rule in one line ("sunset +15min -> away (every day)").
func Describe(r Rule) string {
	when := r.Time
	if r.Type != "clock" {
		when = r.Event
		if r.OffsetMinutes != 0 {
			when += fmt.Sprintf(" %+dmin", r.OffsetMinutes)
		}
	}
	days := "every day"
	if len(r.Days) != 7 {
		var names []string
		for _, d := range r.Days {
			names = append(names, DayNames[d])
		}
		days = strings.Join(names, ",")
	}
	return fmt.Sprintf("%s -> %s (%s)", when, r.Action, days)
}

func (s *Scheduler) apply(action, why string) bool {
	ok, msg, v := s.Scenes.Take(s.Scenes.Resolve(action))
	if !ok {
		s.log("%s: ignored - %s", why, msg)
		return false
	}
	s.log("%s: %s", why, msg)
	if s.Event != nil {
		level := "warn"
		if v.Program == "live" {
			level = "info"
		}
		s.Event("schedule", fmt.Sprintf("Scheduled: %s (%s)", v.ProgramName, why), level)
	}
	return true
}

type due struct {
	when time.Time
	rule Rule
}

// TickOnce is one evaluation pass; it returns the action applied, or "".
func (s *Scheduler) TickOnce(ctx context.Context) string {
	now := s.now()
	st := s.Load()
	if !st.Enabled {
		return ""
	}
	nowTS := float64(now.UnixNano()) / 1e9
	sinceTS := st.LastTick
	if sinceTS == 0 {
		sinceTS = nowTS - DueWindow.Seconds()
	}
	sinceTS = max(sinceTS, nowTS-DueWindow.Seconds())
	since := time.Unix(0, int64(sinceTS*1e9))
	var fired []due
	for _, r := range st.Rules {
		if !r.Enabled {
			continue
		}
		if when, ok := s.LastFire(ctx, r, now, 2); ok && when.After(since) {
			fired = append(fired, due{when, r})
		}
	}
	sort.SliceStable(fired, func(i, j int) bool { return fired[i].when.Before(fired[j].when) })
	st.LastTick = nowTS
	_ = s.save(st)
	if len(fired) == 0 {
		return ""
	}
	// Several due in one window: the newest wins (the latest wish).
	last := fired[len(fired)-1]
	s.apply(last.rule.Action, fmt.Sprintf("rule '%s' at %s", Describe(last.rule), last.when.Format("15:04")))
	return last.rule.Action
}

// Reconcile puts the air back where the schedule says after a restart
// (a restart at 2am must not come back on camera after an 11pm "away").
func (s *Scheduler) Reconcile(ctx context.Context) string {
	now := s.now()
	st := s.Load()
	if !st.Enabled || !st.ApplyOnStart {
		return ""
	}
	var best *due
	for _, r := range st.Rules {
		if !r.Enabled {
			continue
		}
		if when, ok := s.LastFire(ctx, r, now, 8); ok && (best == nil || when.After(best.when)) {
			best = &due{when, r}
		}
	}
	if best == nil || s.Scenes.Load().Program == s.Scenes.Resolve(best.rule.Action) {
		return ""
	}
	s.apply(best.rule.Action, fmt.Sprintf("restart reconcile - '%s' fired %s", Describe(best.rule), best.when.Format("Mon 15:04")))
	return best.rule.Action
}

// Status is the store plus computed next-fire times, for the WebUI.
func (s *Scheduler) Status(ctx context.Context) map[string]any {
	now := s.now()
	st := s.Load()
	view := s.Scenes.View()
	rules := []map[string]any{}
	var next map[string]any
	for _, r := range st.Rules {
		target := s.Scenes.Resolve(r.Action)
		name := r.Action
		_, known := view.Scenes[target]
		if target == "live" {
			name = "Camera"
		} else if known {
			name = view.Scenes[target].Name
		}
		var nf any
		if r.Enabled {
			if when, ok := s.NextFire(ctx, r, now, 8); ok {
				nf = when.Format("2006-01-02T15:04")
			}
		}
		row := map[string]any{"id": r.ID, "enabled": r.Enabled, "type": r.Type, "action": r.Action,
			"offset_minutes": r.OffsetMinutes, "days": r.Days, "event": r.Event, "time": r.Time,
			"action_name": name, "action_valid": target == "live" || known, "summary": Describe(r), "next_fire": nf}
		rules = append(rules, row)
		if nf != nil && (next == nil || nf.(string) < next["next_fire"].(string)) {
			next = row
		}
	}
	_, _, sunOK := s.SunTimes(ctx, midnight(now))
	return map[string]any{"enabled": st.Enabled, "apply_on_start": st.ApplyOnStart, "rules": rules,
		"next": next, "sun_available": sunOK}
}

// Run reconciles once, then ticks every 30 s until ctx ends (a bad rule
// never stops the loop).
func (s *Scheduler) Run(ctx context.Context) {
	s.log("scene scheduler running (tick %ds)", int(Tick.Seconds()))
	s.Reconcile(ctx)
	t := time.NewTicker(Tick)
	defer t.Stop()
	for {
		s.TickOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
