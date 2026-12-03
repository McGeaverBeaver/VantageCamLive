package youtube

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

// Snapshot is one combined poll - broadcast, viewers and ingest health -
// cached in a file so every consumer shares one API quota.
type Snapshot struct {
	At         float64    `json:"at"`
	Configured bool       `json:"configured"`
	Available  bool       `json:"available"` // false when the API could not be reached
	Broadcast  *Broadcast `json:"broadcast"`
	Ingest     *Ingest    `json:"ingest"`
	Kind       string     `json:"kind"`
	Note       string     `json:"note"`
	IngestNote string     `json:"ingest_note,omitempty"`
	// LiveBroadcasts is every broadcast on air (the chat game reads the
	// vertical broadcast's chat too).
	LiveBroadcasts []LiveBroadcast `json:"live_broadcasts,omitempty"`
	// Vertical is the 9:16 broadcast, present while the vertical stream is
	// on (its key set): the WebUI's YouTube > Broadcasts page.
	Vertical *VerticalInfo `json:"vertical,omitempty"`
}

// VerticalInfo is what YouTube reports about the vertical stream.
type VerticalInfo struct {
	Broadcast *Broadcast `json:"broadcast"`
	Ingest    *Ingest    `json:"ingest"`
	Note      string     `json:"note"`
	SyncNote  string     `json:"sync_note,omitempty"`
}

// LiveBroadcast is the short record of one broadcast on air.
type LiveBroadcast struct {
	ID            string  `json:"id"`
	Title         string  `json:"title"`
	LiveChatID    *string `json:"live_chat_id"`
	Viewers       *int    `json:"viewers"`
	WatchURL      string  `json:"watch_url"`
	BoundStreamID *string `json:"bound_stream_id"`
}

// Time is when the snapshot was taken.
func (s Snapshot) Time() time.Time {
	sec := int64(s.At)
	return time.Unix(sec, int64((s.At-float64(sec))*1e9))
}

// Service wraps a client with the shared snapshot cache.
type Service struct {
	Client *Client
	// SnapshotFile is shared with the WebUI (youtube_snapshot.json).
	SnapshotFile string
	// MaxAge is how long a snapshot is served from the file
	// (YOUTUBE_POLL_SECONDS, 45 s).
	MaxAge time.Duration
	// HealthyMaxAge replaces MaxAge while the broadcast is live with a
	// healthy ingest (YOUTUBE_POLL_HEALTHY_SECONDS, 120 s): each poll costs
	// 3-4 units, and polling a healthy stream every 45 s would use most of
	// the daily allowance on its own.
	HealthyMaxAge time.Duration
	// StreamKey returns the configured key (to find our ingest).
	StreamKey func() string
	// VerticalKey returns the vertical stream's key while the vertical
	// stream is on ("" otherwise); nil when there is no vertical stream.
	VerticalKey func() string
	// FollowPrivacy reports whether the vertical broadcast follows the
	// primary's visibility.
	FollowPrivacy func() bool
	// Record logs an event (the WebUI's event list); optional.
	Record func(kind, message string)

	mu        sync.Mutex
	syncMu    sync.Mutex
	syncTried map[string]syncTry
}

type syncTry struct {
	want string
	at   time.Time
}

// SyncRetry is how long a failed vertical visibility change is left before
// it is tried again (each attempt costs 50 quota units).
const SyncRetry = 10 * time.Minute

// HealthyPollFromEnv reads YOUTUBE_POLL_HEALTHY_SECONDS (default 120).
func HealthyPollFromEnv() time.Duration {
	if v, err := strconv.ParseFloat(os.Getenv("YOUTUBE_POLL_HEALTHY_SECONDS"), 64); err == nil && v >= 0 {
		return time.Duration(v * float64(time.Second))
	}
	return 120 * time.Second
}

// Healthy reports a snapshot of a live broadcast with a good ingest:
// nothing to watch closely.
func (s Snapshot) Healthy() bool {
	return s.Available && s.Broadcast != nil && s.Broadcast.State == "active" &&
		s.Broadcast.Lifecycle == "live" && s.Ingest != nil && (s.Ingest.Health == "good" || s.Ingest.Health == "ok")
}

