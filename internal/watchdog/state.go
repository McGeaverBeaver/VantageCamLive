package watchdog

import (
	"encoding/json"
	"os"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

// State is the watchdog's memory, persisted to watchdog_state.json for the
// WebUI (same keys as watchdog.py).
type State struct {
	Attempt          int
	TotalRestarts    int
	LastHealthy      time.Time
	LastRestart      time.Time
	Standby          string // reason while restarts are suspended
	FailedRecoveries int
	LastStatus       string
	IngestHealth     string
	OfflineSince     time.Time
	LastCheck        time.Time
	ColdRestarts     int // in the current not-live episode
	LastColdRestart  time.Time
	GoLiveAttempts   int // in the current not-live episode
	LastGoLive       time.Time
	Created          int // broadcasts created by this process
	CreatedEpisode   int
	ReadySince       time.Time // when YouTube parked a bound broadcast at "ready"
	LastAssessment   string

	rtspWasDown bool
}

// Python's datetime.isoformat() for naive local times.
const isoLocal = "2006-01-02T15:04:05.999999"

func parseISO(s string) time.Time {
	for _, layout := range []string{isoLocal, "2006-01-02T15:04:05", time.RFC3339Nano} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

// load restores the lifetime statistics. The backoff counter is NOT carried
// over: an attempt count from an old incident would start a freshly booted
// install at the maximum delay.
func (w *Watchdog) loadState() {
	data, err := os.ReadFile(w.file("watchdog_state.json"))
	if err != nil {
		return
	}
	var raw struct {
		Attempt       int     `json:"attempt"`
		TotalRestarts int     `json:"total_restarts"`
		LastHealthy   *string `json:"last_healthy"`
		LastRestart   *string `json:"last_restart"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		w.logf("Could not load state: %v", err)
		return
	}
	w.st.TotalRestarts = raw.TotalRestarts
	if raw.Attempt != 0 {
		w.logf("Resetting backoff counter (was %d from a previous run)", raw.Attempt)
	}
	if raw.LastHealthy != nil {
		w.st.LastHealthy = parseISO(*raw.LastHealthy)
	}
	if raw.LastRestart != nil {
		w.st.LastRestart = parseISO(*raw.LastRestart)
	}
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullTime(t time.Time, iso bool) any {
	if t.IsZero() {
		return nil
	}
	if iso {
		return t.Local().Format(isoLocal)
	}
	return t.Unix()
}

func (w *Watchdog) save() {
	st := &w.st
	offlineFor := 0
	if !st.OfflineSince.IsZero() {
		offlineFor = int(w.now().Sub(st.OfflineSince).Seconds())
	}
	data, _ := json.Marshal(map[string]any{
		"attempt":            st.Attempt,
		"total_restarts":     st.TotalRestarts,
		"last_healthy":       nullTime(st.LastHealthy, true),
		"last_restart":       nullTime(st.LastRestart, true),
		"standby":            nullStr(st.Standby),
		"failed_recoveries":  st.FailedRecoveries,
		"last_status":        nullStr(st.LastStatus),
		"ingest_health":      nullStr(st.IngestHealth),
		"offline_for":        offlineFor,
		"last_check":         nullTime(st.LastCheck, false),
		"cold_restarts":      st.ColdRestarts,
		"last_cold_restart":  nullTime(st.LastColdRestart, false),
		"go_live_attempts":   st.GoLiveAttempts,
		"last_go_live":       nullTime(st.LastGoLive, false),
		"created_broadcasts": st.Created,
		"last_assessment":    st.LastAssessment,
	})
	path := w.file("watchdog_state.json")
	if err := os.WriteFile(path+".tmp", data, 0o644); err == nil {
		err = atomicfile.Replace(path+".tmp", path)
		if err != nil {
			w.logf("Could not save state: %v", err)
		}
	}
}

func (w *Watchdog) resetBackoff() {
	w.st.Attempt = 0
	w.st.LastHealthy = w.now()
	w.save()
}

func (w *Watchdog) incrementAttempt() {
	w.st.Attempt++
	w.st.TotalRestarts++
	w.st.LastRestart = w.now()
	w.save()
}

// clearEpisode forgets everything about the current not-live episode.
func (w *Watchdog) clearEpisode() {
	st := &w.st
	st.OfflineSince = time.Time{}
	st.FailedRecoveries = 0
	st.Standby = ""
	st.ColdRestarts = 0
	st.LastColdRestart = time.Time{}
	st.GoLiveAttempts = 0
	st.CreatedEpisode = 0
	st.ReadySince = time.Time{}
}
