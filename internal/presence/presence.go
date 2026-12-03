// Package presence lets VantageCam react to who is home, from Home
// Assistant's person entities. A rule is a condition (people, an optional
// gate entity, an optional date window) and an action (a scene and/or an
// audio mode). Rules are state-driven: while the condition holds the action
// holds, and when it stops VantageCam puts back what was on before. A manual
// take while a rule is engaged suspends it until its condition next changes.
// The first true rule in list order wins. A port of presence_rules.py with
// the same presence_rules.json and presence_runtime.json.
package presence

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
)

// Limits and choices.
const MaxRules = 30

var (
	peopleModes = []string{"any_home", "all_home", "all_away", "ignore"}
	audioModes  = []string{"", "muted", "unmuted", "music"}
)

func in(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// unknown: a tracker that is unavailable is neither home nor away (a dead
// phone must not fire an all_away rule).
func unknown(s *string) bool {
	return s == nil || *s == "" || *s == "unknown" || *s == "unavailable"
}

// Rule is one presence rule.
type Rule struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Enabled    bool     `json:"enabled"`
	People     []string `json:"people"`
	PeopleMode string   `json:"people_mode"`
	GateEntity string   `json:"gate_entity"`
	Start      string   `json:"start"`
	End        string   `json:"end"`
	Yearly     bool     `json:"yearly"`
	Scene      string   `json:"scene"`
	Audio      string   `json:"audio"`
}

// Store is presence_rules.json.
type Store struct {
	Enabled bool   `json:"enabled"`
	Rules   []Rule `json:"rules"`
}

// Applied is what an engaged rule changed.
type Applied struct {
	Program *string `json:"program"`
	Audio   *string `json:"audio"`
}

// Engaged is the rule currently holding the air.
type Engaged struct {
	Rule         string  `json:"rule"`
	Since        float64 `json:"since"`
	SavedProgram string  `json:"saved_program"`
	SavedAudio   string  `json:"saved_audio"`
	Applied      Applied `json:"applied"`
}

// Runtime is presence_runtime.json: what the engine did, so a restart does
// not forget what it saved before engaging.
type Runtime struct {
	Engaged   *Engaged           `json:"engaged"`
	Suspended map[string]float64 `json:"suspended"`
	Last      map[string]bool    `json:"last"`
}

func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if !x {
			return ""
		}
		return "True"
	case float64:
		if x == 0 {
			return ""
		}
		return fmt.Sprint(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func cleanDate(v any) string {
	s := strings.TrimSpace(pyStr(v))
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return ""
	}
	return s
}

func okPart(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// CleanEntity accepts domain.object_id and nothing else.
func CleanEntity(v any) string {
	s := strings.ToLower(strings.TrimSpace(pyStr(v)))
	if s == "" || !strings.Contains(s, ".") || len(s) > 120 {
		return ""
	}
	d, o, _ := strings.Cut(s, ".")
	if okPart(d) && okPart(o) {
		return s
	}
	return ""
}

func truthy(v any, def bool, present bool) bool {
	if !present {
		return def
	}
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	}
	return true
}

func truncRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// CleanRule validates one rule (nil when it has no action).
func CleanRule(raw any, index int) (Rule, bool) {
	r, ok := raw.(map[string]any)
	if !ok {
		return Rule{}, false
	}
	var people []string
	if list, ok := r["people"].([]any); ok {
		for _, p := range list {
			if e := CleanEntity(p); e != "" {
				people = append(people, e)
			}
		}
	}
	if len(people) > 20 {
		people = people[:20]
	}
	if people == nil {
		people = []string{}
	}
	mode, _ := r["people_mode"].(string)
	if !in(peopleModes, mode) {
		mode = "any_home"
	}
	scene := strings.ToLower(strings.TrimSpace(pyStr(r["scene"])))
	audio, _ := r["audio"].(string)
	if !in(audioModes, audio) {
		audio = ""
	}
	if scene == "" && audio == "" {
		return Rule{}, false // a rule with no action does nothing
	}
	id := truncRunes(pyStr(r["id"]), 40)
	if id == "" {
		id = fmt.Sprintf("p%d", index)
	}
	name := strings.TrimSpace(truncRunes(pyStr(r["name"]), 60))
	if name == "" {
		name = fmt.Sprintf("Rule %d", index+1)
	}
	en, hasEn := r["enabled"]
	yr, hasYr := r["yearly"]
	return Rule{ID: id, Name: name, Enabled: truthy(en, true, hasEn), People: people, PeopleMode: mode,
		GateEntity: CleanEntity(r["gate_entity"]), Start: cleanDate(r["start"]), End: cleanDate(r["end"]),
		Yearly: truthy(yr, true, hasYr), Scene: scene, Audio: audio}, true
}

