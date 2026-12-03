// Package sponsors holds the sponsor schedule (a run window per logo) and
// the airtime ledger (impressions and seconds on air per day). Same files as
// sponsors.py: ads/sponsors.json and sponsor_stats.json.
package sponsors

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

// Slots and modes.
var (
	Slots = []string{"topleft", "topright"}
	Modes = []string{"DAY", "NIGHT"}
	exts  = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true}
)

const maxDaysKept = 120

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Entry is one logo's schedule.
type Entry struct {
	Enabled bool   `json:"enabled"`
	Start   string `json:"start"`
	End     string `json:"end"`
	Note    string `json:"note"`
}

// DefaultEntry is a logo nobody scheduled: always on.
func DefaultEntry() Entry { return Entry{Enabled: true} }

// Stat is one logo's airtime.
type Stat struct {
	Impressions int            `json:"impressions"`
	Seconds     int            `json:"seconds"`
	FirstShown  int64          `json:"first_shown"`
	LastShown   int64          `json:"last_shown,omitempty"`
	Days        map[string]int `json:"days"`
}

// Store reads and writes the files under Dir (the config folder).
type Store struct {
	Dir string
	Now func() time.Time
	mu  sync.Mutex
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// AdsDir is where the logos live: ads/<slot>/<DAY|NIGHT>/.
func (s *Store) AdsDir() string       { return filepath.Join(s.Dir, "ads") }
func (s *Store) scheduleFile() string { return filepath.Join(s.AdsDir(), "sponsors.json") }
func (s *Store) statsFile() string    { return filepath.Join(s.Dir, "sponsor_stats.json") }

// Key names a logo: slot/mode/file.
func Key(slot, mode, name string) string {
	return slot + "/" + mode + "/" + filepath.Base(name)
}

func load[T any](path string) map[string]T {
	out := map[string]T{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return out
	}
	for k, v := range raw {
		var t T
		if json.Unmarshal(v, &t) == nil {
			out[k] = t
		}
	}
	return out
}

func save(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, path)
}

