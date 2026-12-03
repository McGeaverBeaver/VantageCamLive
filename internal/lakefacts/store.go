package lakefacts

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

// Store is the set of Lake Facts files in the config folder. One Store is
// shared by the overlay daemon and the WebUI handlers (one process, so a
// mutex replaces the Python version's file locks).
type Store struct {
	Dir string
	// APIKey returns the Gemini key (secret gemini_api_key).
	APIKey func() string
	Now    func() time.Time
	// Logf receives "[Facts] ..." lines.
	Logf func(string)

	data   sync.Mutex // bank and usage
	chat   sync.Mutex // chat state and players
	status sync.Mutex
	gen    sync.Mutex // one batch at a time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) log(format string, a ...any) {
	if s.Logf != nil {
		s.Logf("[Facts] " + sprintf(format, a...))
	}
}

func (s *Store) key() string {
	if s.APIKey == nil {
		return ""
	}
	return s.APIKey()
}

func (s *Store) p(name string) string { return filepath.Join(s.Dir, name) }

// File names (lake_facts.py).
func (s *Store) SettingsFile() string { return s.p("lake_facts.json") }
func (s *Store) BankFile() string     { return s.p("lake_facts_bank.json") }
func (s *Store) UsageFile() string    { return s.p("lake_facts_usage.json") }
func (s *Store) StatusFile() string   { return s.p("lake_facts_status.json") }
func (s *Store) LastCallFile() string { return s.p("lake_facts_last_call.json") }
func (s *Store) OutputPNG() string    { return s.p("facts_overlay.png") }
func (s *Store) Playlist() string     { return s.p("facts_list.txt") }
func (s *Store) NextFlag() string     { return s.p("facts_next.flag") }
func (s *Store) PlayersFile() string  { return s.p("lake_facts_players.json") }
func (s *Store) ChatFile() string     { return s.p("lake_facts_chat.json") }

// readJSON decodes path into out (numbers as json.Number when out is a
// loose map); a missing or broken file leaves out untouched.
func readJSON(path string, out any) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, loose := out.(*map[string]any); loose {
		dec.UseNumber()
	}
	return dec.Decode(out) == nil
}

// writeJSON writes like Python's json.dump(indent=1, ensure_ascii=False).
func writeJSON(path string, v any) error {
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return render.WriteFileAtomic(path, bytes.TrimRight(buf.Bytes(), "\n"))
}

// ---- settings ----------------------------------------------------------------

// LoadSettings reads lake_facts.json.
func (s *Store) LoadSettings() Settings {
	var raw map[string]any
	readJSON(s.SettingsFile(), &raw)
	return Sanitize(raw)
}

// SaveSettings validates and stores the WebUI's settings.
func (s *Store) SaveSettings(raw map[string]any) (Settings, error) {
	st := Sanitize(raw)
	return st, writeJSON(s.SettingsFile(), st)
}

// ---- status ------------------------------------------------------------------

// Status returns lake_facts_status.json (what the daemon is doing).
func (s *Store) Status() map[string]any {
	s.status.Lock()
	defer s.status.Unlock()
	return s.readStatus()
}

func (s *Store) readStatus() map[string]any {
	var st map[string]any
	if !readJSON(s.StatusFile(), &st) || st == nil {
		st = map[string]any{}
	}
	return st
}

// SetStatus merges kv into the status file.
func (s *Store) SetStatus(kv map[string]any) {
	s.status.Lock()
	defer s.status.Unlock()
	st := s.readStatus()
	for k, v := range kv {
		st[k] = v
	}
	st["updated"] = time.Now().Unix()
	_ = writeJSON(s.StatusFile(), st)
}

