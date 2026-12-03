package lakefacts

import (
	"context"
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // YouTube's quota day is Pacific time, also on Windows
	"unicode/utf8"

	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// The chat game. While a quiz is on stream, viewers answer in the YouTube
// live chat with A-D. When the answer is revealed the chat is read once,
// everyone's FIRST answer is scored, one result message is posted, and a
// leaderboard is kept that the overlay shows every few cards.
//
// YouTube quota (10,000 units a day, shared with the broadcast controls and
// the watchdog) is the scarce resource: one list (5 units) per quiz per
// room, at most one insert (50) per room and only when someone answered,
// and a daily budget of its own (chat_quota_daily). With the vertical
// stream on, every live broadcast's room is read and posted to.
//
// Chat text is untrusted: only a lone answer letter (or the exact choice
// text) is ever read, and names are cleaned before they are drawn.

// Quota costs and limits.
const (
	CostList            = 5
	CostInsert          = 50
	maxChatLen          = 200
	maxPlayers          = 5000
	snapshotMaxAge      = 600 * time.Second
	extraLookupMaxAge   = 600
	pointsCorrect       = 10
	pointsFastest       = 5
	streakBonusStep     = 2
	streakBonusMax      = 10
	postMargin          = 2
	keepMessagesSeconds = 900
)

var (
	winMilestones  = map[int]bool{3: true, 5: true, 10: true, 15: true, 20: true, 25: true, 30: true, 40: true, 50: true, 75: true, 100: true}
	missMilestones = map[int]bool{3: true, 6: true, 10: true}
	correctLines   = []string{"Nailed it: {names}", "Spot on: {names}", "Correct: {names}", "Sharp eyes: {names}",
		"Top marks: {names}", "Right on the money: {names}", "Lake smarts on show: {names}"}
	nobodyLines = []string{"Nobody got that one. Tricky!", "That one stumped the whole dock.",
		"No winners this round. Next one's yours.", "The lake keeps its secrets this time."}
	streakLines = []string{"{name} is on a {n}-answer streak!", "{n} in a row for {name}!",
		"{name} can't miss: {n} straight!", "Somebody stop {name}: {n} in a row!"}
	jabLines = []string{"{name}, {n} misses in a row. The fish are starting to worry.",
		"{name}: {n} wrong and still paddling. Respect.",
		"{name}, that's {n} in a row the lake has won. Comeback time!",
		"Hang in there {name}, {n} misses. Even loons miss a dive.",
		"{name} is {n} for 0 lately. We admire the confidence."}
	// AutoDelay is how far behind the encoder a typical viewer is, by the
	// broadcast's latency setting (YouTube's buffer plus our relay).
	AutoDelay = map[string]int{"normal": 30, "low": 14, "ultraLow": 7}
)

// ChatAPI is the part of YouTube the game uses.
type ChatAPI interface {
	Snapshot(ctx context.Context, maxAge time.Duration) youtube.Snapshot
	Invalidate()
	GetBroadcast(ctx context.Context, id string) (*youtube.Broadcast, error)
	Viewers(ctx context.Context, id string) (*int, error)
	ChatMessages(ctx context.Context, chatID, pageToken string, maxResults int) (*youtube.ChatPage, error)
	SendChatMessage(ctx context.Context, chatID, text string) error
}

// ServiceChat adapts the shared YouTube service.
type ServiceChat struct{ *youtube.Service }

// GetBroadcast looks one broadcast up.
func (s ServiceChat) GetBroadcast(ctx context.Context, id string) (*youtube.Broadcast, error) {
	return s.Client.GetBroadcast(ctx, id)
}

// Viewers is the concurrent viewer count.
func (s ServiceChat) Viewers(ctx context.Context, id string) (*int, error) {
	return s.Client.Viewers(ctx, id)
}

// ChatMessages lists a room.
func (s ServiceChat) ChatMessages(ctx context.Context, chatID, token string, n int) (*youtube.ChatPage, error) {
	return s.Client.ChatMessages(ctx, chatID, token, n)
}

// SendChatMessage posts to a room.
func (s ServiceChat) SendChatMessage(ctx context.Context, chatID, text string) error {
	return s.Client.SendChatMessage(ctx, chatID, text)
}

func errMsg(err error) string { return youtube.AsError(err).Message }

// ---- quota ----------------------------------------------------------------------

var pacific = func() *time.Location {
	if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		return loc
	}
	return time.FixedZone("PST", -8*3600)
}()

