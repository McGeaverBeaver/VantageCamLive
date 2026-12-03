package lakefacts

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Result is the summary of one generation.
type Result struct {
	OK       bool    `json:"ok"`
	Message  string  `json:"message"`
	Kept     int     `json:"kept,omitempty"`
	Proposed int     `json:"proposed,omitempty"`
	Cost     float64 `json:"cost,omitempty"`
}

func geminiMsg(err error) string {
	var ge *GeminiError
	if errors.As(err, &ge) {
		return ge.Msg
	}
	return err.Error()
}

// Generate writes, fact-checks and stores one batch. call replaces the API
// in tests (nil = no key check is skipped).
func (s *Store) Generate(ctx context.Context, set Settings, manual bool, call Caller, now time.Time) Result {
	if set.LakeName == "" {
		return Result{Message: "Set the lake name first."}
	}
	if call == nil {
		return Result{Message: "Add your Gemini API key first."}
	}
	if !s.gen.TryLock() {
		return Result{Message: "A batch is already being generated."}
	}
	defer s.gen.Unlock()
	s.SetStatus(map[string]any{"generating": true, "generating_since": time.Now().Unix()})
	defer s.SetStatus(map[string]any{"generating": false})
	res, err := func() (r Result, err error) {
		defer func() { // never leave the WebUI showing "generating"
			if p := recover(); p != nil {
				err = fmt.Errorf("%v", p)
			}
		}()
		return s.generateLocked(ctx, set, manual, call, now), nil
	}()
	if err != nil {
		s.SetStatus(map[string]any{"last_error": "generation failed: " + err.Error()})
		return Result{Message: "Generation failed: " + err.Error()}
	}
	return res
}

