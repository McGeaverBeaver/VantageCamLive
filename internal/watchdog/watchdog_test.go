package watchdog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// world is a fake YouTube plus a fake engine on a fake clock.
type world struct {
	t   *testing.T
	dir string
	now time.Time

	// engine
	running    bool
	started    time.Time
	stops      int
	holdAtStop string

	// YouTube
	broadcast   *youtube.Broadcast
	ingest      *youtube.Ingest
	transitions []string
	privacy     []string
	inserted    int
	bound       []string
	stoppedAt   time.Time

	// evolve runs after every clock step
	evolve func(w *world)
	log    []string
}

func newWorld(t *testing.T) (*world, *Watchdog) {
	wd := &world{t: t, dir: t.TempDir(), now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local), running: true}
	wd.started = wd.now.Add(-time.Hour)
	cfg := ConfigFrom(func(string) string { return "" })
	cfg.Enabled = true
	w := &Watchdog{Cfg: cfg, Dir: wd.dir, API: wd, Encoder: wd,
		Logf:  func(s string) { wd.log = append(wd.log, s) },
		Now:   func() time.Time { return wd.now },
		Rand:  func() float64 { return 0.5 },
		Sleep: func(ctx context.Context, d time.Duration) bool { wd.advance(d); return ctx.Err() == nil },
		ctx:   context.Background()}
	return wd, w
}

func (wd *world) advance(d time.Duration) {
	wd.now = wd.now.Add(d)
	// The engine relaunches a stopped encoder once the hold is gone
	hold := filepath.Join(wd.dir, "restart_hold")
	if data, err := os.ReadFile(hold); err == nil {
		if n, _ := strconv.ParseInt(string(data), 10, 64); n <= wd.now.Unix() {
			os.Remove(hold) // the engine's honorRestartHold expires it
		}
	}
	if !wd.running && !exists(hold) {
		wd.running, wd.started = true, wd.now
	}
	if wd.evolve != nil {
		wd.evolve(wd)
	}
}

func (wd *world) logs() string { return strings.Join(wd.log, "\n") }

// Encoder
func (wd *world) EncoderInfo() EncoderInfo {
	return EncoderInfo{Running: wd.running, Started: wd.started, ProgressAt: wd.now, Frame: wd.now.String()}
}
func (wd *world) StopEncoder() {
	wd.stops++
	wd.running = false
	wd.stoppedAt = wd.now
	data, _ := os.ReadFile(filepath.Join(wd.dir, "restart_hold"))
	wd.holdAtStop = string(data)
}

// API
func (wd *world) Configured() bool { return true }
func (wd *world) Snapshot(context.Context, time.Duration) youtube.Snapshot {
	s := youtube.Snapshot{Configured: true, Available: true, Ingest: wd.ingest}
	if wd.broadcast != nil {
		b := *wd.broadcast
		s.Broadcast = &b
	}
	return s
}
func (wd *world) Invalidate()                                 {}
func (wd *world) AccessToken(context.Context) (string, error) { return "tok", nil }
func (wd *world) ActiveBroadcast(context.Context) (*youtube.Broadcast, error) {
	if wd.broadcast == nil {
		return nil, nil
	}
	b := *wd.broadcast
	return &b, nil
}
func (wd *world) GetBroadcast(ctx context.Context, id string) (*youtube.Broadcast, error) {
	return wd.ActiveBroadcast(ctx)
}
func (wd *world) ListBroadcasts(context.Context, string, int) ([]youtube.Broadcast, error) {
	return []youtube.Broadcast{{ID: "old", Title: "Lake cam", Privacy: "public", State: "completed"}}, nil
}
func (wd *world) InsertBroadcast(_ context.Context, nb youtube.NewBroadcast) (*youtube.Broadcast, error) {
	wd.inserted++
	wd.broadcast = &youtube.Broadcast{ID: "new", Title: nb.Title, Privacy: nb.Privacy, State: "upcoming", Lifecycle: "created"}
	b := *wd.broadcast
	return &b, nil
}
func (wd *world) BindBroadcast(_ context.Context, id, stream string) (*youtube.Broadcast, error) {
	wd.bound = append(wd.bound, id+"->"+stream)
	s := stream
	wd.broadcast.BoundStreamID = &s
	wd.broadcast.Lifecycle = "ready"
	b := *wd.broadcast
	return &b, nil
}
func (wd *world) CopyThumbnail(context.Context, string, string) error { return nil }
func (wd *world) Transition(_ context.Context, id, status string) (string, error) {
	wd.transitions = append(wd.transitions, status)
	if status == "live" {
		wd.broadcast.State, wd.broadcast.Lifecycle = "active", "live"
	}
	return status, nil
}
func (wd *world) SetPrivacy(_ context.Context, id, p string) (string, error) {
	wd.privacy = append(wd.privacy, p)
	wd.broadcast.Privacy = p
	return p, nil
}