func fromRaw(data map[string]any) Store {
	en, has := data["enabled"]
	st := Store{Enabled: truthy(en, false, has), Rules: []Rule{}}
	list, _ := data["rules"].([]any)
	for i, raw := range list {
		if c, ok := CleanRule(raw, i); ok {
			st.Rules = append(st.Rules, c)
		}
		if len(st.Rules) >= MaxRules {
			break
		}
	}
	return st
}

// Engine evaluates the rules against Home Assistant's cached states.
type Engine struct {
	Dir    string
	Scenes *scenes.Library
	Logf   func(string)
	Event  func(typ, msg, level string)
	Now    func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) p(n string) string { return filepath.Join(e.Dir, n) }

// Files.
func (e *Engine) RulesFile() string   { return e.p("presence_rules.json") }
func (e *Engine) RuntimeFile() string { return e.p("presence_runtime.json") }
func (e *Engine) HAStateFile() string { return e.p("ha_state.json") }
func (e *Engine) audioFile() string   { return e.p("audio_mode") }

func loadMap(path string) map[string]any {
	var m map[string]any
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &m)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return render.WriteFileAtomic(path, data)
}

// Load reads the rules.
func (e *Engine) Load() Store { return fromRaw(loadMap(e.RulesFile())) }

// SaveRaw validates and stores what the WebUI sent.
func (e *Engine) SaveRaw(data map[string]any) (Store, error) {
	st := fromRaw(data)
	return st, writeJSON(e.RulesFile(), st)
}

// LoadRuntime reads the engine's memory.
func (e *Engine) LoadRuntime() Runtime {
	var rt Runtime
	if data, err := os.ReadFile(e.RuntimeFile()); err == nil {
		_ = json.Unmarshal(data, &rt)
	}
	if rt.Suspended == nil {
		rt.Suspended = map[string]float64{}
	}
	if rt.Last == nil {
		rt.Last = map[string]bool{}
	}
	return rt
}

func (e *Engine) saveRuntime(rt Runtime) { _ = writeJSON(e.RuntimeFile(), rt) }

// HAStates is entity_id -> state from the bridge's cache (ha_state.json).
func (e *Engine) HAStates() map[string]*string {
	out := map[string]*string{}
	ents, _ := loadMap(e.HAStateFile())["entities"].(map[string]any)
	for id, v := range ents {
		var s any = v
		if m, ok := v.(map[string]any); ok {
			s = m["state"]
		}
		if str, ok := s.(string); ok {
			out[id] = &str
		} else {
			out[id] = nil
		}
	}
	return out
}

// HACacheAge is the age of the HA state cache in seconds (nil without one).
func (e *Engine) HACacheAge() *float64 {
	u, ok := loadMap(e.HAStateFile())["updated"].(float64)
	if !ok {
		u = 0
	}
	age := float64(e.now().UnixNano())/1e9 - u
	return &age
}

// ---- evaluation --------------------------------------------------------------

func peopleOK(r Rule, states map[string]*string) (bool, string) {
	if r.PeopleMode == "ignore" {
		return true, "people not considered"
	}
	if len(r.People) == 0 {
		return false, "no people selected"
	}
	known := map[string]string{}
	for _, p := range r.People {
		if s := states[p]; !unknown(s) {
			known[p] = *s
		}
	}
	if len(known) == 0 {
		return false, "no tracker is reporting"
	}
	home := 0
	for _, s := range known {
		if s == "home" {
			home++
		}
	}
	away, n := len(known)-home, len(known)
	switch r.PeopleMode {
	case "any_home":
		return home > 0, fmt.Sprintf("%d of %d home", home, n)
	case "all_home":
		return home == n, fmt.Sprintf("%d of %d home", home, n)
	case "all_away":
		return away == n, fmt.Sprintf("%d of %d away", away, n)
	}
	return false, "unknown mode"
}