// PacificDay is YouTube's quota day (resets at midnight Pacific).
func PacificDay(t time.Time) string { return t.In(pacific).Format("2006-01-02") }

type extraRoom struct {
	VideoID string  `json:"video_id"`
	At      float64 `json:"at"`
	ChatID  *string `json:"chat_id"`
	Viewers *int    `json:"viewers"`
}

// Round is the record of one quiz round in the chat.
type Round struct {
	At          int64  `json:"at"`
	Question    string `json:"question"`
	Answers     int    `json:"answers"`
	Correct     int    `json:"correct"`
	Posted      bool   `json:"posted"`
	Message     string `json:"message"`
	Error       string `json:"error"`
	Rooms       int    `json:"rooms"`
	PostedRooms int    `json:"posted_rooms"`
}

// chatState is lake_facts_chat.json.
type chatState struct {
	Quota      map[string]int     `json:"quota"`
	ChatID     string             `json:"chat_id,omitempty"`
	PageToken  *string            `json:"page_token,omitempty"`
	PageTokens map[string]*string `json:"page_tokens,omitempty"`
	ExtraRoom  *extraRoom         `json:"extra_room,omitempty"`
	LastRound  *Round             `json:"last_round,omitempty"`
}

func (s *Store) loadChat() chatState {
	var st chatState
	readJSON(s.ChatFile(), &st)
	if st.Quota == nil {
		st.Quota = map[string]int{}
	}
	return st
}

func (s *Store) updateChat(fn func(*chatState)) {
	s.chat.Lock()
	defer s.chat.Unlock()
	st := s.loadChat()
	fn(&st)
	_ = writeJSON(s.ChatFile(), st)
}

func (s *Store) chatState() chatState {
	s.chat.Lock()
	defer s.chat.Unlock()
	return s.loadChat()
}

// QuotaUsed is the units the game spent today.
func (s *Store) QuotaUsed(now time.Time) int { return s.chatState().Quota[PacificDay(now)] }

// QuotaLeft is what is left of today's budget.
func (s *Store) QuotaLeft(set Settings, now time.Time) int {
	return max(0, set.ChatQuotaDaily-s.QuotaUsed(now))
}

func (s *Store) spend(units int, now time.Time) {
	s.updateChat(func(st *chatState) {
		day := PacificDay(now)
		st.Quota[day] += units
		var days []string
		for d := range st.Quota {
			days = append(days, d)
		}
		sort.Strings(days)
		for i := 0; i < len(days)-14; i++ {
			delete(st.Quota, days[i])
		}
	})
}

// ---- reading answers ---------------------------------------------------------

var letterRE = regexp.MustCompile(`^[\s(\[]*([A-Da-d])[\s)\].:!,]*$`)

// ParseAnswer is the choice a chat message picks, or -1: a lone letter
// ("b", "B)", "(b)", "B!") or the exact text of a choice. Anything longer is
// ordinary chat ("a nice day" is never answer A).
func ParseAnswer(text string, choices []string) int {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > 80 {
		return -1
	}
	if mm := letterRE.FindStringSubmatch(text); mm != nil {
		idx := strings.Index("ABCD", strings.ToUpper(mm[1]))
		if idx < len(choices) {
			return idx
		}
		return -1
	}
	if n := Norm(text); n != "" {
		for i, c := range choices {
			if n == Norm(c) {
				return i
			}
		}
	}
	return -1
}

// parseTime is YouTube's RFC 3339 publishedAt in epoch seconds.
func parseTime(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return float64(t.UnixNano()) / 1e9, true
}

var spacesRE = regexp.MustCompile(`\s+`)

// CleanName makes a display name safe to draw and echo: no control
// characters, no glyphs the font lacks (emoji, CJK), at most 24 characters.
func CleanName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 32 && r < 0x2000 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(spacesRE.ReplaceAllString(b.String(), " "))
	out = strings.TrimSpace(strings.TrimLeft(out, "@"))
	if r := []rune(out); len(r) > 24 {
		out = string(r[:24])
	}
	if out == "" {
		return "Viewer"
	}
	return out
}

// Answer is one viewer's first answer in a round.
type Answer struct {
	ChannelID string
	Name      string
	Choice    int
	At        float64
}

