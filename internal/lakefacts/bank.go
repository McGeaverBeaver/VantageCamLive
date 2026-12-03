package lakefacts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strings"
	"time"
)

var sprintf = fmt.Sprintf

// Item is one fact or quiz in the library.
type Item struct {
	ID          string   `json:"id,omitempty"`
	Kind        string   `json:"kind"` // fact | quiz
	Category    string   `json:"category"`
	Headline    string   `json:"headline,omitempty"`
	Text        string   `json:"text,omitempty"`
	Question    string   `json:"question,omitempty"`
	Choices     []string `json:"choices,omitempty"`
	Answer      int      `json:"answer"`
	Explanation string   `json:"explanation,omitempty"`
	Source      string   `json:"source"`
	Verified    string   `json:"verified,omitempty"`
	Created     int64    `json:"created"`
	Shows       int      `json:"shows"`
	LastShown   int64    `json:"last_shown"`
}

// MarshalJSON writes the keys Python wrote for each kind.
func (it Item) MarshalJSON() ([]byte, error) {
	type base struct {
		ID       string `json:"id,omitempty"`
		Kind     string `json:"kind"`
		Category string `json:"category"`
	}
	type tail struct {
		Source    string `json:"source"`
		Verified  string `json:"verified,omitempty"`
		Created   int64  `json:"created"`
		Shows     int    `json:"shows"`
		LastShown int64  `json:"last_shown"`
	}
	b, t := base{it.ID, it.Kind, it.Category}, tail{it.Source, it.Verified, it.Created, it.Shows, it.LastShown}
	if it.Kind == "quiz" {
		return json.Marshal(struct {
			base
			Question    string   `json:"question"`
			Choices     []string `json:"choices"`
			Answer      int      `json:"answer"`
			Explanation string   `json:"explanation"`
			tail
		}{b, it.Question, it.Choices, it.Answer, it.Explanation, t})
	}
	return json.Marshal(struct {
		base
		Headline string `json:"headline"`
		Text     string `json:"text"`
		tail
	}{b, it.Headline, it.Text, t})
}

// Key is the item's de-duplication key.
func (it Item) Key() string {
	if it.Kind == "quiz" {
		return Norm(it.Question)
	}
	return Norm(it.Text)
}

// Display is the line the WebUI and status show.
func (it Item) Display() string {
	if it.Question != "" {
		return it.Question
	}
	return it.Text
}

func jsonInt(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	var i int
	if _, err := fmt.Sscanf(n.String(), "%d", &i); err != nil || n.String() != fmt.Sprint(i) {
		return 0, false
	}
	return i, true
}

// ValidateItem turns one model-written element into a clean item.
func ValidateItem(raw any) (Item, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return Item{}, false
	}
	cat, _ := m["category"].(string)
	if _, known := Categories[cat]; !known {
		return Item{}, false
	}
	source := cleanText(m["source"], 80)
	switch m["kind"] {
	case "fact":
		text := cleanText(m["text"], 300)
		if len([]rune(text)) < 20 {
			return Item{}, false
		}
		return Item{Kind: "fact", Category: cat, Headline: cleanText(m["headline"], 60), Text: text, Source: source}, true
	case "quiz":
		q := cleanText(m["question"], 200)
		raw, ok := m["choices"].([]any)
		if len([]rune(q)) < 10 || !ok || len(raw) < 2 || len(raw) > 4 {
			return Item{}, false
		}
		choices := make([]string, len(raw))
		seen := map[string]bool{}
		for i, c := range raw {
			choices[i] = cleanText(c, 60)
			if choices[i] == "" {
				return Item{}, false
			}
			seen[Norm(choices[i])] = true
		}
		if len(seen) != len(choices) {
			return Item{}, false
		}
		ans, ok := jsonInt(m["answer"])
		if !ok || ans < 0 || ans >= len(choices) {
			return Item{}, false
		}
		return Item{Kind: "quiz", Category: cat, Question: q, Choices: choices, Answer: ans,
			Explanation: cleanText(m["explanation"], 240), Source: source}, true
	}
	return Item{}, false
}

var fenceRE = regexp.MustCompile("^```(?:json)?\\s*|\\s*```$")

// ExtractJSONArray is the first JSON array in a model reply (tolerates
// ```json fences). Numbers stay json.Number, so 1 and 1.0 differ as in Python.
func ExtractJSONArray(text string) []any {
	text = fenceRE.ReplaceAllString(strings.TrimSpace(text), "")
	for start := strings.IndexByte(text, '['); start != -1; {
		depth, inStr, esc := 0, false, false
		for i := start; i < len(text); i++ {
			ch := text[i]
			if inStr {
				switch {
				case esc:
					esc = false
				case ch == '\\':
					esc = true
				case ch == '"':
					inStr = false
				}
				continue
			}
			switch ch {
			case '"':
				inStr = true
			case '[':
				depth++
			case ']':
				depth--
			}
			if depth == 0 {
				dec := json.NewDecoder(bytes.NewReader([]byte(text[start : i+1])))
				dec.UseNumber()
				var v []any
				if dec.Decode(&v) == nil {
					return v
				}
				break
			}
		}
		next := strings.IndexByte(text[start+1:], '[')
		if next < 0 {
			break
		}
		start += 1 + next
	}
	return nil
}

func wordSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(s) {
		set[w] = true
	}
	return set
}

// similar is word-overlap similarity, 0..1.
func similar(a, b string) float64 {
	wa, wb := wordSet(a), wordSet(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	n := 0
	for w := range wa {
		if wb[w] {
			n++
		}
	}
	return float64(n) / float64(min(len(wa), len(wb)))
}

// IsDuplicate reports a near-duplicate of any known key.
func IsDuplicate(key string, known []string) bool {
	for _, k := range known {
		if key == k || similar(key, k) >= 0.8 {
			return true
		}
	}
	return false
}

var schemeRE = regexp.MustCompile(`^https?://`)

func domain(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.SplitN(schemeRE.ReplaceAllString(s, ""), "/", 2)[0]
	return strings.TrimPrefix(s, "www.")
}

// supportedByGrounding returns, per item, the grounding chunk indices whose
// cited text falls inside that item in the model's reply (verify off).
func supportedByGrounding(items []Item, rawText string, g Grounding) []map[int]bool {
	found := make([]map[int]bool, len(items))
	type pos struct{ p, i int }
	var order []pos
	for i, it := range items {
		found[i] = map[int]bool{}
		anchor := it.Text
		if it.Kind == "quiz" {
			anchor = it.Question
		}
		if r := []rune(anchor); len(r) > 40 {
			anchor = string(r[:40])
		}
		if p := strings.Index(rawText, anchor); p >= 0 {
			order = append(order, pos{p, i})
		}
	}
	sort.Slice(order, func(a, b int) bool {
		if order[a].p != order[b].p {
			return order[a].p < order[b].p
		}
		return order[a].i < order[b].i
	})
	for _, sup := range g.Supports {
		seg := strings.TrimSpace(sup.Text)
		if len([]rune(seg)) < 12 {
			continue
		}
		p := strings.Index(rawText, seg)
		if p < 0 {
			ns := Norm(seg)
			for i, it := range items {
				if ns != "" && similar(ns, it.Key()) >= 0.6 {
					for _, c := range sup.Chunks {
						found[i][c] = true
					}
				}
			}
			continue
		}
		owner := -1
		for _, o := range order {
			if o.p <= p+len(seg)-1 {
				owner = o.i
			} else {
				break
			}
		}
		if owner >= 0 {
			for _, c := range sup.Chunks {
				found[owner][c] = true
			}
		}
	}
	return found
}

// pickSource is a short source name for the card, only from real hits.
func pickSource(it Item, chunkTitles []string, claimed string) string {
	var domains []string
	for _, t := range chunkTitles {
		if t != "" {
			domains = append(domains, domain(t))
		}
	}
	for _, want := range []string{claimed, it.Source} {
		d := domain(want)
		if d == "" {
			continue
		}
		for _, x := range domains {
			if d == x || strings.HasSuffix(d, "."+x) || strings.HasSuffix(x, "."+d) {
				return d
			}
		}
	}
	if len(domains) > 0 {
		return domains[0]
	}
	return ""
}

// ---- the bank -------------------------------------------------------------------

// Batch records one generation.
type Batch struct {
	At       int64   `json:"at"`
	Day      string  `json:"day"`
	Proposed int     `json:"proposed"`
	Kept     int     `json:"kept"`
	Cost     float64 `json:"cost"`
	Manual   bool    `json:"manual"`
}

// Bank is lake_facts_bank.json.
type Bank struct {
	Items   []Item   `json:"items"`
	Deleted []string `json:"deleted"`
	Lake    string   `json:"lake"`
	Batches []Batch  `json:"batches"`
}

func (s *Store) loadBank() Bank {
	var b Bank
	readJSON(s.BankFile(), &b)
	if b.Items == nil {
		b.Items = []Item{}
	}
	if b.Deleted == nil {
		b.Deleted = []string{}
	}
	if b.Batches == nil {
		b.Batches = []Batch{}
	}
	return b
}

// LoadBank returns the library as stored.
func (s *Store) LoadBank() Bank {
	s.data.Lock()
	defer s.data.Unlock()
	return s.loadBank()
}

// ForLake sets aside a bank written for another lake (never shown).
func (b Bank) ForLake(set Settings) Bank {
	if b.Lake != "" && Norm(b.Lake) != Norm(set.LakeName) {
		return Bank{Items: []Item{}, Deleted: []string{}, Lake: set.LakeName, Batches: []Batch{}}
	}
	return b
}

func (s *Store) updateBank(fn func(*Bank)) {
	s.data.Lock()
	defer s.data.Unlock()
	b := s.loadBank()
	fn(&b)
	_ = writeJSON(s.BankFile(), b)
}

// FreshCount is how many items have never been shown.
func (b Bank) FreshCount() int {
	n := 0
	for _, it := range b.Items {
		if it.Shows == 0 {
			n++
		}
	}
	return n
}

// BatchesOn counts the batches made on day.
func (b Bank) BatchesOn(day string) int {
	n := 0
	for _, bt := range b.Batches {
		if bt.Day == day {
			n++
		}
	}
	return n
}

// NeedsRefill is the automatic refill policy. Build mode: until the library
// holds library_size items, add a batch every min_refill_minutes (at most
// max_batches_per_day). Then the library just rotates and the AI is asked
// again every refresh_days (0 = never), or at once when the lake changes.
func NeedsRefill(set Settings, b Bank, now time.Time) (bool, string) {
	var last int64
	for _, bt := range b.Batches {
		last = max(last, bt.At)
	}
	since := float64(now.Unix()) + float64(now.Nanosecond())/1e9 - float64(last)
	if len(b.Items) < set.LibrarySize {
		if b.BatchesOn(Day(now)) >= set.MaxBatchesPerDay {
			return false, "batch limit for today reached"
		}
		if since < float64(set.MinRefillMinutes*60) {
			return false, "building the library - waiting for the next batch"
		}
		// A lake that keeps yielding little: stop hammering after dry batches
		if n := len(b.Batches); n >= 3 && since < 86400 {
			dry := true
			for _, bt := range b.Batches[n-3:] {
				dry = dry && bt.Kept == 0
			}
			if dry {
				return false, "last batches found nothing new - retrying tomorrow"
			}
		}
		return true, "building the library"
	}
	if set.RefreshDays <= 0 {
		return false, "library full (monthly refresh off)"
	}
	if since >= float64(set.RefreshDays*86400) {
		return true, "scheduled refresh"
	}
	left := (float64(last) + float64(set.RefreshDays*86400) - float64(now.Unix())) / 86400
	return false, sprintf("library full - next refresh in %d days", max(1, int(left)+1))
}

// ChooseNext picks least-shown first, oldest showing first among those, with
// roughly quiz_percent quizzes.
func ChooseNext(b Bank, set Settings, rng *rand.Rand, lastID string) *Item {
	var items []Item
	for _, it := range b.Items {
		if it.ID != lastID {
			items = append(items, it)
		}
	}
	if len(items) == 0 {
		items = b.Items
	}
	if len(items) == 0 {
		return nil
	}
	wantQuiz := rng.Float64()*100 < float64(set.QuizPercent)
	var pool []Item
	for _, it := range items {
		if (it.Kind == "quiz") == wantQuiz {
			pool = append(pool, it)
		}
	}
	if len(pool) == 0 {
		pool = items
	}
	minShows := pool[0].Shows
	for _, it := range pool {
		minShows = min(minShows, it.Shows)
	}
	var least []Item
	for _, it := range pool {
		if it.Shows == minShows {
			least = append(least, it)
		}
	}
	oldest := least[0].LastShown
	for _, it := range least {
		oldest = min(oldest, it.LastShown)
	}
	var final []Item
	for _, it := range least {
		if it.LastShown == oldest {
			final = append(final, it)
		}
	}
	pick := final[rng.Intn(len(final))]
	return &pick
}

// MarkShown counts one showing.
func (s *Store) MarkShown(id string, now time.Time) {
	s.updateBank(func(b *Bank) {
		for i := range b.Items {
			if b.Items[i].ID == id {
				b.Items[i].Shows++
				b.Items[i].LastShown = now.Unix()
			}
		}
	})
}

// DeleteItem removes an item for good: its text is remembered so a new
// batch never brings it back.
func (s *Store) DeleteItem(id string) bool {
	found := false
	s.updateBank(func(b *Bank) {
		keep := b.Items[:0:0]
		for _, it := range b.Items {
			if it.ID == id {
				found = true
				b.Deleted = append(b.Deleted, it.Key())
			} else {
				keep = append(keep, it)
			}
		}
		b.Items = keep
		if n := len(b.Deleted); n > rememberDeleted {
			b.Deleted = b.Deleted[n-rememberDeleted:]
		}
	})
	return found
}

// ClearBank empties the library (deleted texts stay remembered).
func (s *Store) ClearBank() {
	s.updateBank(func(b *Bank) {
		b.Items = []Item{}
		b.Batches = []Batch{}
	})
}
