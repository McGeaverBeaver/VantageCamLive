package youtube

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fake struct {
	tokenCalls atomic.Int32
	tokenCode  int
	tokenBody  string
	active     []map[string]any
	upcoming   []map[string]any
	streams    []map[string]any
	lastBody   string
	puts       []string // "id=privacy" for every visibility change
	videoCalls int
	transition func(status string) (int, string)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.lastBody = string(body)
	if r.URL.Path == "/token" {
		f.tokenCalls.Add(1)
		if f.tokenCode != 0 {
			w.WriteHeader(f.tokenCode)
			io.WriteString(w, f.tokenBody)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
		return
	}
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		return
	}
	q := r.URL.Query()
	switch r.URL.Path {
	case "/liveBroadcasts":
		if r.Method == http.MethodPut {
			var in map[string]any
			json.Unmarshal(body, &in)
			st, _ := in["status"].(map[string]any)
			f.puts = append(f.puts, fmt.Sprintf("%v=%v", in["id"], st["privacyStatus"]))
			json.NewEncoder(w).Encode(map[string]any{"status": in["status"]})
			return
		}
		if r.Method == http.MethodPost {
			json.NewEncoder(w).Encode(map[string]any{"id": "new1", "snippet": map[string]any{"title": "x"},
				"status": map[string]any{"lifeCycleStatus": "created"}})
			return
		}
		items := f.upcoming
		if q.Get("broadcastStatus") == "active" {
			items = f.active
		}
		if q.Get("id") != "" {
			items = append(append([]map[string]any{}, f.active...), f.upcoming...)
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items})
	case "/liveStreams":
		json.NewEncoder(w).Encode(map[string]any{"items": f.streams})
	case "/videos":
		f.videoCalls++
		items := []any{}
		for _, id := range strings.Split(q.Get("id"), ",") {
			items = append(items, map[string]any{"id": id, "liveStreamingDetails": map[string]any{"concurrentViewers": "17"}})
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items})
	case "/liveBroadcasts/transition":
		code, b := f.transition(q.Get("broadcastStatus"))
		w.WriteHeader(code)
		io.WriteString(w, b)
	default:
		w.WriteHeader(404)
	}
}

func setup(t *testing.T, f *fake) (*Service, *httptest.Server) {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := &Client{Creds: func() Credentials { return Credentials{"id", "secret", "refresh"} },
		TokenURL: srv.URL + "/token", APIBase: srv.URL, UploadBase: srv.URL}
	return &Service{Client: c, SnapshotFile: filepath.Join(t.TempDir(), "youtube_snapshot.json"),
		MaxAge: 45 * time.Second, StreamKey: func() string { return "key-abcdefgh-1234" }}, srv
}

func broadcast(id, lifecycle, bound string) map[string]any {
	return map[string]any{"id": id,
		"snippet":        map[string]any{"title": "Lake " + id, "liveChatId": "chat1", "thumbnails": map[string]any{"high": map[string]any{"url": "http://t/h.jpg"}}},
		"status":         map[string]any{"privacyStatus": "unlisted", "lifeCycleStatus": lifecycle},
		"contentDetails": map[string]any{"boundStreamId": bound, "monitorStream": map[string]any{"enableMonitorStream": false}, "enableAutoStart": true}}
}

func stream(id, key, status, health string) map[string]any {
	return map[string]any{"id": id, "snippet": map[string]any{"title": "s"},
		"cdn": map[string]any{"ingestionInfo": map[string]any{"streamName": key}},
		"status": map[string]any{"streamStatus": status, "healthStatus": map[string]any{"status": health,
			"configurationIssues": []any{map[string]any{"reason": "bitrate low"}, map[string]any{"reason": "bitrate low"}}}}}
}

func TestSnapshotLiveAndCache(t *testing.T) {
	f := &fake{active: []map[string]any{broadcast("b1", "live", "s1")},
		streams: []map[string]any{stream("s0", "other-key-0000", "inactive", "noData"), stream("s1", "key-abcdefgh-1234", "active", "good")}}
	s, _ := setup(t, f)
	snap := s.Snapshot(context.Background(), -1)
	if !snap.Available || snap.Broadcast == nil || snap.Broadcast.State != "active" || *snap.Broadcast.Viewers != 17 {
		t.Fatalf("%+v", snap)
	}
	if snap.Ingest == nil || snap.Ingest.ID != "s1" || snap.Ingest.Health != "good" || len(snap.Ingest.Reasons) != 1 {
		t.Fatalf("%+v", snap.Ingest)
	}
	if Str(snap.Broadcast.Thumbnail) != "http://t/h.jpg" || *snap.Broadcast.MonitorStream {
		t.Fatalf("%+v", snap.Broadcast)
	}
	// The second call is served from the file
	f.active = nil
	if again := s.Snapshot(context.Background(), -1); again.Broadcast == nil {
		t.Fatal("cache not used")
	}
	// The file has youtube_api.py's keys
	raw, _ := os.ReadFile(s.SnapshotFile)
	for _, k := range []string{`"at":`, `"available":true`, `"lifecycle":"live"`, `"stream_status":"active"`, `"viewers":17`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("snapshot file lacks %s: %s", k, raw)
		}
	}
	s.Invalidate()
	if fresh := s.Snapshot(context.Background(), -1); fresh.Broadcast != nil || fresh.Note == "" {
		t.Fatalf("%+v", fresh)
	}
	if n := f.tokenCalls.Load(); n != 1 {
		t.Fatalf("token fetched %d times", n)
	}
}

