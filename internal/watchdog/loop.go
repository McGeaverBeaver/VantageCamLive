package watchdog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// loop holds the per-run counters of watchdog.py's run_watchdog.
type loop struct {
	offline, live  int
	lastPublic     time.Time
	alertedOffline bool
	wasPaused      bool
	vis            *visibility
}

// Run is the watchdog. It returns when ctx ends.
func (w *Watchdog) Run(ctx context.Context) {
	w.ctx = ctx
	c := w.Cfg
	apiOn := w.API != nil && w.API.Configured()
	if c.StatusURL == "" && !apiOn {
		w.logf("Neither YouTube API credentials nor WATCHDOG_STATUS_URL are set - watchdog cannot function")
		return
	}
	w.loadState()
	w.banner()
	w.logf("VANTAGECAM SELF-HEALING WATCHDOG v3.0 (Go) STARTED")
	w.banner()
	if apiOn {
		extra := ""
		if c.StatusURL != "" {
			extra = "; fallback URL ignored: " + c.StatusURL
		}
		w.logf("Status source: YouTube Data API (direct)%s", extra)
	} else {
		w.logf("Status source: %s", c.StatusURL)
	}
	src := "Not configured"
	if u := w.cameraURL(); u != "" {
		src = redact.MaskRTSPURL(u)
	}
	w.logf("RTSP Source: %s", src)
	w.logf("Check interval: %.0fs", c.CheckInterval.Seconds())
	w.logf("Initial delay: %.0fs", c.InitialDelay.Seconds())
	w.logf("Max backoff delay: %.0fs", c.MaxDelay.Seconds())
	w.logf("Stability threshold: %.0fs", c.StabilityThreshold.Seconds())
	w.logf("Verification timeout: %.0fs", c.VerificationWindow.Seconds())
	w.logf("Startup grace (every encoder start): %.0fs", c.StartupDelay.Seconds())
	w.logf("Offline grace before recovery: %.0fs", c.OfflineGrace.Seconds())
	w.logf("Max futile recoveries before standing by: %d", c.MaxRecoveries)
	w.logf("Cold restart: wait up to %.0fs for YouTube to release the stream, +%.0fs doubling per attempt up to %.0fs; retried every %.0fs while not live",
		c.ColdMaxGap.Seconds(), c.ColdMargin.Seconds(), c.ColdMaxMargin.Seconds(), c.ColdInterval.Seconds())
	w.logf("Go Live via API: %s (%d attempts); rebind: %s; create broadcast: %s",
		on(c.GoLive), c.GoLiveAttempts, on(c.Rebind), on(c.CreateBroadcast))
	if c.VerificationWindow < 300*time.Second {
		w.logf("WATCHDOG_VERIFICATION_TIMEOUT=%.0fs is shorter than the time YouTube can take to start a broadcast - recoveries may be judged failed too early. 300s is recommended (remove the variable to use the default).",
			c.VerificationWindow.Seconds())
	}
	w.logf("RTSP health check: %s", onOff(c.RTSPCheck))
	w.logf("Verbose logging: %s", onOff(c.Verbose))
	w.banner()

	w.validateDiscord()
	w.validateCredentials()
	if c.RTSPCheck && w.cameraURL() != "" {
		w.logf("Performing initial RTSP source health check...")
		w.logf("Initial RTSP status: %s", w.cameraTCP())
	}
	w.banner()

	// The per-encoder startup grace covers restarts; this one avoids a burst
	// of pointless polls while everything is still booting.
	w.logf("Waiting %.0f seconds for initial stream startup...", c.StartupDelay.Seconds())
	w.isleep(c.StartupDelay)

	l := &loop{lastPublic: w.now().Add(-time.Hour), vis: &visibility{w: w, state: "healthy", since: w.now()}}
	if c.AutoVisibility {
		w.logf("Auto-visibility: %s during outages, %s when healthy (grace %.0fs/%.0fs)",
			c.OutageVisibility, c.HealthyVisibility, c.OutageGrace.Seconds(), c.RecoveryGrace.Seconds())
	}
	for ctx.Err() == nil {
		w.tick(l)
		if ctx.Err() == nil {
			w.sleep(c.CheckInterval)
		}
	}
	w.logf("Watchdog stopped")
}

