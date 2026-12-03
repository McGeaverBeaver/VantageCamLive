package lakefacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// SystemPrompt is the researcher's brief (identical to lake_facts.py).
const SystemPrompt = `You are the researcher behind an on-screen "facts and trivia" card on a live webcam stream of a lake. Thousands of people read these cards, so a single invented fact is a failure. Accuracy matters far more than quantity.

Rules you must follow:
1. Use Google Search for every item. Only write things you found stated in reliable sources (government and park agencies, museums, historical societies, universities, encyclopedias, established news outlets). Never rely on memory alone.
2. If you are not sure, leave it out. Never guess numbers, dates, names, depths, sizes or records. Copy figures exactly as the source gives them, with units.
3. Only write about THIS lake, its shoreline, islands, rivers and the communities right around it. If a search result is about a different lake with a similar name, ignore it.
4. Legends, myths, ghost stories and folklore are welcome, but always present them as stories, e.g. "Local legend says...", "According to Anishinaabe tradition...". Never state a legend as fact. Only include a legend if a source records that the story is actually told.
5. "Funny" items must still be true: amusing real events, odd laws, quirky records, strange names. No made-up jokes, no punchlines that bend the truth.
6. Recent news must have a date you found. Prefer things from the last few years and say the year.
7. Be respectful: no tragedies told for laughs, no named private individuals, nothing political or hateful. Name Indigenous nations as the sources do.
8. Keep each item short enough to read on a TV screen in under 20 seconds.
9. Returning fewer items, or an empty list, is completely fine when the sources run out.
10. Reply with JSON only, no prose before or after.`

const itemSchema = `Return a JSON array. Each element is one of:
{"kind":"fact","category":"<category>","headline":"<3-6 word hook>","text":"<the fact, max 220 characters>","source":"<website name you relied on, e.g. ontario.ca>"}
{"kind":"quiz","category":"<category>","question":"<max 140 characters>","choices":["<a>","<b>","<c>","<d>"],"answer":<index of the correct choice, 0-based>,"explanation":"<one sentence that states the verified answer, max 180 characters>","source":"<website name>"}
Quiz rules: 3 or 4 short choices (max 40 characters each), exactly one correct, the wrong ones clearly wrong but plausible, and never a trick question.`

func (set Settings) where() string {
	if set.LakeRegion != "" {
		return " (" + set.LakeRegion + ")"
	}
	return ""
}

// GenerationPrompt asks for n facts and n quizzes, avoiding what is shown.
func GenerationPrompt(set Settings, nFact, nQuiz int, avoid []string, now time.Time) string {
	lake := set.LakeName
	var cats []string
	for _, k := range set.Categories {
		cats = append(cats, fmt.Sprintf("%q (%s)", k, Categories[k]))
	}
	lines := []string{
		fmt.Sprintf("Lake: %s%s. Today's date is %s.", lake, set.where(), Day(now)),
		fmt.Sprintf("Use Google Search to research %s. Do not write anything from memory. Run these searches first:", lake),
		fmt.Sprintf(`  "%s history"`, lake),
		fmt.Sprintf(`  "%s legend OR folklore"`, lake),
		fmt.Sprintf(`  "%s fish and wildlife"`, lake),
		fmt.Sprintf(`  "%s how it formed geology"`, lake),
		fmt.Sprintf(`  "%s interesting facts"`, lake),
		fmt.Sprintf(`  "%s news %d"`, lake, now.Year()),
		"and any follow-up searches you need to confirm each detail.",
		fmt.Sprintf("Then write %d facts and %d quiz questions about it, using only what the search results say.", nFact, nQuiz),
		fmt.Sprintf("Use these categories, spread across them: %s.", strings.Join(cats, ", ")),
		"Cover the whole timeline: geology and how the lake formed, Indigenous history, " +
			"early explorers and settlers, industry and logging, cottages and tourism, wildlife " +
			"and fish, weather records, famous visitors, shipwrecks, myths and legends, and the " +
			"most recent news you can find.",
		itemSchema,
	}
	if len(avoid) > 0 {
		lines = append(lines, "Do NOT repeat any of these, already shown on the stream:")
		for _, a := range avoid {
			lines = append(lines, "- "+a)
		}
	}
	return strings.Join(lines, "\n")
}