func TestSnapshotErrorsAreClassified(t *testing.T) {
	f := &fake{tokenCode: 400, tokenBody: `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`}
	s, _ := setup(t, f)
	var seen string
	s.Client.OnError = func(kind, _ string) { seen = kind }
	snap := s.Snapshot(context.Background(), 0)
	if snap.Available || snap.Kind != "token_expired" || seen != "token_expired" {
		t.Fatalf("%+v %s", snap, seen)
	}
	s.Client.Creds = func() Credentials { return Credentials{} }
	if snap := s.Snapshot(context.Background(), 0); snap.Configured || !strings.Contains(snap.Note, "YOUTUBE_CLIENT_ID") {
		t.Fatalf("%+v", snap)
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]struct {
		code int
		body string
	}{
		"token_expired":       {400, `{"error":"invalid_grant"}`},
		"invalid_credentials": {401, `{"error":{"message":"nope"}}`},
		"insufficient_scope":  {403, `{"error":{"errors":[{"reason":"insufficientPermissions"}]}}`},
		"api_error":           {500, `{"error":{"message":"backend down"}}`},
	}
	for want, c := range cases {
		if kind, msg := classify(c.code, c.body); kind != want {
			t.Errorf("%d %s -> %s (%s)", c.code, c.body, kind, msg)
		}
	}
	if _, msg := classify(500, `{"error":{"message":"backend down"}}`); msg != "YouTube API error 500: backend down" {
		t.Error(msg)
	}
	if _, msg := classify(404, `{"error":"notFound"}`); msg != "YouTube API error 404: notFound" {
		t.Error(msg)
	}
}

func TestTransitionRedundantIsSuccess(t *testing.T) {
	f := &fake{transition: func(status string) (int, string) {
		if status == "live" {
			return 403, `{"error":{"message":"Redundant transition","errors":[{"reason":"redundantTransition"}]}}`
		}
		return 200, `{"status":{"lifeCycleStatus":"testing"}}`
	}}
	s, _ := setup(t, f)
	if lc, err := s.Client.Transition(context.Background(), "b1", "live"); err != nil || lc != "live" {
		t.Fatal(lc, err)
	}
	if lc, err := s.Client.Transition(context.Background(), "b1", "testing"); err != nil || lc != "testing" {
		t.Fatal(lc, err)
	}
	if _, err := s.Client.Transition(context.Background(), "b1", "bogus"); AsError(err).Kind != "bad_request" {
		t.Fatal(err)
	}
}

func TestPrivacyAndInsert(t *testing.T) {
	s, _ := setup(t, &fake{})
	f := s.Client
	if p, err := f.SetPrivacy(context.Background(), "b1", "public"); err != nil || p != "public" {
		t.Fatal(p, err)
	}
	if _, err := f.SetPrivacy(context.Background(), "b1", "secret"); AsError(err).Kind != "bad_request" {
		t.Fatal(err)
	}
	b, err := f.InsertBroadcast(context.Background(), NewBroadcast{Title: strings.Repeat("é", 150), Privacy: "weird", AutoStart: true})
	if err != nil || b.ID != "new1" || b.State != "upcoming" {
		t.Fatal(b, err)
	}
}

func TestInsertBody(t *testing.T) {
	f := &fake{}
	s, _ := setup(t, f)
	_, _ = s.Client.InsertBroadcast(context.Background(), NewBroadcast{Title: strings.Repeat("é", 150), Privacy: "weird", Latency: "low"})
	var in map[string]map[string]any
	if err := json.Unmarshal([]byte(f.lastBody), &in); err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(in["snippet"]["title"].(string))); n != 100 {
		t.Fatal(n)
	}
	if in["status"]["privacyStatus"] != "public" || in["contentDetails"]["latencyPreference"] != "low" {
		t.Fatal(in)
	}
}

