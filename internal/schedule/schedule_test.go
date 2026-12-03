package schedule

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sun"
)

func setup(t *testing.T, store string) (*Scheduler, *time.Time) {
	dir := t.TempDir()
	lib := &scenes.Library{Dir: dir}
	if _, err := lib.Init(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "scene_schedule.json"), []byte(store), 0o644)
	// No network: the sun lookup fails and the cached times are used
	os.WriteFile(filepath.Join(dir, "sun_times.json"), []byte(`{"date":"2026-11-30","sunrise":"2026-11-30T07:20","sunset":"2026-11-30T16:45"}`), 0o644)
	now := time.Date(2026, 12, 3, 22, 59, 0, 0, time.Local) // a Thursday
	s := &Scheduler{Dir: dir, Scenes: lib, Now: func() time.Time { return now },
		Sun: &sun.Resolver{Dir: dir, BaseURL: "http://127.0.0.1:1/x"}}
	return s, &now
}

func TestClockRuleFiresOnceAtItsMoment(t *testing.T) {
	s, now := setup(t, `{"enabled":true,"rules":[{"type":"clock","time":"23:00","action":"away"},
		{"type":"clock","time":"7:5","action":"live","days":[0,1,2,3,4]}]}`)
	ctx := context.Background()
	if got := s.TickOnce(ctx); got != "" {
		t.Fatalf("fired early: %q", got)
	}
	*now = now.Add(90 * time.Second)
	if got := s.TickOnce(ctx); got != "away" || s.Scenes.Load().Program != "away" {
		t.Fatalf("got %q, program %s", got, s.Scenes.Load().Program)
	}
	// The operator takes the camera back: the scheduler does not fight it
	s.Scenes.Take("live")
	*now = now.Add(30 * time.Second)
	if got := s.TickOnce(ctx); got != "" || s.Scenes.Load().Program != "live" {
		t.Fatalf("re-fired: %q", got)
	}
	st := s.Load()
	if st.Rules[1].Time != "07:05" || len(st.Rules[1].Days) != 5 || !st.ApplyOnStart {
		t.Fatalf("%+v", st)
	}
	// A restart later that night: reconcile puts the away card back
	*now = now.Add(3 * time.Hour)
	if got := s.Reconcile(ctx); got != "away" {
		t.Fatalf("reconcile %q", got)
	}
	if got := s.Reconcile(ctx); got != "" {
		t.Fatal("already correct, should leave it")
	}
}

func TestSunRuleUsesCachedTimes(t *testing.T) {
	s, now := setup(t, `{"enabled":true,"rules":[{"type":"sun","event":"sunset","offset_minutes":"15","action":"closed","enabled":null}]}`)
	ctx := context.Background()
	if s.Load().Rules[0].Enabled {
		t.Fatal("explicit null is disabled, as in Python")
	}
	data, _ := json.Marshal(map[string]any{"enabled": true, "rules": []any{map[string]any{"type": "sun", "event": "sunset", "offset_minutes": 15, "action": "closed"}}})
	var raw map[string]any
	json.Unmarshal(data, &raw)
	s.SaveRaw(raw)
	*now = time.Date(2026, 12, 3, 17, 1, 0, 0, time.Local)
	if got := s.TickOnce(ctx); got != "closed" {
		t.Fatalf("sunset+15 (17:00) should be due: %q", got)
	}
	st := s.Status(ctx)
	rules := st["rules"].([]map[string]any)
	if rules[0]["summary"] != "sunset +15min -> closed (every day)" || rules[0]["next_fire"] != "2026-12-04T17:00" ||
		rules[0]["action_name"] != "Closed For The Season" || st["sun_available"] != true {
		t.Fatalf("%+v", st)
	}
}

func TestDisabledDoesNothing(t *testing.T) {
	s, _ := setup(t, `{"enabled":false,"rules":[{"type":"clock","time":"22:58","action":"away"}]}`)
	if s.TickOnce(context.Background()) != "" || s.Reconcile(context.Background()) != "" {
		t.Fatal("disabled scheduler acted")
	}
	if _, ok := CleanRule(map[string]any{"type": "clock", "time": "noon", "action": "x"}, 0); ok {
		t.Error("bad time accepted")
	}
}