// PollSecondsFromEnv reads YOUTUBE_POLL_SECONDS (default 45).
func PollSecondsFromEnv() time.Duration {
	if v, err := strconv.ParseFloat(os.Getenv("YOUTUBE_POLL_SECONDS"), 64); err == nil && v >= 0 {
		return time.Duration(v * float64(time.Second))
	}
	return 45 * time.Second
}

func (s *Service) key() string {
	if s.StreamKey == nil {
		return ""
	}
	return s.StreamKey()
}

func (s *Service) verticalKey() string {
	if s.VerticalKey == nil {
		return ""
	}
	return s.VerticalKey()
}

// ActiveBroadcast is the primary (16:9) broadcast, on air or else upcoming:
// never the vertical one, when both exist.
func (s *Service) ActiveBroadcast(ctx context.Context) (*Broadcast, error) {
	main, _, _, err := s.Client.Broadcasts(ctx, s.key(), s.verticalKey(), nil)
	return main, err
}

// PrimaryAndVertical returns the primary broadcast and the vertical one (nil
// when the vertical stream is off or has no broadcast).
func (s *Service) PrimaryAndVertical(ctx context.Context) (*Broadcast, *Broadcast, error) {
	main, _, vert, err := s.Client.Broadcasts(ctx, s.key(), s.verticalKey(), nil)
	return main, vert, err
}

func (s *Service) read() *Snapshot {
	if s.SnapshotFile == "" {
		return nil
	}
	data, err := os.ReadFile(s.SnapshotFile)
	if err != nil {
		return nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil || raw["at"] == nil {
		return nil
	}
	var snap Snapshot
	if json.Unmarshal(data, &snap) != nil {
		return nil
	}
	return &snap
}

func (s *Service) write(snap Snapshot) {
	if s.SnapshotFile == "" {
		return
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return
	}
	tmp := s.SnapshotFile + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = atomicfile.Replace(tmp, s.SnapshotFile)
	}
}

// Invalidate forces the next Snapshot to query YouTube (after a privacy
// change, a transition, ...).
func (s *Service) Invalidate() {
	if s.SnapshotFile != "" {
		_ = os.Remove(s.SnapshotFile)
	}
}

// Snapshot returns the cached poll when it is younger than maxAge (a
// negative maxAge means s.MaxAge; zero forces a fresh poll). It never fails:
// Available is false and Note says why when YouTube could not be asked.
func (s *Service) Snapshot(ctx context.Context, maxAge time.Duration) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Client.now()
	cached := s.read()
	if maxAge < 0 {
		maxAge = s.MaxAge
		if cached != nil && cached.Healthy() {
			maxAge = max(s.MaxAge, s.HealthyMaxAge)
		}
	}
	if cached != nil && maxAge > 0 && now.Sub(cached.Time()) < maxAge {
		return *cached
	}
	snap := Snapshot{At: float64(now.UnixNano()) / 1e9, Configured: s.Client.Configured()}
	if !snap.Configured {
		snap.Note = "Set YOUTUBE_CLIENT_ID, YOUTUBE_CLIENT_SECRET and YOUTUBE_REFRESH_TOKEN to control the broadcast from here."
		return snap
	}
	mainKey, vertKey := s.key(), s.verticalKey()
	// One liveStreams call covers both keys (ingest health, and which
	// broadcast is bound to which stream)
	var healths map[string]*Ingest
	if mainKey != "" || vertKey != "" {
		var err error
		if healths, err = s.Client.StreamsHealth(ctx, []string{mainKey, vertKey}); err != nil {
			healths = map[string]*Ingest{}
			snap.IngestNote = AsError(err).Message
		}
	}
	b, live, vert, err := s.Client.Broadcasts(ctx, mainKey, vertKey, healths)
	if err != nil {
		ye := AsError(err)
		snap.Kind, snap.Note = ye.Kind, ye.Message
		snap.IngestNote = ""
		s.write(snap)
		return snap
	}
	// Viewer counts of every broadcast on air in one videos call (1 unit)
	var ids []string
	for _, x := range []*Broadcast{b, vert} {
		if x != nil && x.State == "active" {
			ids = append(ids, x.ID)
		}
	}
	if len(live) > 1 {
		for _, lb := range live {
			ids = append(ids, lb.ID)
		}
	}
	counts := map[string]*int{}
	if len(ids) > 0 {
		if c, err := s.Client.ViewersMany(ctx, ids); err == nil {
			counts = c
		}
	}
	for _, x := range []*Broadcast{b, vert} {
		if x != nil {
			x.Viewers = counts[x.ID]
		}
	}
	snap.Broadcast = b
	snap.LiveBroadcasts = []LiveBroadcast{}
	for _, lb := range live {
		switch {
		case b != nil && lb.ID == b.ID:
			lb = *b
		case vert != nil && lb.ID == vert.ID:
			lb = *vert
		default:
			lb.Viewers = counts[lb.ID]
		}
		snap.LiveBroadcasts = append(snap.LiveBroadcasts, LiveBroadcast{ID: lb.ID, Title: lb.Title,
			LiveChatID: lb.LiveChatID, Viewers: lb.Viewers, WatchURL: lb.WatchURL, BoundStreamID: lb.BoundStreamID})
	}
	if b == nil {
		snap.Note = "No active or upcoming broadcast on this channel."
	}
	if vertKey != "" {
		vi := &VerticalInfo{Broadcast: vert, Ingest: healths[vertKey]}
		switch {
		case vert != nil:
		case vi.Ingest != nil:
			vi.Note = "No broadcast is bound to the vertical stream key yet."
		default:
			vi.Note = "The vertical stream key was not found on this channel."
		}
		snap.Vertical = vi
	}
	snap.Available = true
	// Ingest health is best effort: it must not hide the broadcast info.
	if mainKey != "" && healths != nil {
		snap.Ingest = healths[mainKey]
		if snap.Ingest == nil && snap.IngestNote == "" {
			snap.IngestNote = "The configured stream key was not found on this channel."
		}
	}
	s.syncVerticalPrivacy(ctx, &snap, now)
	s.write(snap)
	return snap
}