func (s *Store) statusInt(k string) int64 {
	switch v := s.Status()[k].(type) {
	case json.Number:
		f, _ := v.Float64()
		return int64(f)
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

// RequestNext asks the daemon to move to the next card now.
func (s *Store) RequestNext() error {
	return os.WriteFile(s.NextFlag(), []byte(time.Now().Format(time.RFC3339)), 0o644)
}

// ---- usage ledger ---------------------------------------------------------

// Bucket is one row of the usage ledger.
type Bucket struct {
	Calls         int     `json:"calls"`
	Input         int     `json:"input"`
	Output        int     `json:"output"`
	Thinking      int     `json:"thinking"`
	SearchQueries int     `json:"search_queries"`
	SearchPrompts int     `json:"search_prompts"`
	Cost          float64 `json:"cost"`
}

// Usage is lake_facts_usage.json.
type Usage struct {
	Days   map[string]Bucket `json:"days"`
	Months map[string]Bucket `json:"months"`
	Total  Bucket            `json:"total"`
	Since  string            `json:"since"`
}

// Meta is what one API call used (from usageMetadata and grounding).
type Meta struct {
	Input, Output, Thinking      int
	SearchQueries, SearchPrompts int
	Finish                       string
}

func (s *Store) loadUsage() Usage {
	var u Usage
	readJSON(s.UsageFile(), &u)
	if u.Days == nil {
		u.Days = map[string]Bucket{}
	}
	if u.Months == nil {
		u.Months = map[string]Bucket{}
	}
	if u.Since == "" {
		u.Since = Day(s.now())
	}
	return u
}

// LoadUsage returns the ledger.
func (s *Store) LoadUsage() Usage {
	s.data.Lock()
	defer s.data.Unlock()
	return s.loadUsage()
}

// CostOf prices tokens and billed search units.
func CostOf(p Model, tokensIn, tokensOut, searchesBilled int) float64 {
	return (float64(tokensIn)*p.In+float64(tokensOut)*p.Out)/1e6 + float64(searchesBilled)*p.Search/1000
}

// billableSearches is how many of this call's search units Google charges
// for, after the free allowance already used this day or month.
func billableSearches(p Model, u Usage, queries, prompts int, now time.Time) int {
	units := prompts
	if p.SearchUnit == "query" {
		units = queries
	}
	if p.FreeSearch <= 0 || units <= 0 {
		return units
	}
	b := u.Months[Month(now)]
	if p.FreePeriod == "day" {
		b = u.Days[Day(now)]
	}
	used := b.SearchPrompts
	if p.SearchUnit == "query" {
		used = b.SearchQueries
	}
	return max(0, units-max(0, p.FreeSearch-used))
}

func trimKeys(m map[string]Bucket, keep int) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i := 0; i < len(keys)-keep; i++ {
		delete(m, keys[i])
	}
}

// RecordUsage adds one API call to the ledger and returns its cost.
func (s *Store) RecordUsage(set Settings, m Meta, now time.Time) float64 {
	p := set.Pricing()
	s.data.Lock()
	defer s.data.Unlock()
	u := s.loadUsage()
	cost := CostOf(p, m.Input, m.Output+m.Thinking, billableSearches(p, u, m.SearchQueries, m.SearchPrompts, now))
	add := func(b Bucket) Bucket {
		b.Input += m.Input
		b.Output += m.Output
		b.Thinking += m.Thinking
		b.SearchQueries += m.SearchQueries
		b.SearchPrompts += m.SearchPrompts
		b.Calls++
		b.Cost = round(b.Cost+cost, 6)
		return b
	}
	u.Days[Day(now)] = add(u.Days[Day(now)])
	u.Months[Month(now)] = add(u.Months[Month(now)])
	u.Total = add(u.Total)
	trimKeys(u.Days, 120)
	trimKeys(u.Months, 24)
	_ = writeJSON(s.UsageFile(), u)
	return cost
}

// ResetTotal zeroes the lifetime counter.
func (s *Store) ResetTotal() {
	s.data.Lock()
	defer s.data.Unlock()
	u := s.loadUsage()
	u.Total = Bucket{}
	u.Since = Day(s.now())
	_ = writeJSON(s.UsageFile(), u)
}

// WorstCaseCost bounds one call before it is made.
func WorstCaseCost(set Settings, promptChars int) float64 {
	p := set.Pricing()
	searches := 1
	if p.SearchUnit == "query" {
		searches = estSearchQueries
	}
	return CostOf(p, promptChars/3+estToolInputTokens, MaxOutputTokens, searches)
}

// BudgetLeft is (daily, total) USD left; nil means no limit.
func BudgetLeft(set Settings, u Usage, now time.Time) (daily, total *float64) {
	if set.DailyLimitUSD > 0 {
		v := max(0, set.DailyLimitUSD-u.Days[Day(now)].Cost)
		daily = &v
	}
	if set.TotalLimitUSD > 0 {
		v := max(0, set.TotalLimitUSD-u.Total.Cost)
		total = &v
	}
	return daily, total
}

// CanSpend says whether a call that may cost estimate fits the caps.
func (s *Store) CanSpend(set Settings, estimate float64, now time.Time) (bool, string) {
	daily, total := BudgetLeft(set, s.LoadUsage(), now)
	if daily != nil && estimate > *daily {
		return false, sprintf("daily limit reached ($%.2f/day, $%.3f left, a call can cost up to $%.3f)",
			set.DailyLimitUSD, *daily, estimate)
	}
	if total != nil && estimate > *total {
		return false, sprintf("lifetime limit reached ($%.2f total, $%.3f left)", set.TotalLimitUSD, *total)
	}
	return true, ""
}