func gateOK(r Rule, states map[string]*string) (bool, string) {
	if r.GateEntity == "" {
		return true, ""
	}
	s := states[r.GateEntity]
	if unknown(s) {
		what := "missing"
		if s != nil && *s != "" {
			what = *s
		}
		return false, fmt.Sprintf("%s is %s", r.GateEntity, what)
	}
	return *s == "on", fmt.Sprintf("%s is %s", r.GateEntity, *s)
}

func windowOK(r Rule, today time.Time) (bool, string) {
	if r.Start == "" && r.End == "" {
		return true, ""
	}
	if r.Yearly && r.Start != "" && r.End != "" {
		s, _ := time.Parse("2006-01-02", r.Start)
		e, _ := time.Parse("2006-01-02", r.End)
		md := int(today.Month())*100 + today.Day()
		sm, em := int(s.Month())*100+s.Day(), int(e.Month())*100+e.Day()
		inside := sm <= md && md <= em
		if sm > em { // a season may wrap the year end (Nov -> Mar)
			inside = md >= sm || md <= em
		}
		return inside, fmt.Sprintf("%s-%s yearly", s.Format("Jan 02"), e.Format("Jan 02"))
	}
	t := today.Format("2006-01-02")
	if r.Start != "" && t < r.Start {
		return false, "starts " + r.Start
	}
	if r.End != "" && t > r.End {
		return false, "ended " + r.End
	}
	or := func(s string) string {
		if s == "" {
			return "..."
		}
		return s
	}
	return true, fmt.Sprintf("%s to %s", or(r.Start), or(r.End))
}

// Condition is whether one rule holds, with a human explanation.
func Condition(r Rule, states map[string]*string, today time.Time) (bool, string) {
	p, pw := peopleOK(r, states)
	g, gw := gateOK(r, states)
	w, ww := windowOK(r, today)
	var parts []string
	for _, s := range []string{pw, gw, ww} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return p && g && w, strings.Join(parts, " · ")
}

// ---- actions -------------------------------------------------------------------

func (e *Engine) currentAudio() string {
	data, _ := os.ReadFile(e.audioFile())
	if v := strings.TrimSpace(string(data)); v == "muted" || v == "unmuted" || v == "music" {
		return v
	}
	return "muted"
}

// setAudio writes audio_mode; the engine relaunches the encoder on change.
func (e *Engine) setAudio(mode string) bool {
	if mode != "muted" && mode != "unmuted" && mode != "music" {
		return false
	}
	return render.WriteFileAtomic(e.audioFile(), []byte(mode)) == nil
}

func (e *Engine) record(msg, level string) {
	if e.Logf != nil {
		e.Logf("[Presence] " + msg)
	}
	if e.Event != nil {
		e.Event("presence", msg, level)
	}
}

func (e *Engine) engage(r Rule, rt *Runtime) {
	beforeProgram, beforeAudio := e.Scenes.Load().Program, e.currentAudio()
	var applied Applied
	var what []string
	if r.Scene != "" {
		target := e.Scenes.Resolve(r.Scene)
		if ok, msg, _ := e.Scenes.Take(target); ok {
			applied.Program = &target
			what = append(what, strings.TrimRight(msg, "."))
		}
	}
	if r.Audio != "" && r.Audio != beforeAudio && e.setAudio(r.Audio) {
		a := r.Audio
		applied.Audio = &a
		what = append(what, "audio -> "+a)
	}
	rt.Engaged = &Engaged{Rule: r.ID, Since: float64(e.now().UnixNano()) / 1e9, SavedProgram: beforeProgram,
		SavedAudio: beforeAudio, Applied: applied}
	level := "info"
	if applied.Program != nil && *applied.Program != "live" {
		level = "warn"
	}
	desc := strings.Join(what, "; ")
	if desc == "" {
		desc = "nothing to change"
	}
	e.record(fmt.Sprintf("'%s' engaged: %s", r.Name, desc), level)
}