// syncVerticalPrivacy is "vertical follows the primary's visibility" (on by
// default): whenever a fresh poll sees the two broadcasts with different
// visibility, it sets the vertical one to match. That covers a vertical
// broadcast YouTube created unlisted and every change made to the primary
// (WebUI, the watchdog's outage visibility, YouTube Studio). A failed change
// is not repeated for SyncRetry. Returns the visibility applied, or "".
func (s *Service) syncVerticalPrivacy(ctx context.Context, snap *Snapshot, now time.Time) string {
	if s.FollowPrivacy == nil || !s.FollowPrivacy() || snap.Vertical == nil {
		return ""
	}
	main, vert := snap.Broadcast, snap.Vertical.Broadcast
	if main == nil || vert == nil || main.ID == vert.ID {
		return ""
	}
	want := main.Privacy
	if !ValidPrivacy(want) || vert.Privacy == want {
		return ""
	}
	s.syncMu.Lock()
	if t, ok := s.syncTried[vert.ID]; ok && t.want == want && now.Sub(t.at) < SyncRetry {
		s.syncMu.Unlock()
		return ""
	}
	if s.syncTried == nil {
		s.syncTried = map[string]syncTry{}
	}
	s.syncTried[vert.ID] = syncTry{want, now}
	s.syncMu.Unlock()
	applied, err := s.Client.SetPrivacy(ctx, vert.ID, want)
	if err != nil {
		snap.Vertical.SyncNote = "Could not match the primary's visibility: " + AsError(err).Message
		return ""
	}
	if applied == "" {
		applied = want
	}
	vert.Privacy = applied
	if s.Record != nil {
		s.Record("visibility", "Vertical broadcast visibility set to "+applied+" to match the primary")
	}
	return applied
}

// Receiving lists the healthStatus values that mean YouTube receives usable
// data ("bad" = data arrives but with problems - still a working ingest).
var Receiving = []string{"good", "ok", "bad"}

// IsReceiving reports whether health is one of Receiving.
func IsReceiving(health string) bool { return contains(Receiving, health) }

var goLiveLifecycles = []string{"ready", "created", "testing", "testStarting"}

// Go Live assessment verdicts.
const (
	VerdictGoLive      = "go_live"      // transition it now
	VerdictRebind      = "rebind"       // bound to another stream; bind ours first
	VerdictStarting    = "starting"     // YouTube is already starting it
	VerdictNoBroadcast = "no_broadcast" // nothing to transition
	VerdictNoIngest    = "no_ingest"    // YouTube is not receiving us
	VerdictWrongState  = "wrong_state"  // Go Live does not apply
	VerdictLive        = "live"         // diagnostics only
)

