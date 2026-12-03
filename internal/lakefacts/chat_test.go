package lakefacts

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

func ptr[T any](v T) *T { return &v }

type fakeYT struct {
	snap     youtube.Snapshot
	messages map[string][]map[string]any
	sent     map[string]string
	failSend map[string]bool
	lists    int
	invalid  int
}

func (f *fakeYT) Snapshot(context.Context, time.Duration) youtube.Snapshot { return f.snap }
func (f *fakeYT) Invalidate()                                              { f.invalid++ }
func (f *fakeYT) GetBroadcast(context.Context, string) (*youtube.Broadcast, error) {
	return nil, nil
}
func (f *fakeYT) Viewers(context.Context, string) (*int, error) { return nil, nil }
func (f *fakeYT) ChatMessages(_ context.Context, chatID, token string, n int) (*youtube.ChatPage, error) {
	f.lists++
	return &youtube.ChatPage{Items: f.messages[chatID], NextPageToken: "tok-" + chatID}, nil
}
func (f *fakeYT) SendChatMessage(_ context.Context, chatID, text string) error {
	if f.failSend[chatID] {
		return &youtube.Error{Kind: "api_error", Message: "chat ended"}
	}
	if f.sent == nil {
		f.sent = map[string]string{}
	}
	f.sent[chatID] = text
	return nil
}

func msg(id, cid, name, text string, at time.Time) map[string]any {
	return map[string]any{"id": id,
		"snippet":       map[string]any{"type": "textMessageEvent", "publishedAt": at.UTC().Format(time.RFC3339Nano), "displayMessage": text},
		"authorDetails": map[string]any{"channelId": cid, "displayName": name}}
}

func TestParseAnswer(t *testing.T) {
	ch := []string{"Yellow perch", "Lake trout", "Pike"}
	for in, want := range map[string]int{"b": 1, " (A) ": 0, "C!": 2, "d": -1, "a nice day": -1, "lake TROUT": 1, "": -1, "[b].": 1} {
		if got := ParseAnswer(in, ch); got != want {
			t.Errorf("%q = %d, want %d", in, got, want)
		}
	}
	if CleanName("@ 🐟Bob\x07  the\tFisher ") != "Bob theFisher" || CleanName("😀") != "Viewer" {
		t.Error(CleanName("@ 🐟Bob\x07  the\tFisher "))
	}
}