// CollectAnswers is each viewer's FIRST answer in [start, end], oldest first.
func CollectAnswers(messages []map[string]any, choices []string, start, end float64) []Answer {
	var rows []Answer
	for _, msg := range messages {
		sn, author := m(msg["snippet"]), m(msg["authorDetails"])
		if t, ok := sn["type"]; ok && t != nil && t != "textMessageEvent" {
			continue
		}
		cid := str(author["channelId"])
		if cid == "" {
			cid = str(sn["authorChannelId"])
		}
		when, ok := parseTime(sn["publishedAt"])
		if cid == "" || !ok || when < start || when > end {
			continue
		}
		text := str(sn["displayMessage"])
		if text == "" {
			text = str(m(sn["textMessageDetails"])["messageText"])
		}
		idx := ParseAnswer(text, choices)
		if idx < 0 {
			continue
		}
		rows = append(rows, Answer{cid, CleanName(str(author["displayName"])), idx, when})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.At != b.At {
			return a.At < b.At
		}
		if a.ChannelID != b.ChannelID {
			return a.ChannelID < b.ChannelID
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Choice < b.Choice
	})
	seen := map[string]bool{}
	var out []Answer
	for _, r := range rows {
		if !seen[r.ChannelID] {
			seen[r.ChannelID] = true
			out = append(out, r)
		}
	}
	return out
}

// ---- players and the leaderboard ----------------------------------------------

// Player is one viewer on the leaderboard.
type Player struct {
	ID         string `json:"id,omitempty"` // set on leaderboard rows, not stored
	Name       string `json:"name"`
	Points     int    `json:"points"`
	Correct    int    `json:"correct"`
	Wrong      int    `json:"wrong"`
	Streak     int    `json:"streak"`
	BestStreak int    `json:"best_streak"`
	MissStreak int    `json:"miss_streak"`
	LastSeen   int64  `json:"last_seen"`
	Hidden     bool   `json:"hidden"`
}

// Players is lake_facts_players.json.
type Players struct {
	Players map[string]Player `json:"players"`
	Rounds  int               `json:"rounds"`
	Since   string            `json:"since"`
}

func (s *Store) loadPlayers() Players {
	var p Players
	readJSON(s.PlayersFile(), &p)
	if p.Players == nil {
		p.Players = map[string]Player{}
	}
	if p.Since == "" {
		p.Since = Day(s.now())
	}
	return p
}

// LoadPlayers returns the leaderboard data.
func (s *Store) LoadPlayers() Players {
	s.chat.Lock()
	defer s.chat.Unlock()
	return s.loadPlayers()
}

func (s *Store) updatePlayers(fn func(*Players)) {
	s.chat.Lock()
	defer s.chat.Unlock()
	p := s.loadPlayers()
	fn(&p)
	_ = writeJSON(s.PlayersFile(), p)
}

// Streak is a name and a count for the result message.
type Streak struct {
	Name string
	N    int
}

// Summary is one scored round.
type Summary struct {
	Winners []string // fastest first
	Wrong   int
	Streaks []Streak
	Jabs    []Streak
	Answers int
}

// ScoreRound applies a round to the leaderboard.
func (s *Store) ScoreRound(answers []Answer, correct int, now time.Time) Summary {
	sum := Summary{Answers: len(answers)}
	s.updatePlayers(func(data *Players) {
		first := true
		for _, a := range answers {
			p, ok := data.Players[a.ChannelID]
			if !ok {
				p = Player{}
			}
			p.Name, p.LastSeen = a.Name, now.Unix()
			if a.Choice == correct {
				p.Correct++
				p.Streak++
				p.MissStreak = 0
				p.BestStreak = max(p.BestStreak, p.Streak)
				bonus := min(streakBonusMax, (p.Streak-1)*streakBonusStep)
				p.Points += pointsCorrect + bonus
				if first {
					p.Points += pointsFastest
				}
				first = false
				if !p.Hidden {
					sum.Winners = append(sum.Winners, a.Name)
					if winMilestones[p.Streak] {
						sum.Streaks = append(sum.Streaks, Streak{a.Name, p.Streak})
					}
				}
			} else {
				p.Wrong++
				p.Streak = 0
				p.MissStreak++
				sum.Wrong++
				if missMilestones[p.MissStreak] && !p.Hidden {
					sum.Jabs = append(sum.Jabs, Streak{a.Name, p.MissStreak})
				}
			}
			data.Players[a.ChannelID] = p
		}
		data.Rounds++
		if len(data.Players) > maxPlayers {
			type kv struct {
				id string
				p  Player
			}
			var all []kv
			for id, p := range data.Players {
				all = append(all, kv{id, p})
			}
			sort.Slice(all, func(i, j int) bool {
				if all[i].p.Points != all[j].p.Points {
					return all[i].p.Points > all[j].p.Points
				}
				return all[i].p.LastSeen > all[j].p.LastSeen
			})
			data.Players = map[string]Player{}
			for _, e := range all[:maxPlayers] {
				data.Players[e.id] = e.p
			}
		}
	})
	return sum
}