// Assess says whether Go Live can be pressed on this broadcast with this
// ingest. Shared by the watchdog (decision) and the diagnostics page
// (explanation), so what the operator reads is what the watchdog does.
func Assess(b *Broadcast, in *Ingest) (verdict, reason string) {
	var ing Ingest
	if in != nil {
		ing = *in
	}
	if !IsReceiving(ing.Health) && ing.StreamStatus != "active" {
		return VerdictNoIngest, fmt.Sprintf("YouTube reports our stream as %s/%s - nothing to go live with",
			orDefault(ing.StreamStatus, "unknown"), orDefault(ing.Health, "no health"))
	}
	if b == nil {
		return VerdictNoBroadcast, "YouTube has no active or upcoming broadcast on this channel"
	}
	lc := b.Lifecycle
	if b.State == "active" || lc == "live" || lc == "liveStarting" {
		v := VerdictWrongState
		if lc == "liveStarting" {
			v = VerdictStarting
		}
		return v, "broadcast is already " + lc
	}
	if !contains(goLiveLifecycles, lc) {
		return VerdictWrongState, fmt.Sprintf("broadcast '%s' is %s, which Go Live does not apply to", b.Title, lc)
	}
	bound, ours := Str(b.BoundStreamID), ing.ID
	if bound != "" && ours != "" && bound != ours {
		return VerdictRebind, fmt.Sprintf("broadcast '%s' is bound to stream %s, not to ours (%s)", b.Title, bound, ours)
	}
	return VerdictGoLive, fmt.Sprintf("broadcast '%s' is %s and bound to our stream; ingest %s/%s",
		b.Title, lc, ing.StreamStatus, ing.Health)
}

// Diagnostics is everything YouTube knows about the channel's live setup,
// plus the watchdog's verdict on it.
type Diagnostics struct {
	At         float64     `json:"at"`
	Configured bool        `json:"configured"`
	Available  bool        `json:"available"`
	Note       string      `json:"note"`
	Streams    []Stream    `json:"streams"`
	OurStream  *Stream     `json:"our_stream"`
	Active     []Broadcast `json:"active"`
	Upcoming   []Broadcast `json:"upcoming"`
	Completed  []Broadcast `json:"completed"`
	Verdict    *string     `json:"verdict"`
	Reason     string      `json:"reason"`
}

// Diagnostics costs about 4 quota units and never fails.
func (s *Service) Diagnostics(ctx context.Context) Diagnostics {
	now := s.Client.now()
	out := Diagnostics{At: float64(now.UnixNano()) / 1e9, Streams: []Stream{}, Active: []Broadcast{},
		Upcoming: []Broadcast{}, Completed: []Broadcast{}}
	out.Configured = s.Client.Configured()
	if !out.Configured {
		out.Note = "YouTube API credentials are not set."
		return out
	}
	key := s.key()
	streams, err := s.Client.ListStreams(ctx)
	if err == nil {
		for i := range streams {
			if key != "" && streams[i].Key == key {
				streams[i].IsOurs = true
				st := streams[i]
				out.OurStream = &st
			}
		}
		out.Streams = streams
		for _, b := range []struct {
			status string
			n      int
			dst    *[]Broadcast
		}{{"active", 3, &out.Active}, {"upcoming", 5, &out.Upcoming}, {"completed", 3, &out.Completed}} {
			var list []Broadcast
			if list, err = s.Client.ListBroadcasts(ctx, b.status, b.n); err != nil {
				break
			}
			*b.dst = list
		}
	}
	if err != nil {
		out.Note = AsError(err).Message
		return out
	}
	out.Available = true
	if key != "" && out.OurStream == nil {
		out.Note = "The configured stream key does not belong to any stream on this channel."
	}
	var current *Broadcast
	if len(out.Active) > 0 {
		current = &out.Active[0]
	} else if len(out.Upcoming) > 0 {
		current = &out.Upcoming[0]
	}
	var ours *Ingest
	if out.OurStream != nil {
		ours = &Ingest{ID: out.OurStream.ID, StreamStatus: Str(out.OurStream.StreamStatus), Health: Str(out.OurStream.Health)}
	}
	verdict, reason := Assess(current, ours)
	if current != nil && current.State == "active" && current.Lifecycle == "live" {
		verdict, reason = VerdictLive, fmt.Sprintf("'%s' is live", current.Title)
	}
	out.Verdict, out.Reason = &verdict, reason
	return out
}
