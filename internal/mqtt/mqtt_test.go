package mqtt

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
)

type pubMsg struct {
	topic, payload string
	retain         bool
}

type fakePub struct{ msgs []pubMsg }

func (f *fakePub) Publish(topic string, qos byte, retain bool, payload string) {
	f.msgs = append(f.msgs, pubMsg{topic, payload, retain})
}

func (f *fakePub) take() []pubMsg { m := f.msgs; f.msgs = nil; return m }

func (f *fakePub) topics() string {
	var t []string
	for _, m := range f.msgs {
		t = append(t, m.topic+"="+m.payload)
	}
	return strings.Join(t, "\n")
}

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestConfig(t *testing.T) {
	c := configFrom(env(map[string]string{"MQTT_HOST": " broker ", "WEATHER_LOCATION": "Lake Simcoe",
		"MQTT_PREFIX": "/cam/", "MQTT_PORT": "x"}), "pw", "Bob's-PC.local")
	if !c.Configured() || c.Port != 1883 || c.Prefix != "cam" || c.DeviceName != "Lake Simcoe Live" ||
		c.NodeID != "cam_bob_s_pc_local" || !c.Discovery || c.TLS || c.DiscoveryPrefix != "homeassistant" {
		t.Fatalf("%+v", c)
	}
	long := configFrom(env(nil), "", strings.Repeat("a", 80))
	if len(long.NodeID) != 48 || long.Prefix != "vantagecam" || long.DeviceName != "VantageCam Live" || long.Configured() {
		t.Fatalf("%+v", long)
	}
}

func TestRTSPHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"rtsp://user:p@ss@10.0.0.5:8554/stream": "10.0.0.5:8554",
		"rtsp://cam.local/live":                 "cam.local:554",
		"rtsp://cam:abc/x":                      "cam:554",
		"rtsp://[fe80::1]/x":                    "[fe80::1]:554",
		"":                                      ":0",
	} {
		h, p := RTSPHostPort(in)
		if got := h + ":" + itoa(p); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func setup(t *testing.T) (*Bridge, *fakePub, *time.Time) {
	dir := t.TempDir()
	lib := &scenes.Library{Dir: dir}
	if _, err := lib.Init(); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cam := true
	b := &Bridge{Cfg: configFrom(env(map[string]string{"MQTT_HOST": "b"}), "", "host"), Scenes: lib,
		Events: &events.Log{File: filepath.Join(dir, "events.jsonl"), Now: func() time.Time { return now }},
		Health: func() Health {
			run := true
			return Health{"camera_reachable": &cam, "encoder_running": &run, "broadcasting": &run, "fallback_active": nil}
		},
		Now: func() time.Time { return now }}
	p := &fakePub{}
	b.OnConnect(p)
	return b, p, &now
}

func TestConnectPublishesEverything(t *testing.T) {
	b, p, _ := setup(t)
	b.Poll()
	got := p.topics()
	for _, want := range []string{
		"vantagecam/availability=online",
		"homeassistant/switch/vantagecam_host/away/config=",
		"homeassistant/select/vantagecam_host/scene/config=",
		"homeassistant/event/vantagecam_host/timeline/config=",
		"vantagecam/program/state=live",
		"vantagecam/scene/state=Camera",
		"vantagecam/on_air/state=Camera",
		"vantagecam/camera_reachable/state=ON",
		"vantagecam/broadcasting/state=ON",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "vantagecam/fallback_active/state=") {
		t.Error("unknown health must say nothing")
	}
	for _, m := range p.msgs {
		if strings.HasSuffix(m.topic, "/scene/config") {
			var sel map[string]any
			json.Unmarshal([]byte(m.payload), &sel)
			opts, _ := json.Marshal(sel["options"])
			if string(opts) != `["Camera","Away","Closed For The Season","Technical Difficulties"]` || !m.retain {
				t.Fatalf("%s", opts)
			}
		}
	}
	// A quiet second pass publishes nothing new.
	p.take()
	b.Poll()
	if len(p.msgs) != 0 {
		t.Fatalf("republished:\n%s", p.topics())
	}
}

func TestCommandsTakeScenes(t *testing.T) {
	b, p, _ := setup(t)
	b.Poll()
	p.take()

	b.OnMessage("vantagecam/program/set", "away")
	if v := b.Scenes.View(); v.Program != "away" {
		t.Fatalf("program %s", v.Program)
	}
	if got := p.topics(); !strings.Contains(got, "vantagecam/program/state=away") || !strings.Contains(got, "vantagecam/on_air/state=Away") {
		t.Fatal(got)
	}
	evs := b.Events.Read(5, 0, nil)
	if len(evs) != 1 || evs[0].Msg != "On air: Away (MQTT)" || evs[0].Level != "warn" {
		t.Fatalf("%+v", evs)
	}

	p.take()
	b.OnMessage("vantagecam/scene/set", "closed for the season")
	if b.Scenes.View().Program != "closed" {
		t.Fatal("select by display name")
	}
	b.OnMessage("vantagecam/scene/set", " Camera ")
	if b.Scenes.View().Program != "live" {
		t.Fatal("camera")
	}
	b.OnMessage("vantagecam/program/set", "rm -rf /")
	if b.Scenes.View().Program != "live" {
		t.Fatal("junk must be ignored")
	}
}

func TestTimelineForwardedOnce(t *testing.T) {
	b, p, now := setup(t)
	b.Events.Record("boot", "before start", "info") // same second as start: Python sends it too
	*now = now.Add(3 * time.Second)
	b.Events.Record("camera_down", "Camera stopped answering", "error")
	b.Events.Record("weird_type", "x", "info")
	b.Poll()
	b.Poll()
	var tl []map[string]any
	for _, m := range p.msgs {
		if m.topic == "vantagecam/timeline/event" {
			var e map[string]any
			json.Unmarshal([]byte(m.payload), &e)
			tl = append(tl, e)
			if m.retain {
				t.Error("timeline events are not retained")
			}
		}
	}
	if len(tl) != 3 || tl[1]["event_type"] != "camera_down" || tl[2]["event_type"] != "boot" || tl[1]["message"] != "Camera stopped answering" {
		t.Fatalf("%v", tl)
	}
}

func TestHealthOnlyOnChange(t *testing.T) {
	b, p, now := setup(t)
	b.Poll()
	p.take()
	*now = now.Add(6 * time.Second)
	b.Poll()
	if len(p.msgs) != 0 {
		t.Fatal(p.topics())
	}
	b.OnDisconnect(errors.New("gone"))
	b.Poll()
	b.OnConnect(p) // a reconnect republishes discovery, state and health
	*now = now.Add(6 * time.Second)
	b.Poll()
	if got := p.topics(); !strings.Contains(got, "program/state=live") || !strings.Contains(got, "away/config") || !strings.Contains(got, "camera_reachable/state=ON") {
		t.Fatal(got)
	}
}

func TestCameraProbeCaches(t *testing.T) {
	calls := 0
	p := &CameraProbe{URL: func() string { return "rtsp://cam:8554/x" },
		Dial: func(addr string) error {
			calls++
			if addr != "cam:8554" {
				t.Errorf("addr %s", addr)
			}
			return nil
		}}
	t0 := time.Now()
	if v := p.Reachable(t0); v == nil || !*v {
		t.Fatal("reachable")
	}
	p.Reachable(t0.Add(10 * time.Second))
	p.Reachable(t0.Add(31 * time.Second))
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
	if (&CameraProbe{URL: func() string { return "" }}).Reachable(t0) != nil {
		t.Fatal("no camera: say nothing")
	}
}
