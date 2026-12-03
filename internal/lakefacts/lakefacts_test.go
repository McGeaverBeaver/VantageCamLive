package lakefacts

import (
	"context"
	"encoding/json"
	"image"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)

func newStore(t *testing.T) *Store {
	return &Store{Dir: t.TempDir(), APIKey: func() string { return "k" }, Now: func() time.Time { return t0 }}
}

func loose(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSanitizeSettings(t *testing.T) {
	s := Sanitize(nil)
	if s.Model != DefaultModel || len(s.Categories) != 7 || s.QuizPercent != 35 || !s.Verify || s.DailyLimitUSD != 3 ||
		!s.ChatAllBroadcasts || s.Enabled {
		t.Fatalf("defaults %+v", s)
	}
	s = Sanitize(loose(t, `{"enabled":"yes","lake_name":"  Lake\n Simcoe ","model":"gpt","show_seconds":2,
		"quiz_percent":"40","batch_size":"7.5","categories":["nature","bogus"],"daily_limit_usd":"1.23456",
		"opacity":150.9,"custom_model":"bad model!","chat_extra_video_id":"https://youtu.be/abcdefghijk?t=3",
		"verify":0,"show_sources":""}`))
	if !s.Enabled || s.LakeName != "Lake Simcoe" || s.Model != DefaultModel || s.ShowSeconds != 10 ||
		s.QuizPercent != 40 || s.BatchSize != 20 || len(s.Categories) != 1 || s.DailyLimitUSD != 1.2346 ||
		s.Opacity != 100 || s.CustomModel != "" || s.ChatExtraVideoID != "abcdefghijk" || s.Verify || s.ShowSources {
		t.Fatalf("%+v", s)
	}
	if Sanitize(loose(t, `{"model":"custom","custom_model":"gemini-9-pro"}`)).ModelID() != "gemini-9-pro" {
		t.Error("custom model")
	}
}

func TestUsageFreeAllowanceAndCaps(t *testing.T) {
	st := newStore(t)
	set := Sanitize(nil) // gemini-3.8-flash: 1.50 in, 7.50 out, 5000 free queries a month
	cost := st.RecordUsage(set, Meta{Input: 1_000_000, Output: 100_000, Thinking: 100_000, SearchQueries: 6}, t0)
	if want := 1.5 + 1.5; cost < want-1e-9 || cost > want+1e-9 {
		t.Fatalf("cost %v (searches inside the free allowance)", cost)
	}
	u := st.LoadUsage()
	if u.Days[Day(t0)].Calls != 1 || u.Months[Month(t0)].SearchQueries != 6 || u.Total.Cost != 3 {
		t.Fatalf("%+v", u)
	}
	set.FreeSearches = false
	if c := st.RecordUsage(set, Meta{SearchQueries: 10}, t0); c < 0.14-1e-9 || c > 0.14+1e-9 {
		t.Fatalf("billed searches %v", c)
	}
	set.DailyLimitUSD = 3.2
	if ok, why := st.CanSpend(set, 0.5, t0); ok || !strings.Contains(why, "daily limit reached ($3.20/day") {
		t.Fatalf("%v %q", ok, why)
	}
	set.DailyLimitUSD, set.TotalLimitUSD = 0, 3.1
	if ok, why := st.CanSpend(set, 0.5, t0); ok || !strings.HasPrefix(why, "lifetime limit reached") {
		t.Fatalf("%v %q", ok, why)
	}
}

func TestExtractAndValidate(t *testing.T) {
	reply := "```json\n[{\"kind\":\"fact\",\"category\":\"history\",\"headline\":\"Old [mill]\",\"text\":\"The mill on the north shore opened in 1871 and ran for decades.\",\"source\":\"www.Ontario.ca\"}," +
		"{\"kind\":\"quiz\",\"category\":\"nature\",\"question\":\"Which fish is most common here?\",\"choices\":[\"Pike\",\"Perch\",\"Trout\"],\"answer\":1}," +
		"{\"kind\":\"quiz\",\"category\":\"nature\",\"question\":\"A float answer is invalid?\",\"choices\":[\"a\",\"b\"],\"answer\":1.0}," +
		"{\"kind\":\"quiz\",\"category\":\"nature\",\"question\":\"Duplicate choices here?\",\"choices\":[\"Pike!\",\"pike\"],\"answer\":0}," +
		"{\"kind\":\"fact\",\"category\":\"gossip\",\"text\":\"Not a category we know about at all, sorry.\"}," +
		"{\"kind\":\"fact\",\"category\":\"history\",\"text\":\"too short\"}]\n```"
	var items []Item
	for _, r := range ExtractJSONArray(reply) {
		if it, ok := ValidateItem(r); ok {
			items = append(items, it)
		}
	}
	if len(items) != 2 || items[0].Headline != "Old [mill]" || items[1].Answer != 1 || len(items[1].Choices) != 3 {
		t.Fatalf("%+v", items)
	}
	if got := ExtractJSONArray(`Sure! Here: [1, "a]"] and more`); len(got) != 2 {
		t.Fatalf("%v", got)
	}
	if ExtractJSONArray("no array") != nil {
		t.Error("no array should give nil")
	}
}

// fakeGemini answers the generation prompt with draft and every verify
// prompt with verdicts, counting calls.
type fakeGemini struct {
	draft    string
	draftG   Grounding
	verdicts string
	verifyG  Grounding
	calls    int
	prompts  []string
}

func (f *fakeGemini) call(ctx context.Context, prompt string) (string, Grounding, Meta, error) {
	f.calls++
	f.prompts = append(f.prompts, prompt)
	meta := Meta{Input: 1000, Output: 500, SearchQueries: len(f.draftG.Queries)}
	if strings.HasPrefix(prompt, "Lake:") {
		return f.draft, f.draftG, meta, nil
	}
	return f.verdicts, f.verifyG, meta, nil
}

const draft = `[{"kind":"fact","category":"history","headline":"Champlain was here","text":"Samuel de Champlain wintered near the lake in 1615 with the Wendat.","source":"ontario.ca"},
{"kind":"fact","category":"nature","headline":"Ice fishing","text":"Thousands of ice huts appear on the lake every winter for perch fishing.","source":"made-up.example"},
{"kind":"quiz","category":"science","question":"How deep is the lake at its deepest?","choices":["41 m","12 m","200 m"],"answer":0,"explanation":"About 41 metres.","source":"ontario.ca"}]`

func TestGenerateWithFactCheck(t *testing.T) {
	st := newStore(t)
	set := Sanitize(map[string]any{"lake_name": "Lake Simcoe"})
	f := &fakeGemini{draft: draft,
		verdicts: `[{"n":1,"verdict":"true","source":"www.ontario.ca"},{"n":2,"verdict":"unsure"},{"n":3,"verdict":"TRUE","source":"nope.org"}]`,
		verifyG:  Grounding{Queries: []string{"q"}, Chunks: []Chunk{{Title: "ontario.ca"}, {Title: "lakesimcoe.org"}}}}
	r := st.Generate(context.Background(), set, true, f.call, t0)
	if !r.OK || r.Kept != 2 || r.Proposed != 3 || f.calls != 2 {
		t.Fatalf("%+v calls=%d", r, f.calls)
	}
	b := st.LoadBank()
	if len(b.Items) != 2 || b.Lake != "Lake Simcoe" || len(b.Batches) != 1 || !b.Batches[0].Manual {
		t.Fatalf("%+v", b)
	}
	if b.Items[0].Source != "ontario.ca" || b.Items[0].Verified != "fact-checked" || len(b.Items[0].ID) != 12 {
		t.Fatalf("source %+v", b.Items[0])
	}
	if b.Items[1].Source != "ontario.ca" { // claimed source not in the hits: first hit
		t.Fatalf("quiz source %q", b.Items[1].Source)
	}
	// The same draft again: the two kept are duplicates now; the unsure one
	// is checked again (and this time confirmed as n=1)
	r = st.Generate(context.Background(), set, false, f.call, t0.Add(time.Hour))
	if !r.OK || r.Kept != 1 || len(st.LoadBank().Batches) != 2 || !strings.Contains(f.prompts[3], "1. [nature] Thousands") {
		t.Fatalf("%+v %s", r, f.prompts[3])
	}
	// Deleted items never come back
	st.DeleteItem(b.Items[0].ID)
	if b := st.LoadBank(); len(b.Items) != 2 || len(b.Deleted) != 1 {
		t.Fatalf("%+v", b)
	}
	r = st.Generate(context.Background(), set, false, f.call, t0.Add(2*time.Hour))
	if r.OK || r.Message != "Gemini's reply had no usable new items (all duplicates), cost $0.0053." {
		t.Fatalf("%+v", r)
	}
	if st.Status()["generating"] != false {
		t.Error("status left generating")
	}
}

func TestGenerateNoSearchKeepsNothing(t *testing.T) {
	st := newStore(t)
	set := Sanitize(map[string]any{"lake_name": "Lake Simcoe"})
	f := &fakeGemini{draft: draft, verdicts: `[{"n":1,"verdict":"true"}]`} // verify replies never searched
	r := st.Generate(context.Background(), set, false, f.call, t0)
	if r.OK || r.Message != NoSearchHelp || f.calls != 3 { // 1 draft + 2 tries for the one group
		t.Fatalf("%+v calls=%d", r, f.calls)
	}
	if !strings.Contains(f.prompts[2], "did not use Google Search") {
		t.Error("second try should insist on searching")
	}
	if len(st.LoadBank().Items) != 0 || st.statusInt("search_failed_at") == 0 {
		t.Error("nothing should be kept and the failure noted")
	}
}

func TestGenerateSearchBackedWithoutVerify(t *testing.T) {
	st := newStore(t)
	set := Sanitize(map[string]any{"lake_name": "Lake Simcoe", "verify": false})
	f := &fakeGemini{draft: draft, draftG: Grounding{Queries: []string{"q"},
		Chunks:   []Chunk{{Title: "ontario.ca"}},
		Supports: []Support{{Text: "Samuel de Champlain wintered near the lake in 1615", Chunks: []int{0}}}}}
	r := st.Generate(context.Background(), set, false, f.call, t0)
	b := st.LoadBank()
	if !r.OK || r.Kept != 1 || b.Items[0].Verified != "search-backed" || f.calls != 1 {
		t.Fatalf("%+v %+v", r, b.Items)
	}
}

func TestGenerateRespectsCap(t *testing.T) {
	st := newStore(t)
	set := Sanitize(map[string]any{"lake_name": "Lake Simcoe", "daily_limit_usd": 0.01})
	f := &fakeGemini{draft: draft}
	r := st.Generate(context.Background(), set, false, f.call, t0)
	if r.OK || f.calls != 0 || !strings.HasPrefix(r.Message, "Not generated: daily limit reached") {
		t.Fatalf("%+v", r)
	}
}

func TestNeedsRefillAndChoose(t *testing.T) {
	set := Sanitize(map[string]any{"lake_name": "L", "library_size": 10})
	b := Bank{}
	if yes, why := NeedsRefill(set, b, t0); !yes || why != "building the library" {
		t.Fatal(why)
	}
	b.Batches = []Batch{{At: t0.Unix() - 60, Day: Day(t0), Kept: 3}}
	if yes, _ := NeedsRefill(set, b, t0); yes {
		t.Error("too soon")
	}
	b.Batches = []Batch{{At: t0.Unix() - 7200, Kept: 0}, {At: t0.Unix() - 7200, Kept: 0}, {At: t0.Unix() - 7200, Kept: 0}}
	if _, why := NeedsRefill(set, b, t0); why != "last batches found nothing new - retrying tomorrow" {
		t.Error(why)
	}
	for i := 0; i < 10; i++ {
		b.Items = append(b.Items, Item{ID: string(rune('a' + i)), Kind: "fact", Shows: 1})
	}
	b.Batches = []Batch{{At: t0.Unix() - 86400*3}}
	if _, why := NeedsRefill(set, b, t0); why != "library full - next refresh in 28 days" {
		t.Error(why)
	}
	b.Items[4].Shows = 0
	b.Items = append(b.Items, Item{ID: "q", Kind: "quiz", Shows: 0})
	rng := rand.New(rand.NewSource(1))
	set.QuizPercent = 0
	for i := 0; i < 5; i++ {
		if got := ChooseNext(b, set, rng, ""); got.ID != "e" {
			t.Fatalf("least-shown fact expected, got %s", got.ID)
		}
	}
	set.QuizPercent = 100
	if got := ChooseNext(b, set, rng, ""); got.ID != "q" {
		t.Fatal(got.ID)
	}
	if got := ChooseNext(b, set, rng, "q"); got.Kind != "fact" {
		t.Fatal("the card just shown should not repeat")
	}
}

func TestReadsPythonBankAndWritesKinds(t *testing.T) {
	st := newStore(t)
	os.WriteFile(st.BankFile(), []byte(`{"items": [{"kind": "quiz", "category": "nature", "question": "Q?", "choices": ["a", "b"],
	 "answer": 1, "explanation": "", "source": "x.org", "verified": "fact-checked", "id": "abc", "created": 5, "shows": 2, "last_shown": 9}],
	 "deleted": ["old"], "lake": "Lake Simcoe", "batches": [{"at": 1, "day": "2026-12-01", "proposed": 3, "kept": 1, "cost": 0.01, "manual": false}]}`), 0o644)
	b := st.LoadBank()
	if len(b.Items) != 1 || b.Items[0].Answer != 1 || b.Items[0].Shows != 2 || b.Batches[0].Cost != 0.01 {
		t.Fatalf("%+v", b)
	}
	st.MarkShown("abc", t0)
	data, _ := os.ReadFile(st.BankFile())
	if !strings.Contains(string(data), `"answer": 1`) || strings.Contains(string(data), `"text"`) || !strings.Contains(string(data), `"shows": 3`) {
		t.Fatalf("%s", data)
	}
	fact, _ := json.Marshal(Item{Kind: "fact", Category: "history", Text: "t"})
	if strings.Contains(string(fact), "answer") || !strings.Contains(string(fact), `"headline":""`) {
		t.Fatalf("%s", fact)
	}
}

func TestGeminiCall(t *testing.T) {
	st := newStore(t)
	var gotKey, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("x-goog-api-key"), r.URL.String()
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"google_search":{}`) {
			t.Errorf("no search tool: %s", body)
		}
		if strings.Contains(r.URL.Path, "bad-model") {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"message":"model not found"}}`)
			return
		}
		io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"thinking...","thought":true},{"text":"[1]"}]},
		 "finishReason":"STOP","groundingMetadata":{"webSearchQueries":["lake simcoe"],
		 "groundingChunks":[{"web":{"title":"ontario.ca","uri":"https://x"}}],
		 "groundingSupports":[{"segment":{"text":"seg"},"groundingChunkIndices":[0]}]}}],
		 "usageMetadata":{"promptTokenCount":100,"toolUsePromptTokenCount":50,"candidatesTokenCount":20,"thoughtsTokenCount":7}}`)
	}))
	defer srv.Close()
	g := &Gemini{Store: st, APIBase: srv.URL}
	text, gr, meta, err := g.Call(context.Background(), Sanitize(nil), "hi", "secret-key")
	if err != nil || text != "[1]" || gotKey != "secret-key" || strings.Contains(gotPath, "secret") {
		t.Fatalf("%v %q %q %q", err, text, gotKey, gotPath)
	}
	if meta.Input != 150 || meta.Output != 20 || meta.Thinking != 7 || meta.SearchQueries != 1 || meta.SearchPrompts != 1 ||
		len(gr.Chunks) != 1 || gr.Supports[0].Chunks[0] != 0 {
		t.Fatalf("%+v %+v", meta, gr)
	}
	_, _, _, err = g.Call(context.Background(), Sanitize(map[string]any{"model": "custom", "custom_model": "bad-model"}), "hi", "secret-key")
	if err == nil || err.Error() != "Gemini API HTTP 404: model not found" {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(st.LastCallFile())
	if strings.Contains(string(data), "secret-key") || strings.Count(string(data), `"model"`) != 2 {
		t.Fatalf("%s", data)
	}
}

func TestCardsRender(t *testing.T) {
	set := Sanitize(map[string]any{"lake_name": "Lake Simcoe"})
	quiz := &Item{Kind: "quiz", Category: "nature", Question: "Which fish do ice anglers on the lake chase most?",
		Choices: []string{"Yellow perch", "Lake trout", "Whitefish", "Pike"}, Answer: 0, Explanation: "Perch.", Source: "ontario.ca"}
	fact := &Item{Kind: "fact", Category: "history", Headline: "Champlain was here",
		Text: "Samuel de Champlain wintered near the lake in 1615 with the Wendat people.", Source: "ontario.ca"}
	for _, c := range []struct {
		img  any
		w, h int
	}{
		{RenderCard(quiz, 1100, 420, set, "show", true, &Countdown{4, 20}), 1100, 420},
		{RenderCard(quiz, 600, 400, set, "answer", false, nil), 600, 400},
		{RenderCard(fact, 1100, 420, set, "show", false, nil), 1100, 420},
		{RenderCard(nil, 10, 10, set, "show", false, nil), 64, 48},
		{RenderLeaderboard([]Player{{Name: "Alice", Points: 12345}, {Name: "Bob", Points: 10}}, 1100, 420, set), 1100, 420},
	} {
		b := c.img.(interface{ Bounds() image.Rectangle }).Bounds()
		if b.Dx() != c.w || b.Dy() != c.h {
			t.Errorf("size %v, want %dx%d", b, c.w, c.h)
		}
	}
	if out := os.Getenv("VCL_RENDER_OUT"); out != "" {
		render.SavePNG(out+"/go_quiz.png", RenderCard(quiz, 1100, 420, set, "show", true, &Countdown{4, 20}))
		render.SavePNG(out+"/go_fact.png", RenderCard(fact, 1100, 420, set, "show", false, nil))
		render.SavePNG(out+"/go_answer.png", RenderCard(quiz, 1100, 420, set, "answer", false, nil))
		render.SavePNG(out+"/go_board.png", RenderLeaderboard([]Player{{Name: "Alice", Points: 12345}, {Name: "Bob", Points: 10}}, 1100, 420, set))
	}
	if thousands(1234567) != "1,234,567" || thousands(12) != "12" {
		t.Error(thousands(1234567))
	}
}