func TestScoringAndMessage(t *testing.T) {
	st := newStore(t)
	at := t0
	msgs := []map[string]any{
		msg("1", "c1", "Ann", "a", at.Add(2*time.Second)),
		msg("2", "c2", "Ben", "b", at.Add(1*time.Second)),
		msg("3", "c1", "Ann", "b", at.Add(3*time.Second)), // second answer ignored
		msg("4", "c3", "Cat", "A", at.Add(4*time.Second)),
		msg("5", "c4", "Dan", "a", at.Add(60*time.Second)), // after the window
	}
	ans := CollectAnswers(msgs, []string{"x", "y", "z"}, float64(at.Unix()), float64(at.Unix()+30))
	if len(ans) != 3 || ans[0].Name != "Ben" || ans[1].Name != "Ann" || ans[1].Choice != 0 {
		t.Fatalf("%+v", ans)
	}
	sum := st.ScoreRound(ans, 0, t0)
	if len(sum.Winners) != 2 || sum.Winners[0] != "Ann" || sum.Wrong != 1 {
		t.Fatalf("%+v", sum)
	}
	p := st.LoadPlayers()
	if p.Players["c1"].Points != 15 || p.Players["c3"].Points != 10 || p.Players["c2"].Wrong != 1 || p.Rounds != 1 {
		t.Fatalf("%+v", p)
	}
	// Two more right answers: a 3-streak milestone and a streak bonus
	st.ScoreRound([]Answer{{"c1", "Ann", 0, 0}}, 0, t0)
	sum = st.ScoreRound([]Answer{{"c1", "Ann", 0, 0}}, 0, t0)
	if len(sum.Streaks) != 1 || sum.Streaks[0].N != 3 || st.LoadPlayers().Players["c1"].Points != 15+17+19 {
		t.Fatalf("%+v %+v", sum, st.LoadPlayers().Players["c1"])
	}
	it := Item{Kind: "quiz", Choices: []string{"Yellow perch", "b"}, Answer: 0}
	rng := rand.New(rand.NewSource(3))
	var many []string
	for i := 0; i < 40; i++ {
		many = append(many, fmt.Sprintf("Player%02d", i))
	}
	m := ComposeMessage(it, Summary{Winners: many, Answers: 40, Streaks: []Streak{{"Player01", 5}}, Jabs: []Streak{{"Z", 3}}}, Sanitize(nil), rng)
	if utf8.RuneCountInString(m) > 200 || !strings.HasPrefix(m, "✅ Answer: A. Yellow perch — ") || !strings.Contains(m, " more") {
		t.Fatalf("%d %q", utf8.RuneCountInString(m), m)
	}
	if ComposeMessage(it, Summary{}, Sanitize(nil), rng) != "" {
		t.Error("no answers, no message")
	}
	st.SetHidden("c1", true)
	if lb := st.Leaderboard(5); len(lb) != 1 || lb[0].ID != "c3" {
		t.Fatalf("%+v", lb)
	}
	st.ResetLeaderboard()
	if p := st.LoadPlayers(); len(p.Players) != 1 || !p.Players["c1"].Hidden || p.Players["c1"].Points != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestRoundAcrossTwoRooms(t *testing.T) {
	st := newStore(t)
	set := Sanitize(map[string]any{"chat_enabled": true})
	main := &youtube.Broadcast{ID: "b1", State: "active", LiveChatID: ptr("chat-main"), Viewers: ptr(5), Latency: ptr("low")}
	yt := &fakeYT{snap: youtube.Snapshot{Configured: true, Available: true, Broadcast: main,
		LiveBroadcasts: []youtube.LiveBroadcast{{ID: "b1", LiveChatID: ptr("chat-main"), Viewers: ptr(5)},
			{ID: "v1", LiveChatID: ptr("chat-vert"), Viewers: ptr(3)}}},
		messages: map[string][]map[string]any{
			"chat-main": {msg("1", "c1", "Ann", "a", t0.Add(time.Second))},
			"chat-vert": {msg("2", "c2", "Ben", "b", t0.Add(2*time.Second)), msg("3", "c1", "Ann", "b", t0.Add(3*time.Second))},
		}}
	g := &Game{Store: st, YT: yt, Rand: rand.New(rand.NewSource(1))}
	rooms, why := g.Ready(context.Background(), set, t0)
	if len(rooms) != 2 || rooms[0] != "chat-main" || why != "" {
		t.Fatalf("%v %q", rooms, why)
	}
	if d, src := g.StreamDelay(context.Background(), set); d != 14 || !strings.Contains(src, "low") {
		t.Fatal(d, src)
	}
	it := Item{Kind: "quiz", Question: "Q?", Choices: []string{"x", "y"}, Answer: 0}
	r := g.PlayRound(context.Background(), it, rooms, float64(t0.Unix()), float64(t0.Unix()+30), set, t0)
	if r.Answers != 2 || r.Correct != 1 || r.PostedRooms != 2 || r.Error != "" || yt.sent["chat-vert"] == "" {
		t.Fatalf("%+v", r)
	}
	if used := st.QuotaUsed(t0); used != 2*CostList+2*CostInsert {
		t.Fatalf("quota %d", used)
	}
	// The vertical room's post failing is not fatal for the round
	yt.failSend = map[string]bool{"chat-vert": true}
	yt.messages["chat-main"] = append(yt.messages["chat-main"], msg("9", "c9", "Eve", "a", t0.Add(40*time.Second)))
	yt.messages["chat-vert"] = append(yt.messages["chat-vert"], msg("8", "c8", "Gus", "a", t0.Add(41*time.Second)))
	r = g.PlayRound(context.Background(), it, rooms, float64(t0.Unix()+35), float64(t0.Unix()+60), set, t0)
	if r.PostedRooms != 1 || r.Error != "second chat: chat ended" || r.Answers != 2 {
		t.Fatalf("%+v", r)
	}
	// Nobody watching: no round
	yt.snap.Broadcast.Viewers, yt.snap.LiveBroadcasts = ptr(0), nil
	if rooms, why := g.Ready(context.Background(), set, t0); rooms != nil || why != "nobody is watching right now" {
		t.Fatal(rooms, why)
	}
	// Main room failure invalidates the snapshot
	yt.failSend = map[string]bool{"chat-main": true}
	yt.messages["chat-main"] = append(yt.messages["chat-main"], msg("10", "c10", "Fay", "b", t0.Add(70*time.Second)))
	r = g.PlayRound(context.Background(), it, []string{"chat-main"}, 0, float64(t0.Unix()+100), set, t0)
	if r.Error != "chat ended" || yt.invalid != 1 {
		t.Fatalf("%+v", r)
	}
	if st.chatState().LastRound == nil || st.chatState().PageTokens["chat-main"] == nil {
		t.Error("state not saved")
	}
	_ = errors.New
}

func TestRoundPostsOnlyWhereAnswered(t *testing.T) {
	st := newStore(t)
	set := Sanitize(map[string]any{"chat_enabled": true})
	yt := &fakeYT{messages: map[string][]map[string]any{
		"chat-vert": {msg("1", "c1", "Ann", "a", t0.Add(time.Second))},
	}}
	g := &Game{Store: st, YT: yt, Rand: rand.New(rand.NewSource(1))}
	it := Item{Kind: "quiz", Question: "Q?", Choices: []string{"x", "y"}, Answer: 0}
	r := g.PlayRound(context.Background(), it, []string{"chat-main", "chat-vert"}, float64(t0.Unix()), float64(t0.Unix()+30), set, t0)
	if r.PostedRooms != 1 || yt.sent["chat-vert"] == "" || yt.sent["chat-main"] != "" {
		t.Fatalf("%+v %v", r, yt.sent)
	}
	if used := st.QuotaUsed(t0); used != 2*CostList+CostInsert {
		t.Fatalf("quota %d", used)
	}
}

func TestTargetsSkipRoomsWithoutViewers(t *testing.T) {
	set := Sanitize(map[string]any{"chat_enabled": true})
	targets := func(mainV, vertV *int) []string {
		main := &youtube.Broadcast{ID: "b1", State: "active", LiveChatID: ptr("chat-main"), Viewers: mainV}
		yt := &fakeYT{snap: youtube.Snapshot{Configured: true, Available: true, Broadcast: main,
			LiveBroadcasts: []youtube.LiveBroadcast{{ID: "b1", LiveChatID: ptr("chat-main"), Viewers: mainV},
				{ID: "v1", LiveChatID: ptr("chat-vert"), Viewers: vertV}}}}
		g := &Game{Store: newStore(t), YT: yt}
		ids, _, _ := g.Targets(context.Background(), set, t0)
		return ids
	}
	for _, c := range []struct {
		main, vert *int
		want       string
	}{{ptr(4), ptr(0), "chat-main"}, {ptr(4), nil, "chat-main,chat-vert"}, {ptr(0), ptr(2), "chat-vert"}, {ptr(0), ptr(0), "chat-main,chat-vert"}} {
		if got := strings.Join(targets(c.main, c.vert), ","); got != c.want {
			t.Errorf("main %v vert %v: %s, want %s", *ptrOr(c.main), *ptrOr(c.vert), got, c.want)
		}
	}
}

func ptrOr(p *int) *int {
	if p == nil {
		return ptr(-1)
	}
	return p
}