func (s *Store) recordBatch(set Settings, now time.Time, proposed, kept int, spent float64, manual bool, add []Item) {
	s.updateBank(func(b *Bank) {
		if b.Lake != "" && Norm(b.Lake) != Norm(set.LakeName) {
			b.Items, b.Deleted, b.Batches = []Item{}, []string{}, []Batch{}
		}
		b.Lake = set.LakeName
		b.Items = append(b.Items, add...)
		if len(b.Items) > MaxBank { // drop the most-shown first
			sort.SliceStable(b.Items, func(i, j int) bool {
				if b.Items[i].Shows != b.Items[j].Shows {
					return b.Items[i].Shows < b.Items[j].Shows
				}
				return b.Items[i].Created > b.Items[j].Created
			})
			b.Items = b.Items[:MaxBank]
		}
		b.Batches = append(b.Batches, Batch{At: now.Unix(), Day: Day(now), Proposed: proposed, Kept: kept,
			Cost: round(spent, 6), Manual: manual})
		if n := len(b.Batches); n > 200 {
			b.Batches = b.Batches[n-200:]
		}
	})
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (s *Store) generateLocked(ctx context.Context, set Settings, manual bool, call Caller, now time.Time) Result {
	bank := s.LoadBank().ForLake(set)
	known := make([]string, 0, len(bank.Items)+len(bank.Deleted))
	for _, it := range bank.Items {
		known = append(known, it.Key())
	}
	known = append(known, bank.Deleted...)
	recent := append([]Item(nil), bank.Items...)
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].Created > recent[j].Created })
	var avoid []string
	for _, it := range recent[:min(60, len(recent))] {
		a := it.Headline
		if a == "" {
			a = it.Question
		}
		if a == "" {
			a = it.Text
		}
		r := []rune(a)
		avoid = append(avoid, string(r[:min(70, len(r))]))
	}
	nQuiz := int(math.RoundToEven(float64(set.BatchSize) * float64(set.QuizPercent) / 100))
	nFact := set.BatchSize - nQuiz
	prompt := GenerationPrompt(set, nFact, nQuiz, avoid, now)

	calls := 1.0
	if set.Verify {
		calls = 2
	}
	if ok, why := s.CanSpend(set, WorstCaseCost(set, len(prompt))*calls, now); !ok {
		s.SetStatus(map[string]any{"last_error": "Paused: " + why})
		return Result{Message: "Not generated: " + why + "."}
	}
	spent := 0.0
	text, grounding, meta, err := call(ctx, prompt)
	if err != nil {
		s.SetStatus(map[string]any{"last_error": geminiMsg(err)})
		return Result{Message: geminiMsg(err)}
	}
	spent += s.RecordUsage(set, meta, now)

	var items []Item
	for _, raw := range ExtractJSONArray(text) {
		if it, ok := ValidateItem(raw); ok {
			items = append(items, it)
		}
	}
	proposed := len(items)
	var fresh []Item
	keys := append([]string(nil), known...)
	for _, it := range items {
		if k := it.Key(); !IsDuplicate(k, keys) {
			fresh = append(fresh, it)
			keys = append(keys, k)
		}
	}
	var titles []string
	for _, c := range grounding.Chunks {
		t := c.Title
		if t == "" {
			t = c.URI
		}
		titles = append(titles, t)
	}
	// With the fact-check on, the second (searched) call is the guard, so a
	// first draft written without searching can still be checked. Without
	// it, the draft itself must come from search results.
	if !set.Verify && !grounding.Searched() {
		s.SetStatus(map[string]any{"last_error": NoSearchHelp, "search_failed_at": time.Now().Unix()})
		return Result{Message: NoSearchHelp, Cost: spent}
	}
	if len(fresh) == 0 {
		why := " (see 'Last call to Google' below)"
		if proposed > 0 {
			why = " (all duplicates)"
		}
		msg := fmt.Sprintf("Gemini's reply had no usable new items%s, cost $%.4f.", why, spent)
		s.SetStatus(map[string]any{"last_error": msg})
		s.recordBatch(set, now, proposed, 0, spent, manual, nil)
		return Result{Message: msg, Cost: spent}
	}

	var kept []Item
	if set.Verify {
		// Small groups: Gemini searches far more reliably when asked to look
		// up a handful of statements than twenty at once. A group whose reply
		// did not search is asked once more, then dropped.
		searchedAny := false
		for g := 0; g < len(fresh); g += verifyGroup {
			group := fresh[g:min(g+verifyGroup, len(fresh))]
			var vtext string
			var vg Grounding
			for attempt := 0; attempt < 2; attempt++ {
				if ok, why := s.CanSpend(set, WorstCaseCost(set, 3000), now); !ok {
					s.SetStatus(map[string]any{"last_error": "Paused: " + why})
					break
				}
				t, gr, vm, err := call(ctx, VerifyPrompt(set, group, attempt > 0))
				if err != nil {
					s.SetStatus(map[string]any{"last_error": "fact-check failed: " + geminiMsg(err)})
					break
				}
				spent += s.RecordUsage(set, vm, now)
				vtext, vg = t, gr
				if vg.Searched() {
					break
				}
			}
			if !vg.Searched() {
				continue // unsearched twice, over budget or an API error: group dropped
			}
			searchedAny = true
			verdicts := map[int]map[string]any{}
			for _, v := range ExtractJSONArray(vtext) {
				if vm := m(v); vm != nil {
					if n, ok := jsonInt(vm["n"]); ok {
						verdicts[n] = vm
					}
				}
			}
			vtitles := append([]string(nil), titles...)
			for _, c := range vg.Chunks {
				t := c.Title
				if t == "" {
					t = c.URI
				}
				vtitles = append(vtitles, t)
			}
			for i, it := range group {
				v := verdicts[i+1]
				if strings.ToLower(pyStr(v["verdict"])) == "true" {
					it.Source = pickSource(it, vtitles, pyStr(v["source"]))
					it.Verified = "fact-checked"
					kept = append(kept, it)
				}
			}
		}
		if !searchedAny {
			s.SetStatus(map[string]any{"last_error": NoSearchHelp, "search_failed_at": time.Now().Unix()})
			s.recordBatch(set, now, proposed, 0, spent, manual, nil)
			return Result{Message: NoSearchHelp, Cost: spent}
		}
	} else {
		support := supportedByGrounding(fresh, text, grounding)
		for i, it := range fresh {
			if len(support[i]) == 0 {
				continue
			}
			var idx []int
			for c := range support[i] {
				idx = append(idx, c)
			}
			sort.Ints(idx)
			var ts []string
			for _, c := range idx {
				if c < len(titles) {
					ts = append(ts, titles[c])
				}
			}
			it.Source = pickSource(it, ts, it.Source)
			it.Verified = "search-backed"
			kept = append(kept, it)
		}
	}
	stamp := now.Unix()
	for n := range kept {
		sum := sha1.Sum([]byte(fmt.Sprintf("%d-%d-%s", stamp, n, kept[n].Key())))
		kept[n].ID = hex.EncodeToString(sum[:])[:12]
		kept[n].Created, kept[n].Shows, kept[n].LastShown = stamp, 0, 0
	}
	s.recordBatch(set, now, proposed, len(kept), spent, manual, kept)
	msg := fmt.Sprintf("Added %d new item%s (%d dropped as duplicates or unconfirmed), cost $%.4f.",
		len(kept), plural(len(kept)), proposed-len(kept), spent)
	s.SetStatus(map[string]any{"last_error": "", "last_batch": msg, "search_failed_at": 0})
	return Result{OK: true, Message: msg, Kept: len(kept), Proposed: proposed, Cost: spent}
}