func on(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func (w *Watchdog) enterStandby(reason, detail string) {
	if w.st.Standby != reason {
		w.st.Standby = reason
		w.logf("STANDING BY (%s): %s", reason, detail)
		w.event("watchdog_standby", "Watchdog standing by: "+detail, "warn")
		w.alert(reason, detail)
	}
	w.save()
}

func (l *loop) clear(w *Watchdog) {
	l.offline, l.live = 0, 0
	w.clearEpisode()
}

// recovered is the shared tail of every successful recovery.
func (w *Watchdog) recovered(l *loop, logMsg, eventMsg, alertMsg string) {
	l.offline = 0
	st := &w.st
	st.OfflineSince = time.Time{}
	st.FailedRecoveries = 0
	st.ColdRestarts = 0
	st.GoLiveAttempts = 0
	st.ReadySince = time.Time{}
	w.save()
	w.logf("%s", logMsg)
	if eventMsg != "" {
		w.event("watchdog_resume", eventMsg, "success")
	}
	w.isleep(10 * time.Second) // give YouTube a moment
	w.ensurePublic()
	l.lastPublic = w.now()
	w.alert("stream_recovered", alertMsg)
	l.alertedOffline = false
}

// tick is one pass of the main loop.
func (w *Watchdog) tick(l *loop) {
	defer func() {
		if r := recover(); r != nil {
			w.logf("Watchdog error: %v", r)
		}
	}()
	st := &w.st
	c := w.Cfg
	if w.paused() {
		if !l.wasPaused {
			w.logf("Broadcast is stopped by the operator - watchdog standing down")
			l.wasPaused = true
			l.clear(w)
			st.Attempt = 0
			st.LastStatus = "stopped"
			w.save()
		}
		return
	}
	if l.wasPaused {
		// Operator pressed Start: a fresh start, judged afresh.
		l.wasPaused = false
		w.logf("Broadcast resumed by the operator - counters reset, giving the new encoder %.0fs before judging it", c.StartupDelay.Seconds())
		l.clear(w)
		st.Attempt = 0
		w.save()
	}

	now := w.now()
	status, snap := w.status()
	health := ingestHealth(snap)
	st.LastStatus, st.IngestHealth, st.LastCheck = status, health, now

	// Unhealthy for visibility purposes: BRB on air, or YouTube says offline
	l.vis.update(w.fallbackMode() || status == "offline")

	switch status {
	case "live":
		w.onLive(l)
	case "offline":
		w.onOffline(l, now, snap, health)
	default:
		// Could be a network issue with the status source - never restart
		w.logf("Status check returned error - will retry")
		w.save()
	}

	// FFmpeg progress as a secondary indicator (not while the BRB encoder owns
	// the output: transitions would read as stalls)
	if !w.fallbackMode() {
		p := w.progress()
		if status == "live" && p != nil && !*p {
			w.logf("FFmpeg progress check failed despite 'live' status - monitoring...")
		}
		if st.Standby != "" && w.encoderRunning() && p != nil && !*p {
			// The encoder itself is now sick: a restart fixes that, so the
			// standby no longer applies.
			w.logf("Encoder stalled while standing by (%s) - restarts re-enabled", st.Standby)
			st.Standby = ""
			st.FailedRecoveries = 0
			w.save()
		}
	}
}

func (w *Watchdog) onLive(l *loop) {
	st := &w.st
	if l.offline > 0 {
		w.logf("Stream recovered! Was offline for %d checks", l.offline)
		if l.alertedOffline {
			w.alert("stream_recovered", fmt.Sprintf("Stream back online after %d offline checks.\nTotal restarts this session: %d", l.offline, st.TotalRestarts))
			l.alertedOffline = false
		}
	}
	if st.Standby != "" {
		w.logf("Stream is live again - leaving standby (%s)", st.Standby)
		w.event("watchdog_resume", "Stream live again - watchdog resumed", "success")
	}
	l.offline = 0
	l.live++
	st.OfflineSince = time.Time{}
	st.FailedRecoveries = 0
	st.Standby = ""
	st.ColdRestarts = 0
	st.GoLiveAttempts = 0
	st.CreatedEpisode = 0
	st.ReadySince = time.Time{}
	switch {
	case st.Attempt == 0:
		w.resetBackoff()
	case time.Duration(l.live)*w.Cfg.CheckInterval >= w.Cfg.StabilityThreshold:
		// Only after the stream has stayed live for the stability window
		w.resetBackoff()
		w.logf("Backoff counter reset after stable connection")
	default:
		w.save()
	}
	// Keep the broadcast public (every 5 minutes while live)
	if w.now().Sub(l.lastPublic) > 5*time.Minute {
		w.ensurePublic()
		l.lastPublic = w.now()
	}
}

func (w *Watchdog) onOffline(l *loop, now time.Time, snap *youtube.Snapshot, health string) {
	st := &w.st
	c := w.Cfg
	l.offline++
	l.live = 0
	if st.OfflineSince.IsZero() {
		st.OfflineSince = now
	}
	age, running := w.encoderAge()
	offlineFor := int(now.Sub(st.OfflineSince).Seconds())
	var b *youtube.Broadcast
	var in *youtube.Ingest
	if snap != nil {
		b, in = snap.Broadcast, snap.Ingest
	}
	// A broadcast parked at "ready" with our ingest healthy will not start by
	// itself: after GoLiveReady the grace periods no longer apply.
	if v, _ := youtube.Assess(b, in); (v == youtube.VerdictGoLive || v == youtube.VerdictRebind) && youtube.IsReceiving(health) {
		if st.ReadySince.IsZero() {
			st.ReadySince = now
		}
	} else {
		st.ReadySince = time.Time{}
	}
	readyLong := !st.ReadySince.IsZero() && now.Sub(st.ReadySince) >= c.GoLiveReady

	switch {
	case running && age < c.StartupDelay && !readyLong:
		// Someone just started an encoder; YouTube needs minutes to create
		// and auto-start a broadcast.
		w.logf("Stream OFFLINE but the encoder started %ds ago - waiting out the %.0fs startup grace (ingest: %s)",
			int(age.Seconds()), c.StartupDelay.Seconds(), orNA(health))
		st.OfflineSince = now // the clock starts after the grace
		w.save()

	case w.fallbackMode():
		// The supervisor is handling camera recovery; nothing here can help.
		w.logf("In fallback mode - the supervisor is handling camera recovery, skipping watchdog restart")
		l.offline = 0
		st.OfflineSince = time.Time{}
		w.save()

	case (l.offline < 2 || time.Duration(offlineFor)*time.Second < c.OfflineGrace) && !readyLong:
		extra := ""
		if !st.ReadySince.IsZero() {
			extra = fmt.Sprintf(", broadcast ready for %ds", int(now.Sub(st.ReadySince).Seconds()))
		}
		w.logf("Stream OFFLINE for %ds (grace %.0fs, check %d, ingest: %s%s)", offlineFor, c.OfflineGrace.Seconds(), l.offline, orNA(health), extra)
		w.save()

	case b != nil && b.Lifecycle == "liveStarting":
		w.logf("Broadcast is liveStarting on YouTube - waiting for it to go live")
		w.save()

	case youtube.IsReceiving(health):
		w.receivingNotLive(l, now, snap, health, offlineFor)

	case st.FailedRecoveries >= c.MaxRecoveries && w.locallyHealthy():
		w.enterStandby("restarts_not_helping", fmt.Sprintf("%d recoveries in a row failed; the encoder is running and producing frames (ingest: %s). Offline for %ds.",
			st.FailedRecoveries, orDefault(health, "unknown"), offlineFor))

	default:
		if st.Standby != "" {
			w.logf("Leaving standby (%s): new evidence (ingest: %s, encoder healthy: %t)", st.Standby, orNA(health), w.locallyHealthy())
			st.Standby = ""
		}
		w.logf("Stream confirmed OFFLINE for %ds (ingest: %s) - initiating recovery", offlineFor, orNA(health))
		if !l.alertedOffline {
			w.alert("stream_offline", fmt.Sprintf("Stream went offline (ingest health: %s). Attempting recovery...\nAttempt #%d", orDefault(health, "unknown"), st.Attempt+1))
			l.alertedOffline = true
		}
		restarted := w.restartStream()
		result := verifyFailed
		if restarted {
			result = w.verify()
		}
		switch {
		case result == verifyOK:
			w.logf("Checking broadcast visibility after recovery...")
			w.recovered(l, "[OK] Stream recovered", "", fmt.Sprintf("Stream successfully recovered!\nTotal restarts this session: %d", st.TotalRestarts))
		case restarted:
			// Re-establish the verdict from scratch before the next attempt,
			// so one failed recovery never rolls straight into the next kill.
			// (A verification that ended at "ready" is picked up by the
			// readiness check on the next pass.)
			st.FailedRecoveries++
			l.offline = 0
			st.OfflineSince = time.Time{}
			w.save()
			w.logf("Recovery #%d did not bring the stream back - re-evaluating from scratch", st.FailedRecoveries)
		default:
			w.save()
			w.logf("No restart performed this cycle (see above) - will re-check")
		}
	}
}

// receivingNotLive handles "YouTube receives our data, yet nothing is
// live": nearly always the encoder reconnected after a drop before YouTube
// marked the stream inactive, so auto-start never fired.
func (w *Watchdog) receivingNotLive(l *loop, now time.Time, snap *youtube.Snapshot, health string, offlineFor int) {
	st := &w.st
	c := w.Cfg
	in := snap.Ingest
	reasons := ""
	if len(in.Reasons) > 0 {
		reasons = " (" + strings.Join(in.Reasons, ", ") + ")"
	}
	detail := fmt.Sprintf("Offline for %ds while YouTube reports the ingest as '%s'%s. Encoder running: %s.",
		offlineFor, health, reasons, pyBool(w.encoderRunning()))
	b := snap.Broadcast
	verdict, why := youtube.Assess(b, in)
	st.LastAssessment = verdict + ": " + why
	w.logf("Go Live assessment: %s - %s", verdict, why)
	due := st.LastColdRestart.IsZero() || now.Sub(st.LastColdRestart) >= c.ColdInterval

	switch {
	case verdict == youtube.VerdictRebind && c.Rebind && !w.fallbackMode():
		// Studio keeps the broadcast on another stream key: bind ours
		if nb := w.rebind(b, in); nb != nil {
			b, verdict = nb, youtube.VerdictGoLive
		}
	case verdict == youtube.VerdictNoBroadcast && c.CreateBroadcast && in.ID != "" &&
		st.ColdRestarts >= 1 && st.CreatedEpisode < 2 && !w.fallbackMode():
		// No broadcast, and a cold restart did not make YouTube create one
		if nb := w.createBroadcast(in); nb != nil {
			b, verdict = nb, youtube.VerdictGoLive
		}
	}

	switch {
	case c.GoLive && verdict == youtube.VerdictGoLive && st.GoLiveAttempts < c.GoLiveAttempts && !w.fallbackMode():
		st.GoLiveAttempts++
		st.Standby = ""
		if w.goLive(b, in) && w.verify() == verifyOK {
			w.recovered(l, "[OK] Go Live through the API brought the broadcast live",
				"Go Live through the API brought the broadcast live",
				fmt.Sprintf("Broadcast live again after Go Live through the API.\nTotal restarts this session: %d", st.TotalRestarts))
		} else {
			l.offline = 0
			st.OfflineSince = time.Time{}
			w.save()
			w.logf("Go Live attempt #%d did not bring the broadcast live - re-evaluating from scratch", st.GoLiveAttempts)
		}
	case due && !w.fallbackMode():
		st.Standby = ""
		if w.coldRestart(detail) && w.verify() == verifyOK {
			w.recovered(l, "[OK] Cold restart brought the broadcast live",
				"Cold restart brought the broadcast live",
				fmt.Sprintf("Broadcast live again after a cold restart.\nTotal restarts this session: %d", st.TotalRestarts))
		} else {
			l.offline = 0
			st.OfflineSince = time.Time{}
			w.save()
			w.logf("Cold restart did not bring a broadcast live - re-evaluating from scratch")
		}
	default:
		left := c.ColdInterval
		if !st.LastColdRestart.IsZero() {
			left = c.ColdInterval - now.Sub(st.LastColdRestart)
		}
		w.enterStandby("broadcast_not_live", fmt.Sprintf("%s Assessment: %s. Go Live attempts: %d; cold restart #%d did not help; next one in %d min unless Studio is fixed first.",
			detail, why, st.GoLiveAttempts, st.ColdRestarts, int(max(0, left).Minutes())))
	}
}

func pyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
}
