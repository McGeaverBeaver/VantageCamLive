package homeassistant

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
)

const token = "tok123"

var states = []map[string]any{
	{"entity_id": "person.bob", "state": "home", "last_changed": "2026-12-03T10:00:00+00:00",
		"attributes": map[string]any{"friendly_name": "Bob"}},
	{"entity_id": "sensor.noise", "state": "12"},
	{"entity_id": "input_boolean.guests", "state": "off", "attributes": map[string]any{}},
}

type fakeHA struct {
	srv       *httptest.Server
	mu        sync.Mutex
	fired     []string
	payloads  []map[string]any
	noWS      bool
	push      chan map[string]any
	wsAccepts atomic.Int32
}

func newFakeHA(t *testing.T) *fakeHA {
	f := &fakeHA{push: make(chan map[string]any, 4)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/websocket" {
			if f.noWS {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			f.websocket(t, w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/api/":
			w.Write([]byte(`{"message":"API running."}`))
		case r.URL.Path == "/api/config":
			w.Write([]byte(`{"version":"2026.12.0"}`))
		case r.URL.Path == "/api/states":
			json.NewEncoder(w).Encode(states)
		case strings.HasPrefix(r.URL.Path, "/api/events/"):
			var p map[string]any
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.fired = append(f.fired, strings.TrimPrefix(r.URL.Path, "/api/events/"))
			f.payloads = append(f.payloads, p)
			f.mu.Unlock()
			w.Write([]byte(`{"message":"Event fired."}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHA) websocket(t *testing.T, w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	f.wsAccepts.Add(1)
	ctx := r.Context()
	send := func(v any) { raw, _ := json.Marshal(v); c.Write(ctx, websocket.MessageText, raw) }
	recv := func() map[string]any {
		_, raw, err := c.Read(ctx)
		if err != nil {
			return nil
		}
		var m map[string]any
		json.Unmarshal(raw, &m)
		return m
	}
	send(map[string]any{"type": "auth_required", "ha_version": "2026.12.0"})
	auth := recv()
	if auth["access_token"] != token {
		send(map[string]any{"type": "auth_invalid", "message": "Invalid access token"})
		return
	}
	send(map[string]any{"type": "auth_ok", "ha_version": "2026.12.0"})
	if m := recv(); m["type"] != "get_states" {
		t.Errorf("first request %v", m)
	}
	if m := recv(); m["type"] != "subscribe_events" || m["event_type"] != "state_changed" {
		t.Errorf("second request %v", m)
	}
	send(map[string]any{"id": 1, "type": "result", "success": true, "result": states})
	send(map[string]any{"id": 2, "type": "result", "success": true, "result": nil})
	go func() { // keep reading so pings are answered
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case ns := <-f.push:
			send(map[string]any{"id": 2, "type": "event", "event": map[string]any{
				"event_type": "state_changed", "data": map[string]any{"entity_id": ns["entity_id"], "new_state": ns}}})
		}
	}
}

func bridge(t *testing.T, f *fakeHA) (*Bridge, *atomic.Int32) {
	dir := t.TempDir()
	var ticks atomic.Int32
	cfg := configFrom(func(k string) (string, bool) {
		if k == "HA_URL" {
			return f.srv.URL + "/", true
		}
		return "", false
	}, " "+token+" ")
	return &Bridge{Cfg: cfg, Dir: dir, Events: &events.Log{File: filepath.Join(dir, "events.jsonl")},
		Tick: func() { ticks.Add(1) }}, &ticks
}

func readJSON(t *testing.T, path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func waitFor(t *testing.T, what string, ok func() bool) {
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConfigDefaults(t *testing.T) {
	c := configFrom(func(string) (string, bool) { return "", false }, "")
	if c.Configured() || !c.VerifyTLS || !c.Events || c.EventPrefix != "vantagecam" || len(c.Domains) != 9 {
		t.Fatalf("%+v", c)
	}
	c = configFrom(func(k string) (string, bool) {
		return map[string]string{"HA_EVENT_PREFIX": "  ", "HA_DOMAINS": "person, ,zone", "HA_EVENTS": "FALSE"}[k], true
	}, "x")
	if c.EventPrefix != "vantagecam" || len(c.Domains) != 2 || c.Events {
		t.Fatalf("%+v", c)
	}
}

func TestWebsocketCachesAndTicks(t *testing.T) {
	f := newFakeHA(t)
	b, ticks := bridge(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	waitFor(t, "initial states", func() bool { return b.Status().EntityCount == 2 && ticks.Load() >= 1 })

	st := readJSON(t, b.StatusFile())
	if st["connected"] != true || st["mode"] != "websocket" || st["ha_version"] != "2026.12.0" || st["configured"] != true {
		t.Fatalf("%v", st)
	}
	ents := readJSON(t, b.StateFile())["entities"].(map[string]any)
	if bob := ents["person.bob"].(map[string]any); bob["name"] != "Bob" || bob["state"] != "home" {
		t.Fatalf("%v", ents)
	}
	if g := ents["input_boolean.guests"].(map[string]any); g["name"] != "input_boolean.guests" || g["changed"] != nil {
		t.Fatalf("%v", g)
	}
	if _, ok := ents["sensor.noise"]; ok {
		t.Fatal("sensors are not cached")
	}

	before := ticks.Load()
	f.push <- map[string]any{"entity_id": "sensor.noise", "state": "40"}
	f.push <- map[string]any{"entity_id": "person.bob", "state": "not_home", "attributes": map[string]any{"friendly_name": "Bob"}}
	waitFor(t, "state change", func() bool {
		e := readJSON(t, b.StateFile())["entities"].(map[string]any)
		return e["person.bob"].(map[string]any)["state"] == "not_home"
	})
	if got := ticks.Load() - before; got != 1 {
		t.Fatalf("ticks for one wanted change: %d", got)
	}
	if b.Status().LastEvent == nil {
		t.Fatal("last_event")
	}
}

func TestEventsForwardedWithoutReplay(t *testing.T) {
	f := newFakeHA(t)
	b, _ := bridge(t, f)
	b.Events.Record("boot", "old news", "info") // before start: never sent
	b.Now = func() time.Time { return time.Now().Add(2 * time.Second) }
	b.init()
	b.Now = nil
	b.setStatus(func(s *Status) { s.Connected = true })
	b.ForwardNew(context.Background())
	if len(f.fired) != 0 {
		t.Fatalf("replayed %v", f.fired)
	}
	// An event in the future of the start time is forwarded once.
	b.Events.Now = func() time.Time { return time.Now().Add(5 * time.Second) }
	b.Events.Record("camera_down", "Camera stopped answering", "error")
	b.ForwardNew(context.Background())
	b.ForwardNew(context.Background())
	if strings.Join(f.fired, ",") != "vantagecam_camera_down,vantagecam_event" {
		t.Fatalf("%v", f.fired)
	}
	if p := f.payloads[0]; p["type"] != "camera_down" || p["level"] != "error" || p["message"] != "Camera stopped answering" {
		t.Fatalf("%v", p)
	}
	if b.Status().EventsSent != 1 || readJSON(t, b.StatusFile())["events_sent"] != 1.0 {
		t.Fatal("counter")
	}
}

func TestTestConnection(t *testing.T) {
	f := newFakeHA(t)
	b, _ := bridge(t, f)
	if r := TestConnection(context.Background(), b.Cfg, nil); !r.OK || r.Message != "API running." || r.Version != "2026.12.0" {
		t.Fatalf("%+v", r)
	}
	bad := b.Cfg
	bad.Token = "nope"
	if r := TestConnection(context.Background(), bad, nil); r.OK || !strings.Contains(r.Message, "(401)") {
		t.Fatalf("%+v", r)
	}
	bad.URL = "http://127.0.0.1:1"
	if r := TestConnection(context.Background(), bad, nil); r.OK || !strings.HasPrefix(r.Message, "cannot reach http://127.0.0.1:1: ") {
		t.Fatalf("%+v", r)
	}
	if r := TestConnection(context.Background(), Config{}, nil); r.Message != "HA_URL and HA_TOKEN are not both set" {
		t.Fatal(r.Message)
	}
}

func TestRejectedTokenOverWebsocket(t *testing.T) {
	f := newFakeHA(t)
	b, _ := bridge(t, f)
	b.Cfg.Token = "wrong"
	if err := b.websocketSession(context.Background()); err != ErrRejected {
		t.Fatalf("%v", err)
	}
}

func TestRESTFallback(t *testing.T) {
	f := newFakeHA(t)
	f.noWS = true
	b, ticks := bridge(t, f)
	if err := b.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := b.Status()
	if !st.Connected || *st.Mode != "rest" || st.HAVersion != "2026.12.0" || st.EntityCount != 2 || ticks.Load() != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestNotConfiguredWritesStatus(t *testing.T) {
	b := &Bridge{Dir: t.TempDir()}
	b.Run(context.Background())
	st := readJSON(t, b.StatusFile())
	if st["configured"] != false || st["connected"] != false || st["mode"] != nil {
		t.Fatalf("%v", st)
	}
}

func TestPanickingTickIsContained(t *testing.T) {
	var logged string
	b := &Bridge{Tick: func() { panic("boom") }, Logf: func(s string) { logged = s }}
	b.tickSafely("test")
	if !strings.Contains(logged, "presence tick failed (test): boom") {
		t.Fatal(logged)
	}
}