// Statement is the claim an item makes, for the fact-checker.
func Statement(it Item) string {
	if it.Kind == "quiz" {
		var others []string
		for i, c := range it.Choices {
			if i != it.Answer {
				others = append(others, c)
			}
		}
		return fmt.Sprintf("Q: %s Correct answer given: %s. Other choices: %s. Explanation: %s",
			it.Question, it.Choices[it.Answer], strings.Join(others, ", "), it.Explanation)
	}
	return it.Text
}

// VerifyPrompt asks a grounded fact-check of a few items.
func VerifyPrompt(set Settings, items []Item, insist bool) string {
	lake := set.LakeName
	var lines []string
	if insist {
		lines = append(lines, "Your previous answer did not use Google Search, so it could not be accepted. "+
			"This time you must call Google Search before answering.")
	}
	lines = append(lines,
		fmt.Sprintf("Use Google Search to look up each of these statements about %s%s. ", lake, set.where())+
			"Run the suggested search under each one (and more if needed), then judge it ONLY "+
			"by what the search results say - never from memory.",
		`Verdict "true" only if the results confirm every detail (names, numbers, dates, `+
			`places) and it is about this lake; "false" if any detail is wrong; "unsure" if the `+
			`results do not confirm it. For a legend, "true" means the results show the legend `+
			"is really told AND the item presents it as a legend. For a quiz, the marked answer "+
			"must be correct and every other choice wrong.",
		`Reply with JSON only: [{"n":<number>,"verdict":"true|false|unsure","source":"<website the result came from>"}]`,
		"",
	)
	for i, it := range items {
		hook := it.Headline
		if hook == "" {
			hook = it.Question
		}
		if hook == "" {
			r := []rune(it.Text)
			hook = string(r[:min(60, len(r))])
		}
		lines = append(lines, fmt.Sprintf("%d. [%s] %s", i+1, it.Category, Statement(it)),
			fmt.Sprintf(`   search: "%s %s"`, lake, hook))
	}
	return strings.Join(lines, "\n")
}

// ---- the API ---------------------------------------------------------------------

// GeminiError is a failed call, worded for the WebUI.
type GeminiError struct{ Msg string }

func (e *GeminiError) Error() string { return e.Msg }

// NoSearchHelp explains a reply that did not search.
const NoSearchHelp = "Gemini answered from memory instead of running a Google search, so nothing " +
	"was kept (unchecked facts never go on air). If \"Test key\" also reports no " +
	"search, Google Search grounding is not enabled for the key: it needs billing " +
	"on the key's Google Cloud project."

// Chunk is one search result the model read.
type Chunk struct{ Title, URI string }

// Support ties a span of the reply to chunks.
type Support struct {
	Text   string
	Chunks []int
}

// Grounding is what Google searched and cited.
type Grounding struct {
	Queries  []string
	Chunks   []Chunk
	Supports []Support
}

// Searched reports whether the model actually ran a search.
func (g Grounding) Searched() bool { return len(g.Queries) > 0 || len(g.Chunks) > 0 }

// Caller makes one grounded call (tests replace it).
type Caller func(ctx context.Context, prompt string) (string, Grounding, Meta, error)

// Gemini calls the generateContent API.
type Gemini struct {
	Store   *Store
	APIBase string // GEMINI_API_BASE
	HTTP    *http.Client
	Timeout time.Duration
}

func (g *Gemini) base() string {
	if g.APIBase != "" {
		return strings.TrimRight(g.APIBase, "/")
	}
	if v := os.Getenv("GEMINI_API_BASE"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://generativelanguage.googleapis.com/v1beta"
}

func m(v any) map[string]any {
	x, _ := v.(map[string]any)
	return x
}

func arr(v any) []any {
	x, _ := v.([]any)
	return x
}

func str(v any) string {
	x, _ := v.(string)
	return x
}

func intOf(v any) int {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return int(f)
	case float64:
		return int(x)
	}
	return 0
}

