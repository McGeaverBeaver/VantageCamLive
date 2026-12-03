// Package events is the broadcast event timeline, a port of events.py.
//
// A compact, append-only record of what an operator cares about (encoder
// starts and stops, fallback, watchdog restarts, visibility changes, sponsor
// rotations), stored as JSON Lines in events.jsonl in the config folder. The
// format is unchanged, so the timeline from a Docker install carries over.
package events

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
)

const (
	maxEvents   = 2000 // trimmed back to this when the cap is exceeded
	trimTrigger = 3000
	trimBytes   = 300 * 1024
	readWindow  = 512 * 1024
)

// Levels allowed in the file.
var Levels = []string{"info", "warn", "error", "success"}

// TypeInfo is the icon and default level of a known event type.
type TypeInfo struct{ Icon, Level string }

// Types lists known event types. Unknown types still record fine.
var Types = map[string]TypeInfo{
	"boot":             {"power", "info"},
	"encoder_start":    {"play", "success"},
	"encoder_stop":     {"stop", "warn"},
	"encoder_fail":     {"alert", "error"},
	"fallback_enter":   {"alert", "warn"},
	"fallback_exit":    {"play", "success"},
	"operator_stop":    {"stop", "warn"},
	"operator_start":   {"play", "success"},
	"watchdog":         {"shield", "warn"},
	"watchdog_standby": {"shield", "warn"},
	"watchdog_resume":  {"shield", "success"},
	"encoder_retry":    {"alert", "warn"},
	"visibility":       {"eye", "info"},
	"layout":           {"layout", "info"},
	"audio":            {"audio", "info"},
	"sponsor":          {"sponsor", "info"},
	"camera_down":      {"camera", "error"},
	"camera_up":        {"camera", "success"},
}

// Event is one line of events.jsonl.
type Event struct {
	TS    int64  `json:"ts"`
	Type  string `json:"type"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

// Log is one events.jsonl file.
type Log struct {
	File string
	Now  func() time.Time
	mu   sync.Mutex
}

// Default is the timeline in the config folder.
func Default() *Log { return &Log{File: paths.Config("events.jsonl")} }

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func validLevel(l string) bool {
	for _, x := range Levels {
		if x == l {
			return true
		}
	}
	return false
}

// Record appends one event. level "" means the type's default. It never
// fails loudly: telemetry must not break the caller.
func (l *Log) Record(eventType, message, level string) {
	if level == "" {
		level = Types[eventType].Level
	}
	if !validLevel(level) {
		level = "info"
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	ev := Event{TS: now().Unix(), Type: truncRunes(eventType, 40), Level: level,
		Msg: truncRunes(redact.Redact(message), 400)}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(ev) != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(buf.Bytes())
	_ = f.Close()
	l.maybeTrim()
}

// maybeTrim keeps the file bounded without rewriting it on every append.
func (l *Log) maybeTrim() {
	st, err := os.Stat(l.File)
	if err != nil || st.Size() < trimBytes {
		return
	}
	data, err := os.ReadFile(l.File)
	if err != nil {
		return
	}
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) <= trimTrigger {
		return
	}
	tmp := l.File + ".tmp"
	if os.WriteFile(tmp, []byte(strings.Join(lines[len(lines)-maxEvents:], "")), 0o644) != nil {
		_ = os.Remove(tmp)
		return
	}
	_ = atomicfile.Replace(tmp, l.File)
}

// Read returns the most recent events first. since <= 0 means no lower bound;
// an empty types list means every type. Partial or corrupt lines are skipped.
func (l *Log) Read(limit int, since int64, types []string) []Event {
	f, err := os.Open(l.File)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > readWindow {
		_, _ = f.Seek(st.Size()-readWindow, io.SeekStart)
	}
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(strings.ToValidUTF8(sc.Text(), "�"))
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev Event
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if since > 0 && ev.TS < since {
			continue
		}
		if len(want) > 0 && !want[ev.Type] {
			continue
		}
		out = append(out, ev)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
