package engine

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Operator controls used by the admin API. They work through the same flag
// files as start.sh (stream_paused, restart_hold, retry_now), so the
// supervisor loop behaves exactly as it does for the Python WebUI.

// EncoderPID is the broadcast encoder's process id, 0 when none runs.
func (e *Engine) EncoderPID() int {
	if cur := e.pub.Load(); cur != nil && alive(cur.p) {
		return cur.p.PID()
	}
	return 0
}

// CompositorPID is the local-mode compositor's process id, 0 when none runs.
func (e *Engine) CompositorPID() int {
	if cur := e.comp.Load(); cur != nil && alive(cur.p) {
		return cur.p.PID()
	}
	return 0
}

// Paused reports whether the operator stopped the broadcast.
func (e *Engine) Paused() bool { return e.paused() }

func (e *Engine) record(typ, msg, level string) {
	if e.Events != nil {
		e.Events.Record(typ, msg, level)
	}
}

// Nudge cancels every pending wait: the watchdog's restart hold and the
// supervisor's own backoff, so the encoder relaunches within seconds.
func (e *Engine) Nudge() {
	_ = os.Remove(e.Files.RestartHold())
	_ = os.WriteFile(e.Files.RetryNow(), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o644)
}

// StopBroadcast stops publishing and keeps it stopped until StartBroadcast.
func (e *Engine) StopBroadcast() string {
	_ = os.WriteFile(e.Files.Paused(), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o644)
	if cur := e.pub.Load(); cur != nil && alive(cur.p) {
		go cur.p.Stop(8 * time.Second)
	}
	e.log("Broadcast STOPPED by operator")
	e.record("operator_stop", "Broadcast stopped from the WebUI", "warn")
	return "Broadcast stopped. It will stay stopped until you press Start."
}

// StartBroadcast clears the pause flag and any pending backoff. When the
// broadcast was not paused it means "retry now".
func (e *Engine) StartBroadcast() string {
	existed := e.paused()
	_ = os.Remove(e.Files.Paused())
	e.Nudge()
	if existed {
		e.log("Broadcast STARTED by operator")
		e.record("operator_start", "Broadcast started from the WebUI", "success")
		return "Broadcast starting - the encoder comes up within a few seconds."
	}
	if e.EncoderPID() != 0 {
		return "Broadcast was already running."
	}
	e.log("Operator asked for an immediate retry")
	e.record("operator_start", "Retry requested from the WebUI", "info")
	return "Retrying now - any pending backoff was cancelled."
}

// Restart relaunches the encoder(s) so a new layout, audio mode or secret
// takes effect. The supervisor rebuilds the filter graph before every launch.
// A short restart_hold marks it as a managed restart, so the supervisor skips
// the fallback detour.
func (e *Engine) Restart(reason string) (bool, string) {
	type target struct {
		p    *published
		name string
	}
	var targets []target
	if cur := e.pub.Load(); cur != nil && alive(cur.p) {
		targets = append(targets, target{cur, "broadcast"})
	}
	if cur := e.comp.Load(); cur != nil && alive(cur.p) {
		targets = append(targets, target{cur, "compositor"})
	}
	if len(targets) == 0 {
		return false, "No running broadcast FFmpeg process found"
	}
	if err := os.WriteFile(e.Files.RestartHold(), []byte(strconv.FormatInt(time.Now().Unix()+2, 10)), 0o644); err != nil {
		return false, fmt.Sprintf("Failed to signal FFmpeg: %v", err)
	}
	var names []string
	for _, t := range targets {
		e.log("[Admin] Stopping %s ffmpeg pid %d (%s)", t.name, t.p.p.PID(), reason)
		go t.p.p.Stop(8 * time.Second)
		names = append(names, fmt.Sprintf("%s PID %d", t.name, t.p.p.PID()))
	}
	return true, "Restart signal sent to " + strings.Join(names, ", ")
}