func sortPlayers(rows []Player, byCorrect bool) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Points != b.Points {
			return a.Points > b.Points
		}
		if byCorrect && a.Correct != b.Correct {
			return a.Correct > b.Correct
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
}

// Leaderboard is the top visible players with points.
func (s *Store) Leaderboard(limit int) []Player {
	var rows []Player
	for id, p := range s.LoadPlayers().Players {
		if !p.Hidden && p.Points > 0 {
			p.ID = id
			rows = append(rows, p)
		}
	}
	sortPlayers(rows, true)
	return rows[:min(limit, len(rows))]
}

// SetHidden hides (or shows) a player on the leaderboard.
func (s *Store) SetHidden(id string, hidden bool) bool {
	found := false
	s.updatePlayers(func(d *Players) {
		if p, ok := d.Players[id]; ok {
			p.Hidden = hidden
			d.Players[id] = p
			found = true
		}
	})
	return found
}

// ResetLeaderboard clears the scores (hidden players stay hidden).
func (s *Store) ResetLeaderboard() {
	s.updatePlayers(func(d *Players) {
		keep := map[string]Player{}
		for id, p := range d.Players {
			if p.Hidden {
				keep[id] = Player{Name: p.Name, Hidden: true}
			}
		}
		d.Players, d.Rounds, d.Since = keep, 0, Day(s.now())
	})
}

// ---- the chat message --------------------------------------------------------

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// names is "@A, @B +2 more" within room characters.
func names(list []string, room int) string {
	var shown []string
	for i, n := range list {
		rest := len(list) - i - 1
		trial := strings.Join(append(append([]string(nil), shown...), "@"+n), ", ")
		if rest > 0 {
			trial += fmt.Sprintf(" +%d more", rest)
		}
		if runeLen(trial) > room && len(shown) > 0 {
			return strings.Join(shown, ", ") + fmt.Sprintf(" +%d more", len(list)-len(shown))
		}
		shown = append(shown, "@"+n)
	}
	return strings.Join(shown, ", ")
}

func fill(tmpl string, kv ...string) string { return strings.NewReplacer(kv...).Replace(tmpl) }

// ComposeMessage is the chat line (at most 200 characters) for a finished
// round, or "" when nobody answered.
func ComposeMessage(it Item, sum Summary, set Settings, rng *rand.Rand) string {
	if sum.Answers == 0 {
		return ""
	}
	head := fmt.Sprintf("✅ Answer: %c. %s", "ABCD"[it.Answer], it.Choices[it.Answer])
	var body string
	if len(sum.Winners) > 0 {
		line := correctLines[rng.Intn(len(correctLines))]
		room := maxChatLen - runeLen(head) - runeLen(line) - 2
		body = fill(line, "{names}", names(sum.Winners, max(20, room)))
	} else {
		body = nobodyLines[rng.Intn(len(nobodyLines))]
	}
	msg := head + " — " + body
	var extras []string
	if len(sum.Streaks) > 0 {
		best := sum.Streaks[0]
		for _, st := range sum.Streaks[1:] {
			if st.N > best.N {
				best = st
			}
		}
		extras = append(extras, "🔥 "+fill(streakLines[rng.Intn(len(streakLines))], "{name}", "@"+best.Name, "{n}", fmt.Sprint(best.N)))
	}
	if set.ChatJabs && len(sum.Jabs) > 0 {
		j := sum.Jabs[rng.Intn(len(sum.Jabs))]
		extras = append(extras, "😅 "+fill(jabLines[rng.Intn(len(jabLines))], "{name}", "@"+j.Name, "{n}", fmt.Sprint(j.N)))
	}
	for _, e := range extras {
		if runeLen(msg)+1+runeLen(e) <= maxChatLen {
			msg += " " + e
		}
	}
	if r := []rune(msg); len(r) > maxChatLen {
		msg = string(r[:maxChatLen])
	}
	return msg
}