func firstCandidate(data map[string]any) map[string]any {
	c := arr(data["candidates"])
	if len(c) == 0 {
		return map[string]any{}
	}
	if x := m(c[0]); x != nil {
		return x
	}
	return map[string]any{}
}

func replyText(cand map[string]any) string {
	var b strings.Builder
	for _, p := range arr(m(cand["content"])["parts"]) {
		pm := m(p)
		if pm != nil && !truthy(pm["thought"]) {
			b.WriteString(str(pm["text"]))
		}
	}
	return b.String()
}

func sortedKeysOf(x map[string]any) []string {
	out := make([]string, 0, len(x))
	for k := range x {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// diagnose keeps what Google returned for the last calls (never the key)
// so the WebUI can show why a batch failed.
func (s *Store) diagnose(model string, status any, data map[string]any, errMsg string) {
	info := map[string]any{"at": time.Now().Unix(), "model": model, "http_status": status, "error": errMsg}
	if data != nil {
		cand := firstCandidate(data)
		gm := m(cand["groundingMetadata"])
		var sources []string
		for _, c := range arr(gm["groundingChunks"]) {
			if len(sources) < 20 {
				sources = append(sources, str(m(m(c)["web"])["title"]))
			}
		}
		queries := arr(gm["webSearchQueries"])
		if queries == nil {
			queries = []any{}
		}
		text := []rune(replyText(cand))
		or := func(v any) any {
			if v == nil {
				return map[string]any{}
			}
			return v
		}
		info["finish_reason"] = str(cand["finishReason"])
		info["usage"] = or(data["usageMetadata"])
		info["prompt_feedback"] = or(data["promptFeedback"])
		info["grounding_keys"] = sortedKeysOf(gm)
		info["search_queries"] = queries
		info["sources"] = append([]string{}, sources...)
		info["candidate_keys"] = sortedKeysOf(cand)
		info["text_start"] = string(text[:min(1500, len(text))])
	}
	var prev struct {
		Calls []any `json:"calls"`
	}
	readJSON(s.LastCallFile(), &prev)
	calls := append([]any{info}, prev.Calls...)
	_ = writeJSON(s.LastCallFile(), map[string]any{"calls": calls[:min(4, len(calls))]})
}

// ParseResponse splits a generateContent answer into text, grounding and
// the usage to bill.
func ParseResponse(data map[string]any) (string, Grounding, Meta) {
	um := m(data["usageMetadata"])
	cand := firstCandidate(data)
	gm := m(cand["groundingMetadata"])
	var g Grounding
	for _, q := range arr(gm["webSearchQueries"]) {
		if s := str(q); s != "" {
			g.Queries = append(g.Queries, s)
		}
	}
	for _, c := range arr(gm["groundingChunks"]) {
		web := m(m(c)["web"])
		g.Chunks = append(g.Chunks, Chunk{Title: pyStr(web["title"]), URI: pyStr(web["uri"])})
	}
	for _, sp := range arr(gm["groundingSupports"]) {
		var idx []int
		for _, i := range arr(m(sp)["groundingChunkIndices"]) {
			if n, ok := jsonInt(i); ok {
				idx = append(idx, n)
			}
		}
		g.Supports = append(g.Supports, Support{Text: pyStr(m(m(sp)["segment"])["text"]), Chunks: idx})
	}
	meta := Meta{
		// Search results the model read are billed as input tokens
		Input:         intOf(um["promptTokenCount"]) + intOf(um["toolUsePromptTokenCount"]),
		Output:        intOf(um["candidatesTokenCount"]),
		Thinking:      intOf(um["thoughtsTokenCount"]),
		SearchQueries: len(g.Queries),
		Finish:        str(cand["finishReason"]),
	}
	if g.Searched() {
		meta.SearchPrompts = 1
	}
	return replyText(cand), g, meta
}

// Call makes one grounded generateContent call with the stored key. The
// key travels in a header, never in the URL, so no proxy log can hold it.
func (g *Gemini) Call(ctx context.Context, set Settings, prompt, key string) (string, Grounding, Meta, error) {
	if key == "" {
		key = g.Store.key()
	}
	if key == "" {
		return "", Grounding{}, Meta{}, &GeminiError{"no Gemini API key set"}
	}
	model := set.ModelID()
	body, _ := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": SystemPrompt}}},
		"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}}},
		"tools":             []any{map[string]any{"google_search": map[string]any{}}},
		"generationConfig":  map[string]any{"maxOutputTokens": MaxOutputTokens},
	})
	timeout := g.Timeout
	if timeout == 0 {
		timeout = 180 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base()+"/models/"+model+":generateContent", bytes.NewReader(body))
	if err != nil {
		return "", Grounding{}, Meta{}, &GeminiError{"Gemini API unreachable: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", key)
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		msg := "unreachable: " + scrubKey(err.Error(), key)
		g.Store.diagnose(model, nil, nil, msg)
		return "", Grounding{}, Meta{}, &GeminiError{"Gemini API " + msg}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		detail := e.Error.Message
		if r := []rune(detail); len(r) > 300 {
			detail = string(r[:300])
		}
		if detail == "" {
			detail = http.StatusText(resp.StatusCode)
		}
		msg := fmt.Sprintf("Gemini API HTTP %d: %s", resp.StatusCode, detail)
		g.Store.diagnose(model, resp.StatusCode, nil, msg)
		return "", Grounding{}, Meta{}, &GeminiError{msg}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		g.Store.diagnose(model, nil, nil, "unreachable: "+err.Error())
		return "", Grounding{}, Meta{}, &GeminiError{"Gemini API unreachable: " + err.Error()}
	}
	g.Store.diagnose(model, 200, data, "")
	text, gr, meta := ParseResponse(data)
	return text, gr, meta, nil
}