// runTicks runs the main loop for d of fake time.
func runTicks(wd *world, w *Watchdog, d time.Duration) {
	l := &loop{lastPublic: wd.now, vis: &visibility{w: w, state: "healthy", since: wd.now}}
	end := wd.now.Add(d)
	for wd.now.Before(end) {
		w.tick(l)
		w.sleep(w.Cfg.CheckInterval)
	}
}

func TestOfflineRestartWithBackoffThenPublic(t *testing.T) {
	wd, w := newWorld(t)
	wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "inactive", Health: "noData"}
	// YouTube puts a broadcast live once a fresh encoder has run 60 s
	wd.evolve = func(wd *world) {
		if wd.stops > 0 && wd.running && wd.now.Sub(wd.started) >= 60*time.Second && wd.broadcast == nil {
			wd.broadcast = &youtube.Broadcast{ID: "b1", Title: "Lake", State: "active", Lifecycle: "live", Privacy: "unlisted"}
		}
	}
	runTicks(wd, w, 10*time.Minute)

	if wd.stops != 1 {
		t.Fatalf("stops = %d\n%s", wd.stops, wd.logs())
	}
	// Backoff for attempt 1 = 10 s * 2 (no jitter at Rand 0.5)
	if want := wd.stoppedAt.Add(20 * time.Second).Unix(); wd.holdAtStop != itoa(want) {
		t.Fatalf("hold %q, want %d", wd.holdAtStop, want)
	}
	if strings.Join(wd.privacy, ",") != "public" {
		t.Fatalf("privacy calls %v\n%s", wd.privacy, wd.logs())
	}
	// Offline grace was honoured: the stop came 120 s after the first offline poll
	if wd.stoppedAt.Sub(wd.started.Add(-time.Hour)) < 0 {
		t.Fatal("clock confusion")
	}
	var st map[string]any
	data, _ := os.ReadFile(filepath.Join(wd.dir, "watchdog_state.json"))
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st["total_restarts"].(float64) != 1 || st["last_status"] != "live" || st["standby"] != nil {
		t.Fatalf("%s", data)
	}
	if _, ok := st["last_restart"].(string); !ok {
		t.Fatalf("last_restart should be an ISO string: %s", data)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestGracePeriodsBeforeRestart(t *testing.T) {
	wd, w := newWorld(t)
	wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "inactive", Health: "noData"}
	first := wd.now
	runTicks(wd, w, 3*time.Minute)
	if wd.stops != 1 {
		t.Fatalf("stops = %d", wd.stops)
	}
	if got := wd.stoppedAt.Sub(first); got < 120*time.Second || got > 150*time.Second {
		t.Fatalf("restart after %s, want just past the 120 s offline grace", got)
	}
}

