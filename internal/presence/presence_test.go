package presence

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
)

func setup(t *testing.T, rules string) (*Engine, func(states map[string]string)) {
	dir := t.TempDir()
	lib := &scenes.Library{Dir: dir}
	if _, err := lib.Init(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "presence_rules.json"), []byte(rules), 0o644)
	os.WriteFile(filepath.Join(dir, "audio_mode"), []byte("unmuted"), 0o644)
	e := &Engine{Dir: dir, Scenes: lib, Now: func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local) }}
	setStates := func(states map[string]string) {
		var parts []string
		for k, v := range states {
			parts = append(parts, fmt.Sprintf("%q:{\"state\":%q}", k, v))
		}
		os.WriteFile(e.HAStateFile(), []byte(`{"updated":1,"entities":{`+strings.Join(parts, ",")+`}}`), 0o644)
	}
	return e, setStates
}

func TestEngageReleaseAndSuspend(t *testing.T) {
	e, set := setup(t, `{"enabled":true,"rules":[{"name":"Nobody home","people":["person.bob","person.ann","Bad Id"],
		"people_mode":"all_away","scene":"away","audio":"music"}]}`)
	set(map[string]string{"person.bob": "home", "person.ann": "not_home"})
	if e.Tick() != nil {
		t.Fatal("bob is home")
	}
	set(map[string]string{"person.bob": "not_home", "person.ann": "unavailable"}) // ann's phone died: excluded
	eng := e.Tick()
	if eng == nil || e.Scenes.Load().Program != "away" || e.currentAudio() != "music" || eng.SavedAudio != "unmuted" {
		t.Fatalf("%+v %s %s", eng, e.Scenes.Load().Program, e.currentAudio())
	}
	if len(e.Load().Rules[0].People) != 2 {
		t.Error("bad entity id kept")
	}
	set(map[string]string{"person.bob": "home"})
	if e.Tick() != nil || e.Scenes.Load().Program != "live" || e.currentAudio() != "unmuted" {
		t.Fatal("release should restore camera and audio")
	}
	// Engaged again, then the operator takes another card: the rule stands down
	set(map[string]string{"person.bob": "not_home"})
	e.Tick()
	e.Scenes.Take("closed")
	if e.Tick() != nil || e.Scenes.Load().Program != "closed" {
		t.Fatal("manual take must win")
	}
	if _, s := e.LoadRuntime().Suspended["p0"]; !s {
		t.Fatal("rule should be suspended")
	}
	e.Tick()
	if e.Scenes.Load().Program != "closed" {
		t.Fatal("suspended rule re-engaged")
	}
	// Condition changes (someone home, then away again): it resumes
	set(map[string]string{"person.bob": "home"})
	e.Tick()
	set(map[string]string{"person.bob": "not_home"})
	if e.Tick() == nil || e.Scenes.Load().Program != "away" {
		t.Fatal("rule should resume after its condition changed")
	}
	st := e.Status()
	row := st["rules"].([]map[string]any)[0]
	if row["engaged"] != true || row["detail"] != "1 of 1 away" || row["scene_name"] != "Away" || st["ha_cache_present"] != true {
		t.Fatalf("%+v", row)
	}
	// Switching the feature off releases, back to what was on before it
	// engaged (the operator's "closed" card)
	os.WriteFile(e.RulesFile(), []byte(`{"enabled":false,"rules":[]}`), 0o644)
	e.Tick()
	if e.Scenes.Load().Program != "closed" || e.LoadRuntime().Engaged != nil {
		t.Fatal("switch-off should release")
	}
}

func TestWindowAndGate(t *testing.T) {
	r := Rule{Start: "2025-11-15", End: "2025-03-01", Yearly: true}
	for d, want := range map[string]bool{"2026-12-03": true, "2026-02-10": true, "2026-06-01": false} {
		day, _ := time.Parse("2006-01-02", d)
		if ok, why := windowOK(r, day); ok != want || why != "Nov 15-Mar 01 yearly" {
			t.Errorf("%s: %v %q", d, ok, why)
		}
	}
	on, off := "on", "off"
	r = Rule{PeopleMode: "ignore", GateEntity: "input_boolean.cottage_open"}
	if ok, _ := Condition(r, map[string]*string{"input_boolean.cottage_open": &on}, time.Now()); !ok {
		t.Error("gate on")
	}
	if ok, why := Condition(r, map[string]*string{"input_boolean.cottage_open": &off}, time.Now()); ok || why != "people not considered · input_boolean.cottage_open is off" {
		t.Error(why)
	}
	if _, ok := CleanRule(map[string]any{"name": "x"}, 0); ok {
		t.Error("rule without action accepted")
	}
}