func scrubKey(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "***")
}

// Caller binds the API to settings.
func (g *Gemini) Caller(set Settings) Caller {
	return func(ctx context.Context, prompt string) (string, Grounding, Meta, error) {
		return g.Call(ctx, set, prompt, "")
	}
}

// TestResult is the WebUI's "Test key" answer.
type TestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// TestKey asks one small grounded question to prove the key, the model
// and Google Search grounding all work (a fraction of a cent, metered).
func (s *Store) TestKey(ctx context.Context, set Settings, call Caller) TestResult {
	r := s.testKey(ctx, set, call)
	s.SetStatus(map[string]any{"last_test": r.Message, "last_test_ok": r.OK, "last_test_at": time.Now().Unix()})
	return r
}

func (s *Store) testKey(ctx context.Context, set Settings, call Caller) TestResult {
	place := set.LakeName
	if place == "" {
		place = "Lake Ontario"
	}
	place += set.where()
	prompt := fmt.Sprintf("Use Google Search to find one recent news headline about %s. ", place) +
		`Reply with JSON only: [{"headline":"...","date":"...","source":"<website>"}]`
	if ok, why := s.CanSpend(set, WorstCaseCost(set, len(prompt)), s.now()); !ok {
		return TestResult{false, "Not tested: " + why + "."}
	}
	_, g, meta, err := call(ctx, prompt)
	if err != nil {
		var ge *GeminiError
		if errors.As(err, &ge) {
			return TestResult{false, ge.Msg}
		}
		return TestResult{false, err.Error()}
	}
	cost := s.RecordUsage(set, meta, s.now())
	if g.Searched() {
		s.SetStatus(map[string]any{"last_error": "", "search_failed_at": 0})
		seen := map[string]bool{}
		var doms []string
		for _, c := range g.Chunks {
			t := c.Title
			if t == "" {
				t = c.URI
			}
			if d := domain(t); !seen[d] {
				seen[d] = true
				doms = append(doms, d)
			}
		}
		sort.Strings(doms)
		src := ""
		if len(doms) > 0 {
			src = ", sources: " + strings.Join(doms[:min(4, len(doms))], ", ")
		}
		return TestResult{true, fmt.Sprintf("Key works and Google Search is on (%d searches%s). Cost $%.4f.", len(g.Queries), src, cost)}
	}
	return TestResult{false, "The key works, but " + strings.ToLower(NoSearchHelp[:1]) + NoSearchHelp[1:] +
		fmt.Sprintf(" (cost $%.4f)", cost)}
}