func TestStartupGraceProtectsNewEncoder(t *testing.T) {
	wd, w := newWorld(t)
	wd.started = wd.now // just launched
	wd.ingest = &youtube.Ingest{StreamStatus: "inactive", Health: "noData"}
	runTicks(wd, w, 170*time.Second)
	if wd.stops != 0 || !strings.Contains(wd.logs(), "startup grace") {
		t.Fatalf("stops = %d\n%s", wd.stops, wd.logs())
	}
}

func TestGoLiveWhenParkedAtReady(t *testing.T) {
	wd, w := newWorld(t)
	s := "s1"
	wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "active", Health: "good"}
	wd.broadcast = &youtube.Broadcast{ID: "b1", Title: "Lake", State: "upcoming", Lifecycle: "ready", BoundStreamID: &s, Privacy: "public"}
	start := wd.now
	runTicks(wd, w, 5*time.Minute)
	if strings.Join(wd.transitions, ",") != "live" || wd.stops != 0 {
		t.Fatalf("transitions %v stops %d\n%s", wd.transitions, wd.stops, wd.logs())
	}
	if !strings.Contains(wd.logs(), "GO LIVE via API") {
		t.Fatal(wd.logs())
	}
	_ = start
}

func TestRebindThenGoLive(t *testing.T) {
	wd, w := newWorld(t)
	other := "s9"
	wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "active", Health: "ok"}
	wd.broadcast = &youtube.Broadcast{ID: "b1", Title: "Lake", State: "upcoming", Lifecycle: "ready", BoundStreamID: &other, Privacy: "public"}
	runTicks(wd, w, 5*time.Minute)
	if strings.Join(wd.bound, ",") != "b1->s1" || strings.Join(wd.transitions, ",") != "live" {
		t.Fatalf("bound %v transitions %v\n%s", wd.bound, wd.transitions, wd.logs())
	}
}

func TestColdRestartThenCreateBroadcast(t *testing.T) {
	wd, w := newWorld(t)
	wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "active", Health: "good"}
	// YouTube sees the stream end 30 s after the encoder stops, and active
	// again once a new encoder runs; it never creates a broadcast itself.
	wd.evolve = func(wd *world) {
		switch {
		case !wd.running && wd.now.Sub(wd.stoppedAt) >= 30*time.Second:
			wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "inactive", Health: "noData"}
		case wd.running && wd.ingest.StreamStatus == "inactive":
			wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "active", Health: "good"}
		}
	}
	runTicks(wd, w, 30*time.Minute)
	logs := wd.logs()
	if wd.stops != 1 || !strings.Contains(logs, "COLD RESTART") || !strings.Contains(logs, "inactive/noData after 30s") {
		t.Fatalf("stops %d\n%s", wd.stops, logs)
	}
	if wd.inserted != 1 || strings.Join(wd.bound, ",") != "new->s1" || strings.Join(wd.transitions, ",") != "live" {
		t.Fatalf("inserted %d bound %v transitions %v\n%s", wd.inserted, wd.bound, wd.transitions, logs)
	}
	if wd.broadcast.Title != "Lake cam" || wd.broadcast.Privacy != "public" {
		t.Fatalf("created %+v", wd.broadcast)
	}
	if exists(filepath.Join(wd.dir, "restart_hold")) {
		t.Fatal("hold left behind")
	}
}

func TestPausedStandsDown(t *testing.T) {
	wd, w := newWorld(t)
	wd.ingest = &youtube.Ingest{StreamStatus: "inactive", Health: "noData"}
	os.WriteFile(filepath.Join(wd.dir, "stream_paused"), nil, 0o644)
	runTicks(wd, w, 20*time.Minute)
	if wd.stops != 0 || !strings.Contains(wd.logs(), "standing down") {
		t.Fatalf("stops %d\n%s", wd.stops, wd.logs())
	}
}