func (e *Engine) release(rt *Runtime, why string) {
	eng := rt.Engaged
	var what []string
	if eng != nil {
		// Only put back what we changed AND nobody touched since: if the
		// program moved on, someone chose it.
		if p := eng.Applied.Program; p != nil && e.Scenes.Load().Program == *p {
			saved := eng.SavedProgram
			if saved == "" {
				saved = "live"
			}
			if ok, msg, _ := e.Scenes.Take(saved); ok {
				what = append(what, strings.TrimRight(msg, "."))
			}
		}
		if a := eng.Applied.Audio; a != nil && e.currentAudio() == *a {
			saved := eng.SavedAudio
			if saved == "" {
				saved = "muted"
			}
			if saved != *a && e.setAudio(saved) {
				what = append(what, "audio -> "+saved)
			}
		}
	}
	rt.Engaged = nil
	desc := strings.Join(what, "; ")
	if desc == "" {
		desc = "nothing to restore"
	}
	e.record(fmt.Sprintf("released (%s): %s", why, desc), "info")
}

// Tick is one evaluation; it only acts on transitions, so it is safe to
// call often.
func (e *Engine) Tick() *Engaged {
	st := e.Load()
	rt := e.LoadRuntime()
	if !st.Enabled {
		if rt.Engaged != nil {
			e.release(&rt, "presence rules switched off")
			e.saveRuntime(rt)
		}
		return nil
	}
	states := e.HAStates()
	today := e.now()
	rules := map[string]Rule{}
	truth := map[string]bool{}
	for _, r := range st.Rules {
		if r.Enabled {
			rules[r.ID] = r
			truth[r.ID], _ = Condition(r, states, today)
		}
	}
	// A suspension ends when that rule's condition changes value.
	for id, was := range rt.Last {
		if t, ok := truth[id]; ok && t != was {
			delete(rt.Suspended, id)
		}
	}
	rt.Last = truth
	if eng := rt.Engaged; eng != nil {
		r, ok := rules[eng.Rule]
		switch {
		case !ok:
			e.release(&rt, "rule removed")
		case !truth[eng.Rule]:
			e.release(&rt, "condition no longer true")
		default:
			// Still true. Did someone take something else meanwhile?
			a := eng.Applied
			moved := (a.Program != nil && e.Scenes.Load().Program != *a.Program) ||
				(a.Audio != nil && e.currentAudio() != *a.Audio)
			if moved {
				rt.Suspended[eng.Rule] = float64(e.now().UnixNano()) / 1e9
				rt.Engaged = nil
				e.record(fmt.Sprintf("'%s' stood down - something else was taken to air; it resumes when its condition next changes", r.Name), "info")
			}
		}
	}
	if rt.Engaged == nil {
		for _, r := range st.Rules { // first true, un-suspended rule wins
			if !r.Enabled || !truth[r.ID] {
				continue
			}
			if _, s := rt.Suspended[r.ID]; s {
				continue
			}
			e.engage(r, &rt)
			break
		}
	}
	e.saveRuntime(rt)
	return rt.Engaged
}

// Status is the rules with their live evaluation, for the WebUI.
func (e *Engine) Status() map[string]any {
	st := e.Load()
	rt := e.LoadRuntime()
	states := e.HAStates()
	today := e.now()
	view := e.Scenes.View()
	rows := []map[string]any{}
	for _, r := range st.Rules {
		ok, why := Condition(r, states, today)
		target := ""
		if r.Scene != "" {
			target = e.Scenes.Resolve(r.Scene)
		}
		sc, known := view.Scenes[target]
		name := r.Scene
		if target == "live" {
			name = "Camera"
		} else if known {
			name = sc.Name
		}
		ps := map[string]*string{}
		for _, p := range r.People {
			ps[p] = states[p]
		}
		_, suspended := rt.Suspended[r.ID]
		rows = append(rows, map[string]any{"id": r.ID, "name": r.Name, "enabled": r.Enabled, "people": r.People,
			"people_mode": r.PeopleMode, "gate_entity": r.GateEntity, "start": r.Start, "end": r.End,
			"yearly": r.Yearly, "scene": r.Scene, "audio": r.Audio,
			"condition_true": ok, "detail": why, "engaged": rt.Engaged != nil && rt.Engaged.Rule == r.ID,
			"suspended": suspended, "scene_name": name,
			"scene_valid": r.Scene == "" || target == "live" || known, "people_states": ps})
	}
	var age any
	if a := e.HACacheAge(); a != nil {
		age = int(*a + 0.5)
	}
	var eng any
	if rt.Engaged != nil {
		eng = rt.Engaged
	}
	return map[string]any{"enabled": st.Enabled, "rules": rows, "engaged": eng,
		"ha_cache_age": age, "ha_cache_present": len(states) > 0}
}