// ---- one round, end to end -------------------------------------------------

// Game plays the chat rounds.
type Game struct {
	Store *Store
	YT    ChatAPI // nil = the YouTube API is not set up
	Rand  *rand.Rand

	round      sync.Mutex
	recent     []map[string]any // chat from the last keepMessagesSeconds
	seen       map[string]bool
	lastClosed float64 // end of the previous round's answer window
}

func (g *Game) rng() *rand.Rand {
	if g.Rand == nil {
		g.Rand = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return g.Rand
}

func (g *Game) extraRoom(ctx context.Context, set Settings, now time.Time) (string, *int) {
	vid := set.ChatExtraVideoID
	if vid == "" {
		return "", nil
	}
	ts := float64(now.UnixNano()) / 1e9
	if c := g.Store.chatState().ExtraRoom; c != nil && c.VideoID == vid && ts-c.At < extraLookupMaxAge {
		return youtube.Str(c.ChatID), c.Viewers
	}
	var chatID *string
	var viewers *int
	if b, err := g.YT.GetBroadcast(ctx, vid); err == nil {
		if b != nil && b.State == "active" && youtube.Str(b.LiveChatID) != "" {
			chatID = b.LiveChatID
			viewers, _ = g.YT.Viewers(ctx, vid)
		}
		g.Store.spend(2, now)
	}
	g.Store.updateChat(func(st *chatState) {
		st.ExtraRoom = &extraRoom{VideoID: vid, At: ts, ChatID: chatID, Viewers: viewers}
	})
	return youtube.Str(chatID), viewers
}

// RoomsAnswered is the set of chat rooms the counted answers came from
// (messages are tagged with their room when read).
func RoomsAnswered(messages []map[string]any, answers []Answer) map[string]bool {
	type key struct {
		cid string
		at  float64
	}
	wanted := map[key]bool{}
	for _, a := range answers {
		wanted[key{a.ChannelID, a.At}] = true
	}
	rooms := map[string]bool{}
	for _, msg := range messages {
		sn, author := m(msg["snippet"]), m(msg["authorDetails"])
		cid := str(author["channelId"])
		if cid == "" {
			cid = str(sn["authorChannelId"])
		}
		when, ok := parseTime(sn["publishedAt"])
		if !ok || !wanted[key{cid, when}] {
			continue
		}
		room := str(msg["_room"])
		if room == "" {
			room = str(sn["liveChatId"])
		}
		if room != "" {
			rooms[room] = true
		}
	}
	return rooms
}

// Targets returns the live chat ids (the main broadcast's room first) and
// the total viewers (nil when YouTube reports none); empty with a reason
// when the game cannot run now.
func (g *Game) Targets(ctx context.Context, set Settings, now time.Time) ([]string, *int, string) {
	if g.YT == nil {
		return nil, nil, "YouTube API is not set up (client id, secret and refresh token)"
	}
	snap := g.YT.Snapshot(ctx, snapshotMaxAge)
	if !snap.Configured {
		return nil, nil, "YouTube API is not set up (client id, secret and refresh token)"
	}
	type room struct {
		id      string
		viewers *int
	}
	var rooms []room
	reason := ""
	b := snap.Broadcast
	switch {
	case !snap.Available || b == nil:
		reason = snap.Note
		if reason == "" {
			reason = "no live broadcast"
		}
	case b.State != "active":
		reason = "the broadcast is not live"
	case youtube.Str(b.LiveChatID) == "":
		reason = "this broadcast has no live chat"
	default:
		rooms = append(rooms, room{*b.LiveChatID, b.Viewers})
	}
	if snap.Available && set.ChatAllBroadcasts {
		for _, lb := range snap.LiveBroadcasts {
			if youtube.Str(lb.LiveChatID) != "" {
				rooms = append(rooms, room{*lb.LiveChatID, lb.Viewers})
			}
		}
	}
	if snap.Available {
		if id, v := g.extraRoom(ctx, set, now); id != "" {
			rooms = append(rooms, room{id, v})
		}
	}
	seen := map[string]bool{}
	var ids []string
	var counts []*int
	for _, r := range rooms {
		if !seen[r.id] {
			seen[r.id] = true
			ids = append(ids, r.id)
			counts = append(counts, r.viewers)
		}
	}
	// A room nobody is watching (often the vertical one) is not worth a read
	// on every quiz: skip it while another room has (or may have) viewers
	watched := false
	for _, c := range counts {
		if c == nil || *c != 0 {
			watched = true
		}
	}
	if watched {
		var keptIDs []string
		var keptCounts []*int
		for i, c := range counts {
			if c == nil || *c != 0 {
				keptIDs, keptCounts = append(keptIDs, ids[i]), append(keptCounts, c)
			}
		}
		ids, counts = keptIDs, keptCounts
	}
	if len(ids) == 0 {
		if reason == "" {
			reason = "no live broadcast"
		}
		return nil, nil, reason
	}
	known, sum := 0, 0
	for _, c := range counts {
		if c != nil {
			known++
			sum += *c
		}
	}
	var total *int
	if known == len(counts) || sum > 0 {
		total = &sum
	}
	return ids, total, ""
}

// Ready decides, when a quiz goes up, whether the chat game plays it.
func (g *Game) Ready(ctx context.Context, set Settings, now time.Time) ([]string, string) {
	if !set.ChatEnabled {
		return nil, "off"
	}
	if g.Store.QuotaLeft(set, now) < CostList {
		return nil, "today's YouTube quota budget for the chat game is used up"
	}
	ids, viewers, reason := g.Targets(ctx, set, now)
	if len(ids) == 0 {
		return nil, reason
	}
	if viewers != nil && *viewers == 0 {
		return nil, "nobody is watching right now"
	}
	return ids, ""
}

// fetch reads everything since the previous round in one room (one call,
// two if the saved page token expired).
func (g *Game) fetch(ctx context.Context, chatID string, now time.Time) ([]map[string]any, error) {
	st := g.Store.chatState()
	var token string
	if t, ok := st.PageTokens[chatID]; ok {
		token = youtube.Str(t)
	} else if st.ChatID == chatID {
		token = youtube.Str(st.PageToken) // written by older versions
	}
	page, err := g.YT.ChatMessages(ctx, chatID, token, 2000)
	g.Store.spend(CostList, now)
	if err != nil {
		if token == "" {
			return nil, err
		}
		if page, err = g.YT.ChatMessages(ctx, chatID, "", 2000); err != nil {
			return nil, err
		}
		g.Store.spend(CostList, now)
	}
	next := page.NextPageToken
	g.Store.updateChat(func(s *chatState) {
		s.ChatID, s.PageToken = chatID, &next
		if s.PageTokens == nil {
			s.PageTokens = map[string]*string{}
		}
		s.PageTokens[chatID] = &next
		for k := range s.PageTokens { // old broadcasts' chats are dead
			if len(s.PageTokens) <= 4 {
				break
			}
			if k != chatID {
				delete(s.PageTokens, k)
			}
		}
	})
	return page.Items, nil
}

// remember keeps recent chat: rounds are scored a stream delay after their
// card, so one read can already hold early answers to the next quiz.
func (g *Game) remember(messages []map[string]any, now float64) {
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	for _, msg := range messages {
		if id := str(msg["id"]); id != "" {
			if g.seen[id] {
				continue
			}
			g.seen[id] = true
		}
		g.recent = append(g.recent, msg)
	}
	cutoff := now - keepMessagesSeconds
	keep := g.recent[:0:0]
	for _, msg := range g.recent {
		if t, _ := parseTime(m(msg["snippet"])["publishedAt"]); t >= cutoff {
			keep = append(keep, msg)
		}
	}
	g.recent = keep
	if len(g.seen) > 20000 {
		g.seen = map[string]bool{}
		for _, msg := range keep {
			if id := str(msg["id"]); id != "" {
				g.seen[id] = true
			}
		}
	}
}

// StreamDelay is how long after the encoder viewers see a frame.
func (g *Game) StreamDelay(ctx context.Context, set Settings) (int, string) {
	if !set.ChatDelayAuto {
		return set.ChatDelaySeconds, "manual"
	}
	latency := ""
	if g.YT != nil {
		if b := g.YT.Snapshot(ctx, snapshotMaxAge).Broadcast; b != nil {
			latency = youtube.Str(b.Latency)
		}
	}
	if d, ok := AutoDelay[latency]; ok {
		return d, "auto: YouTube latency is set to " + latency
	}
	return AutoDelay["normal"], "auto: latency setting unknown, assuming normal"
}

// PlayRound reads the chat rooms, scores and posts. Call it once the answer
// has reached viewers (reveal + stream delay). It never fails; the record
// says what happened.
func (g *Game) PlayRound(ctx context.Context, it Item, rooms []string, shownAt, closedAt float64, set Settings, now time.Time) Round {
	g.round.Lock()
	defer g.round.Unlock()
	rec := Round{At: now.Unix(), Question: it.Question, Rooms: len(rooms)}
	var errs []string
	err := func() error {
		if g.YT == nil {
			return fmt.Errorf("YouTube API is not set up")
		}
		for i, room := range rooms {
			if i > 0 && g.Store.QuotaLeft(set, now) < CostList {
				errs = append(errs, "quota budget used up before every chat was read")
				break
			}
			msgs, err := g.fetch(ctx, room, now)
			if err != nil {
				if i == 0 { // the main room failing is fatal for the round
					return err
				}
				errs = append(errs, "second chat: "+errMsg(err))
				continue
			}
			for _, msg := range msgs {
				if msg != nil {
					if _, ok := msg["_room"]; !ok {
						msg["_room"] = room
					}
				}
			}
			g.remember(msgs, closedAt)
		}
		start := max(shownAt, g.lastClosed) // never count one message for two quizzes
		g.lastClosed = closedAt
		answers := CollectAnswers(g.recent, it.Choices, start, closedAt)
		sum := g.Store.ScoreRound(answers, it.Answer, now)
		rec.Answers, rec.Correct = sum.Answers, len(sum.Winners)
		if !set.ChatReplies {
			return nil
		}
		text := ComposeMessage(it, sum, set, g.rng())
		if text == "" {
			return nil
		}
		// Post only in the chats where somebody answered (50 units each)
		played := RoomsAnswered(g.recent, answers)
		var postTo []string
		for _, r := range rooms {
			if played[r] {
				postTo = append(postTo, r)
			}
		}
		if len(postTo) == 0 {
			postTo = rooms
		}
		for i, room := range postTo {
			if g.Store.QuotaLeft(set, now) < CostInsert {
				e := "result not posted: quota budget for today is used up"
				if i > 0 {
					e = "result not posted in every chat: quota budget for today is used up"
				}
				errs = append(errs, e)
				break
			}
			if err := g.YT.SendChatMessage(ctx, room, text); err != nil {
				if i == 0 {
					return err
				}
				errs = append(errs, "second chat: "+errMsg(err))
				continue
			}
			g.Store.spend(CostInsert, now)
			rec.PostedRooms++
			rec.Posted, rec.Message = true, text
		}
		return nil
	}()
	if err != nil {
		rec.Error = errMsg(err)
		if g.YT != nil { // a dead chat id (broadcast ended) is looked up afresh
			g.YT.Invalidate()
		}
	} else {
		rec.Error = strings.Join(errs, "; ")
	}
	if r := []rune(rec.Error); len(r) > 300 {
		rec.Error = string(r[:300])
	}
	g.Store.updateChat(func(s *chatState) { s.LastRound = &rec })
	return rec
}

// ChatView is the chat part of the WebUI's view.
func (g *Game) ChatView(ctx context.Context, set Settings, now time.Time) map[string]any {
	st := g.Store.chatState()
	data := g.Store.LoadPlayers()
	var ids []string
	var viewers *int
	reason := "off"
	if set.ChatEnabled {
		ids, viewers, reason = g.Targets(ctx, set, now)
	}
	players := make([]Player, 0, len(data.Players))
	for id, p := range data.Players {
		p.ID = id
		players = append(players, p)
	}
	sortPlayers(players, false)
	delay, source := g.StreamDelay(ctx, set)
	var last any
	if st.LastRound != nil {
		last = st.LastRound
	}
	return map[string]any{
		"connected": len(ids) > 0, "rooms": len(ids), "reason": reason, "viewers": viewers,
		"quota_used": st.Quota[PacificDay(now)], "quota_budget": set.ChatQuotaDaily,
		"delay":      map[string]any{"seconds": delay, "source": source},
		"last_round": last, "title": BoardTitle(set),
		"rounds": data.Rounds, "since": data.Since,
		"player_count": len(players), "players": players[:min(100, len(players))],
	}
}