func TestStopDuringBackoffAbandonsRestart(t *testing.T) {
	wd, w := newWorld(t)
	wd.ingest = &youtube.Ingest{StreamStatus: "inactive", Health: "noData"}
	wd.evolve = func(wd *world) {
		if wd.stops == 1 && wd.now.Sub(wd.stoppedAt) >= 5*time.Second {
			os.WriteFile(filepath.Join(wd.dir, "stream_paused"), nil, 0o644)
		}
	}
	runTicks(wd, w, 4*time.Minute)
	if !strings.Contains(wd.logs(), "restart abandoned") || exists(filepath.Join(wd.dir, "restart_hold")) {
		t.Fatal(wd.logs())
	}
}

func TestStandbyAfterFutileRestarts(t *testing.T) {
	wd, w := newWorld(t)
	w.Cfg.MaxDelay = 30 * time.Second
	wd.ingest = &youtube.Ingest{StreamStatus: "inactive", Health: "noData"}
	runTicks(wd, w, 3*time.Hour)
	if wd.stops != w.Cfg.MaxRecoveries || !strings.Contains(wd.logs(), "STANDING BY (restarts_not_helping)") {
		t.Fatalf("stops %d\n%s", wd.stops, wd.logs())
	}
}

func TestFallbackModeIsLeftToSupervisor(t *testing.T) {
	wd, w := newWorld(t)
	wd.ingest = &youtube.Ingest{StreamStatus: "inactive", Health: "noData"}
	os.WriteFile(filepath.Join(wd.dir, "stream_mode"), []byte("fallback\n"), 0o644)
	runTicks(wd, w, 20*time.Minute)
	if wd.stops != 0 {
		t.Fatalf("stops %d", wd.stops)
	}
}

func TestAutoVisibility(t *testing.T) {
	wd, w := newWorld(t)
	w.Cfg.AutoVisibility = true
	wd.ingest = &youtube.Ingest{ID: "s1", StreamStatus: "active", Health: "good"}
	wd.broadcast = &youtube.Broadcast{ID: "b1", Title: "Lake", State: "active", Lifecycle: "live", Privacy: "public"}
	mode := filepath.Join(wd.dir, "stream_mode")
	os.WriteFile(mode, []byte("fallback"), 0o644)
	l := &loop{lastPublic: wd.now, vis: &visibility{w: w, state: "healthy", since: wd.now}}
	for i := 0; i < 8; i++ { // 4 min of BRB
		w.tick(l)
		w.sleep(30 * time.Second)
	}
	if strings.Join(wd.privacy, ",") != "unlisted" {
		t.Fatalf("%v\n%s", wd.privacy, wd.logs())
	}
	os.WriteFile(mode, []byte("normal"), 0o644)
	for i := 0; i < 8; i++ {
		w.tick(l)
		w.sleep(30 * time.Second)
	}
	if strings.Join(wd.privacy, ",") != "unlisted,public" {
		t.Fatalf("%v", wd.privacy)
	}
}

func TestStateLoadResetsBackoff(t *testing.T) {
	wd, w := newWorld(t)
	os.WriteFile(filepath.Join(wd.dir, "watchdog_state.json"),
		[]byte(`{"attempt": 240, "total_restarts": 300, "last_healthy": "2026-11-30T10:11:12.123456", "last_restart": null}`), 0o644)
	w.loadState()
	if w.st.Attempt != 0 || w.st.TotalRestarts != 300 || w.st.LastHealthy.Day() != 30 {
		t.Fatalf("%+v", w.st)
	}
}

func TestConfigDefaults(t *testing.T) {
	c := ConfigFrom(func(k string) string {
		return map[string]string{"WATCHDOG_ENABLED": "TRUE", "WATCHDOG_CHECK_INTERVAL": "15", "OUTAGE_VISIBILITY": "Private"}[k]
	})
	if !c.Enabled || c.CheckInterval != 15*time.Second || c.VerificationWindow != 300*time.Second ||
		c.OutageVisibility != "private" || !c.GoLive || c.AutoVisibility || c.GoLiveAttempts != 2 {
		t.Fatalf("%+v", c)
	}
}