// entry merges a stored schedule over the defaults (missing "enabled" = on).
func entryFrom(raw map[string]json.RawMessage) Entry {
	e := DefaultEntry()
	if raw == nil {
		return e
	}
	if v, ok := raw["enabled"]; ok {
		var b any
		_ = json.Unmarshal(v, &b)
		e.Enabled = truthy(b)
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(raw[k], &s)
		return s
	}
	e.Start, e.End, e.Note = str("start"), str("end"), str("note")
	return e
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

// Schedule returns every stored entry.
func (s *Store) Schedule() map[string]Entry {
	raw := load[map[string]json.RawMessage](s.scheduleFile())
	out := make(map[string]Entry, len(raw))
	for k, v := range raw {
		out[k] = entryFrom(v)
	}
	return out
}

func (s *Store) entry(key string) Entry {
	if e, ok := s.Schedule()[key]; ok {
		return e
	}
	return DefaultEntry()
}

func cleanDate(v string) string {
	v = strings.TrimSpace(v)
	if dateRE.MatchString(v) {
		return v
	}
	return ""
}

// Update is a partial change to one entry (nil fields stay as they are).
type Update struct {
	Enabled          *bool
	Start, End, Note *string
}

func valid(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// SetEntry changes a logo's schedule.
func (s *Store) SetEntry(slot, mode, name string, u Update) (Entry, error) {
	if !valid(Slots, slot) || !valid(Modes, mode) {
		return Entry{}, errors.New("unknown slot or mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := Key(slot, mode, name)
	all := s.Schedule()
	e, ok := all[key]
	if !ok {
		e = DefaultEntry()
	}
	if u.Enabled != nil {
		e.Enabled = *u.Enabled
	}
	if u.Start != nil {
		e.Start = cleanDate(*u.Start)
	}
	if u.End != nil {
		e.End = cleanDate(*u.End)
	}
	if u.Note != nil {
		e.Note = truncRunes(*u.Note, 200)
	}
	all[key] = e
	return e, save(s.scheduleFile(), all)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// Forget drops the schedule and stats of a deleted logo.
func (s *Store) Forget(slot, mode, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := Key(slot, mode, name)
	all := s.Schedule()
	delete(all, key)
	_ = save(s.scheduleFile(), all)
	st := s.Stats()
	delete(st, key)
	_ = save(s.statsFile(), st)
}

// IsLive reports whether an entry is inside its run window today.
func IsLive(e Entry, today string) (bool, string) {
	if !e.Enabled {
		return false, "disabled"
	}
	if e.Start != "" && today < e.Start {
		return false, "starts " + e.Start
	}
	if e.End != "" && today > e.End {
		return false, "ended " + e.End
	}
	return true, "live"
}

// Scan lists the logo files of one slot and mode, sorted.
func (s *Store) Scan(slot, mode string) []string {
	dir := filepath.Join(s.AdsDir(), slot, mode)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && exts[strings.ToLower(filepath.Ext(e.Name()))] {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// Eligible returns the full paths of the logos that should air now.
func (s *Store) Eligible(slot, mode string) []string {
	sched := s.Schedule()
	today := s.now().Format("2006-01-02")
	var out []string
	for _, name := range s.Scan(slot, mode) {
		e, ok := sched[Key(slot, mode, name)]
		if !ok {
			e = DefaultEntry()
		}
		if live, _ := IsLive(e, today); live {
			out = append(out, filepath.Join(s.AdsDir(), slot, mode, name))
		}
	}
	return out
}

// Stats returns the airtime ledger.
func (s *Store) Stats() map[string]Stat { return load[Stat](s.statsFile()) }

// RecordAirtime adds one impression of seconds to a logo's ledger.
func (s *Store) RecordAirtime(slot, mode, name string, seconds float64) {
	secs := max(0, min(86400, int(seconds)))
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	key := Key(slot, mode, name)
	all := s.Stats()
	st, ok := all[key]
	if !ok {
		st = Stat{FirstShown: now.Unix(), Days: map[string]int{}}
	}
	if st.Days == nil {
		st.Days = map[string]int{}
	}
	if st.FirstShown == 0 {
		st.FirstShown = now.Unix()
	}
	st.Impressions++
	st.Seconds += secs
	st.LastShown = now.Unix()
	st.Days[now.Format("2006-01-02")] += secs
	if len(st.Days) > maxDaysKept {
		days := make([]string, 0, len(st.Days))
		for d := range st.Days {
			days = append(days, d)
		}
		sort.Strings(days)
		for _, d := range days[:len(days)-maxDaysKept] {
			delete(st.Days, d)
		}
	}
	all[key] = st
	_ = save(s.statsFile(), all)
}

// Row is one line of the airtime report.
type Row struct {
	Slot          string `json:"slot"`
	Mode          string `json:"mode"`
	Name          string `json:"name"`
	Key           string `json:"key"`
	Enabled       bool   `json:"enabled"`
	Start         string `json:"start"`
	End           string `json:"end"`
	Note          string `json:"note"`
	Live          bool   `json:"live"`
	Status        string `json:"status"`
	Impressions   int    `json:"impressions"`
	Seconds       int    `json:"seconds"`
	Airtime       string `json:"airtime"`
	SecondsWindow int    `json:"seconds_window"`
	AirtimeWindow string `json:"airtime_window"`
	LastShown     *int64 `json:"last_shown"`
}

// Report is the WebUI's sponsor table.
type Report struct {
	Days      int   `json:"days"`
	Generated int64 `json:"generated"`
	Rows      []Row `json:"rows"`
}

func hm(seconds int) string { return fmt.Sprintf("%dh %02dm", seconds/3600, seconds%3600/60) }

// Report lists every logo with its schedule and airtime, newest activity
// first.
func (s *Store) Report(days int) Report {
	sched, stats := s.Schedule(), s.Stats()
	now := s.now()
	today := now.Format("2006-01-02")
	window := map[string]bool{}
	for i := 0; i < days; i++ {
		window[now.AddDate(0, 0, -i).Format("2006-01-02")] = true
	}
	rows := []Row{}
	for _, slot := range Slots {
		for _, mode := range Modes {
			for _, name := range s.Scan(slot, mode) {
				key := Key(slot, mode, name)
				e, ok := sched[key]
				if !ok {
					e = DefaultEntry()
				}
				st := stats[key]
				live, why := IsLive(e, today)
				recent := 0
				for d, v := range st.Days {
					if window[d] {
						recent += v
					}
				}
				r := Row{Slot: slot, Mode: mode, Name: name, Key: key, Enabled: e.Enabled, Start: e.Start, End: e.End,
					Note: e.Note, Live: live, Status: why, Impressions: st.Impressions, Seconds: st.Seconds,
					Airtime: hm(st.Seconds), SecondsWindow: recent, AirtimeWindow: hm(recent)}
				if st.LastShown != 0 {
					ls := st.LastShown
					r.LastShown = &ls
				}
				rows = append(rows, r)
			}
		}
	}
	last := func(r Row) int64 {
		if r.LastShown == nil {
			return 0
		}
		return *r.LastShown
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if last(rows[i]) != last(rows[j]) {
			return last(rows[i]) > last(rows[j])
		}
		if rows[i].Slot != rows[j].Slot {
			return rows[i].Slot < rows[j].Slot
		}
		return rows[i].Name < rows[j].Name
	})
	return Report{Days: days, Generated: now.Unix(), Rows: rows}
}

// CSV is the report as a spreadsheet.
func (s *Store) CSV(days int) string {
	var b strings.Builder
	w := csv.NewWriter(&b)
	w.UseCRLF = true
	_ = w.Write([]string{"Slot", "Mode", "File", "Status", "Starts", "Ends", "Impressions (all time)",
		"Airtime (all time)", fmt.Sprintf("Airtime (last %dd)", days), "Last shown", "Note"})
	for _, r := range s.Report(days).Rows {
		last := ""
		if r.LastShown != nil {
			last = time.Unix(*r.LastShown, 0).Format("2006-01-02 15:04")
		}
		_ = w.Write([]string{r.Slot, r.Mode, r.Name, r.Status, r.Start, r.End, strconv.Itoa(r.Impressions),
			r.Airtime, r.AirtimeWindow, last, r.Note})
	}
	w.Flush()
	return b.String()
}