func TestAssess(t *testing.T) {
	ingest := &Ingest{ID: "s1", StreamStatus: "active", Health: "good"}
	ready := &Broadcast{Title: "Lake", State: "upcoming", Lifecycle: "ready", BoundStreamID: ptr("s1")}
	cases := []struct {
		b    *Broadcast
		in   *Ingest
		want string
	}{
		{ready, nil, VerdictNoIngest},
		{ready, &Ingest{StreamStatus: "inactive", Health: "noData"}, VerdictNoIngest},
		{nil, ingest, VerdictNoBroadcast},
		{ready, ingest, VerdictGoLive},
		{&Broadcast{State: "upcoming", Lifecycle: "ready", BoundStreamID: ptr("s9")}, ingest, VerdictRebind},
		{&Broadcast{State: "active", Lifecycle: "liveStarting"}, ingest, VerdictStarting},
		{&Broadcast{State: "active", Lifecycle: "live"}, ingest, VerdictWrongState},
		{&Broadcast{State: "upcoming", Lifecycle: "complete"}, ingest, VerdictWrongState},
		{&Broadcast{State: "upcoming", Lifecycle: "testing"}, &Ingest{StreamStatus: "active"}, VerdictGoLive},
	}
	for i, c := range cases {
		if v, why := Assess(c.b, c.in); v != c.want {
			t.Errorf("%d: %s (%s), want %s", i, v, why, c.want)
		}
	}
}

func ptr(s string) *string { return &s }

func TestDiagnostics(t *testing.T) {
	f := &fake{upcoming: []map[string]any{broadcast("b2", "ready", "s9")},
		streams: []map[string]any{stream("s1", "key-abcdefgh-1234", "active", "good")}}
	s, _ := setup(t, f)
	d := s.Diagnostics(context.Background())
	if !d.Available || d.OurStream == nil || !d.OurStream.IsOurs || *d.Verdict != VerdictRebind {
		t.Fatalf("%+v", d)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "key-abcdefgh-1234") || !strings.Contains(string(raw), `"key_masked":"key-…1234"`) {
		t.Fatalf("stream key leaked or not masked: %s", raw)
	}
}

// With the vertical stream on there are two broadcasts on air: the main one
// is the one bound to our key's stream, and both are listed.
func TestSnapshotTwoLiveBroadcasts(t *testing.T) {
	vertical := broadcast("v1", "live", "s9")
	vertical["snippet"].(map[string]any)["liveChatId"] = "chat-v"
	f := &fake{active: []map[string]any{vertical, broadcast("b1", "live", "s1")},
		streams: []map[string]any{stream("s9", "vertical-key-000", "active", "good"), stream("s1", "key-abcdefgh-1234", "active", "good")}}
	s, _ := setup(t, f)
	snap := s.Snapshot(context.Background(), 0)
	if snap.Broadcast == nil || snap.Broadcast.ID != "b1" {
		t.Fatalf("main = %+v", snap.Broadcast)
	}
	if len(snap.LiveBroadcasts) != 2 || Str(snap.LiveBroadcasts[0].LiveChatID) != "chat-v" ||
		snap.LiveBroadcasts[0].Viewers == nil || *snap.LiveBroadcasts[0].Viewers != 17 {
		t.Fatalf("live = %+v", snap.LiveBroadcasts)
	}
	data, _ := os.ReadFile(s.SnapshotFile)
	if !strings.Contains(string(data), `"live_broadcasts":[{"id":"v1"`) {
		t.Fatalf("file: %s", data)
	}
}

// verticalSetup is a channel with the primary broadcast (b1, public, on
// stream s1) and a vertical one (v1, unlisted, on stream s9).
func verticalSetup(t *testing.T, vertState string, follow bool) (*Service, *fake) {
	primary := broadcast("b1", "live", "s1")
	primary["status"].(map[string]any)["privacyStatus"] = "public"
	vert := broadcast("v1", "ready", "s9")
	f := &fake{active: []map[string]any{primary}, upcoming: []map[string]any{vert},
		streams: []map[string]any{stream("s9", "vertical-key-000", "active", "good"), stream("s1", "key-abcdefgh-1234", "active", "good")}}
	if vertState == "active" {
		vert["status"].(map[string]any)["lifeCycleStatus"] = "live"
		// YouTube lists the vertical broadcast first: it must still not
		// become the primary
		f.active, f.upcoming = []map[string]any{vert, primary}, nil
	}
	s, _ := setup(t, f)
	s.VerticalKey = func() string { return "vertical-key-000" }
	s.FollowPrivacy = func() bool { return follow }
	return s, f
}

func TestVerticalBroadcastReportedSeparately(t *testing.T) {
	for _, state := range []string{"active", "upcoming"} {
		s, _ := verticalSetup(t, state, false)
		snap := s.Snapshot(context.Background(), 0)
		if snap.Broadcast == nil || snap.Broadcast.ID != "b1" {
			t.Fatalf("%s: primary = %+v", state, snap.Broadcast)
		}
		v := snap.Vertical
		if v == nil || v.Broadcast == nil || v.Broadcast.ID != "v1" || v.Broadcast.State != state ||
			v.Ingest == nil || v.Ingest.ID != "s9" || v.Note != "" {
			t.Fatalf("%s: vertical = %+v", state, v)
		}
		if snap.Ingest == nil || snap.Ingest.ID != "s1" {
			t.Fatalf("%s: ingest = %+v", state, snap.Ingest)
		}
		if b, err := s.ActiveBroadcast(context.Background()); err != nil || b == nil || b.ID != "b1" {
			t.Fatalf("%s: ActiveBroadcast = %+v %v", state, b, err)
		}
		data, _ := os.ReadFile(s.SnapshotFile)
		if !strings.Contains(string(data), `"vertical":{"broadcast":{"id":"v1"`) {
			t.Fatalf("file: %s", data)
		}
	}
}

func TestVerticalFollowsPrimaryVisibility(t *testing.T) {
	s, f := verticalSetup(t, "active", true)
	var events []string
	s.Record = func(kind, msg string) { events = append(events, msg) }
	snap := s.Snapshot(context.Background(), 0)
	if len(f.puts) != 1 || f.puts[0] != "v1=public" || snap.Vertical.Broadcast.Privacy != "public" || len(events) != 1 {
		t.Fatalf("puts %v, vertical %+v, events %v", f.puts, snap.Vertical.Broadcast, events)
	}
	// YouTube still reports unlisted (say the change failed silently): not
	// asked again within SyncRetry
	s.Snapshot(context.Background(), 0)
	if len(f.puts) != 1 {
		t.Fatalf("retried at once: %v", f.puts)
	}
}

func TestVerticalFollowOffAndVerticalOff(t *testing.T) {
	s, f := verticalSetup(t, "active", false)
	s.Snapshot(context.Background(), 0)
	if len(f.puts) != 0 {
		t.Fatalf("follow off but changed: %v", f.puts)
	}
	s.VerticalKey = func() string { return "" }
	s.FollowPrivacy = func() bool { return true }
	snap := s.Snapshot(context.Background(), 0)
	if snap.Vertical != nil || len(f.puts) != 0 {
		t.Fatalf("vertical off: %+v %v", snap.Vertical, f.puts)
	}
	data, _ := os.ReadFile(s.SnapshotFile)
	if strings.Contains(string(data), `"vertical"`) {
		t.Fatalf("file: %s", data)
	}
}

func TestVerticalKeyNotOnChannel(t *testing.T) {
	s, _ := verticalSetup(t, "upcoming", true)
	s.VerticalKey = func() string { return "unknown-key-0000" }
	snap := s.Snapshot(context.Background(), 0)
	if snap.Vertical == nil || snap.Vertical.Broadcast != nil || !strings.Contains(snap.Vertical.Note, "not found") {
		t.Fatalf("%+v", snap.Vertical)
	}
	if snap.Broadcast == nil || snap.Broadcast.ID != "b1" {
		t.Fatalf("primary = %+v", snap.Broadcast)
	}
}

func TestViewersInOneCallAndHealthyPoll(t *testing.T) {
	s, f := verticalSetup(t, "active", false)
	s.HealthyMaxAge = 120 * time.Second
	snap := s.Snapshot(context.Background(), 0)
	if f.videoCalls != 1 || *snap.Broadcast.Viewers != 17 || *snap.Vertical.Broadcast.Viewers != 17 {
		t.Fatalf("videos calls %d, %+v", f.videoCalls, snap)
	}
	if !snap.Healthy() {
		t.Fatal("live with a good ingest is healthy")
	}
	// 60 s old: past MaxAge (45 s) but still fresh enough while healthy
	snap.At -= 60
	s.write(snap)
	f.active = nil
	if again := s.Snapshot(context.Background(), -1); again.Broadcast == nil {
		t.Fatal("healthy snapshot should be served from the cache")
	}
	// Unhealthy: back to MaxAge
	snap.Ingest.Health = "noData"
	s.write(snap)
	if again := s.Snapshot(context.Background(), -1); again.Broadcast != nil && again.Broadcast.ID == "b1" && again.At == snap.At {
		t.Fatal("unhealthy snapshot should be polled again")
	}
}
