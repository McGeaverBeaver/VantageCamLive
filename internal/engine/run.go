package engine

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

func (e *Engine) startCamera(audio string) (Proc, error) {
	e.refreshFacts()
	ovs, l := e.overlays()
	e.log("Overlay layout: %s", layoutSummary(l))
	e.log("On air: %s", readTrim(e.Files.Program(), "live"))
	e.log("Pipeline: %s", e.describeComposite())
	j := pipeline.Job{Settings: e.settings(), Camera: e.Facts().CameraInputURL, Overlays: ovs,
		Audio: audio, Music: e.Files.MusicPlaylist(), Output: e.output}
	return e.Runner.Start(pipeline.CameraArgs(j))
}

func (e *Engine) startFallback() (Proc, error) {
	e.log("[Fallback] Starting 'We'll Be Right Back' stream (With Overlays)...")
	e.refreshFacts()
	ovs, l := e.overlays()
	e.log("Overlay layout: %s", layoutSummary(l))
	if e.Hooks.EnsureFallback != nil {
		_ = e.Hooks.EnsureFallback(e.Files.Fallback(), e.Cfg.YouTubeWidth, e.Cfg.YouTubeHeight)
	}
	j := pipeline.Job{Settings: e.settings(), Overlays: ovs, Output: e.output}
	return e.Runner.Start(pipeline.FallbackArgs(j, e.Files.Fallback()))
}

// stopCur stops the current encoder politely.
func (e *Engine) stopCur(grace time.Duration) {
	if alive(e.cur) {
		e.cur.Stop(grace)
	}
}

// RunDirect is the direct-to-YouTube supervisor: one FFmpeg process from
// camera (or the BRB card) straight to the relay. It returns when ctx ends.
func (e *Engine) RunDirect(ctx context.Context) {
	e.mode = "normal"
	pauseAnnounced := false
	var started time.Time
	audio := pipeline.AudioMuted
	for ctx.Err() == nil {
		// Operator-requested stop: hold everything down until Start.
		if e.paused() {
			if alive(e.cur) {
				e.log("[Control] Broadcast stopped by operator - terminating FFmpeg (PID %d)", e.cur.PID())
				e.stopCur(10 * time.Second)
				e.noteExit()
			}
			if !pauseAnnounced {
				e.log("[Control] Broadcast is STOPPED. Press Start in the Admin WebUI to resume.")
				e.event("operator_stop", "warn", "Broadcast stopped by operator")
				e.setStreamMode("stopped")
				e.state("stopped", 0, 0, "Stopped by operator")
				pauseAnnounced = true
			}
			e.cur = nil
			sleep(ctx, e.Timing.PauseTick)
			continue
		}
		if pauseAnnounced {
			e.log("[Control] Broadcast resumed by operator.")
			e.event("operator_start", "success", "Broadcast resumed by operator")
			pauseAnnounced = false
			e.mode = "normal"
			e.setStreamMode("normal")
			_ = os.Remove(e.Files.RestartHold())
			_ = os.Remove(e.Files.RetryNow())
			// A deliberate Start is a clean slate: no inherited backoff
			e.startupFails, e.outputFails = 0, 0
		}

		if !alive(e.cur) {
			e.applyEncoderChoice(ctx)
			if e.mode == "normal" {
				if !e.launchNormal(ctx, &started, &audio) {
					continue
				}
			} else {
				e.refreshFacts()
				e.settle(ctx)
				p, err := e.startFallback()
				if err != nil {
					e.log("[Fallback] could not start FFmpeg: %v", err)
					sleep(ctx, 5*e.Timing.Tick)
					continue
				}
				e.cur, started = p, time.Now()
				e.writePID(p)
				e.state("fallback", 0, 0, "Camera unreachable - BRB screen on air")
			}
		}

		handled := e.monitor(ctx, started, audio)
		if ctx.Err() != nil {
			break
		}
		if handled || alive(e.cur) {
			continue
		}
		e.afterExit(ctx, started)
	}
	e.stopCur(10 * time.Second)
}

// launchNormal starts the camera encoder (with retries and diagnosis). It
// returns false when the caller should go round the loop again.
func (e *Engine) launchNormal(ctx context.Context, started *time.Time, audio *string) bool {
	e.honorRestartHold(ctx)
	trimLog(e.Files.FFmpegLog())
	_ = os.Remove(e.Files.RetryNow())
	e.settle(ctx)
	e.state("starting", e.startupFails, 0, "Launching the encoder")
	e.refreshFacts()
	e.waitCameraRelay(ctx, e.Timing.RelayWait)
	e.decideComposite(ctx)
	for retry := 0; retry < 3 && ctx.Err() == nil; retry++ {
		*audio = e.audioMode()
		p, err := e.startCamera(*audio)
		if err != nil {
			e.log("Could not run FFmpeg (%v)", err)
		} else {
			e.cur, *started = p, time.Now()
			sleep(ctx, e.Timing.StartupCheck)
			if alive(p) {
				break
			}
		}
		e.noteExit()
		e.log("Startup attempt %d failed. Retrying in 2s...", retry+1)
		if retry < 2 {
			e.settle(ctx)
		}
	}
	if ctx.Err() != nil {
		return false
	}
	if !alive(e.cur) && e.compositeStepDown(ctx) {
		// Camera is fine but the GPU pipeline would not start: try the
		// next pipeline down before blaming camera or ingest.
		e.cur = nil
		return false
	}
	if !alive(e.cur) {
		// Diagnose WHICH leg failed before deciding what to do. The BRB
		// screen publishes to the same output, so falling back when the
		// output is broken just fails again and hammers the ingest.
		e.startupFails++
		outputSide := false
		f := e.Facts()
		_, yh, yp := ParseIngest(e.Cfg.YouTubeURL)
		switch {
		case !e.Health.Ingest():
			e.log("[ERROR] Cannot reach the ingest %s:%d.", yh, yp)
			e.log("[ERROR] Nothing can be published until that endpoint is reachable from this computer.")
			outputSide = true
		case e.Health.CameraHost() && !e.Health.CameraRelay():
			e.log("[ERROR] The camera answers on %s:%d but its stream cannot be pulled", f.RTSPHost, f.RTSPPort)
			e.log("[ERROR] (wrong credentials or path, or the camera is still booting) - see the [MediaMTX] lines above.")
		case e.Health.CameraHost():
			// A GPU whose driver broke since boot looks like this too: check
			// the encoder itself before blaming the output.
			if e.backend().IsHardware() && !e.encoderWorks(ctx, e.backend()) && e.nextBackend(ctx) {
				e.cur = nil
				return false
			}
			e.log("[ERROR] Camera AND ingest (%s:%d) are both reachable, but FFmpeg refused to start.", yh, yp)
			if e.Hooks.IngestDiagnosis != nil {
				for _, l := range e.Hooks.IngestDiagnosis() {
					e.log("%s", l)
				}
			}
			e.log("[ERROR] If the probe above says the ingest is fine, this is an output-side")
			e.log("[ERROR] rejection: a bad/rotated stream key, a broadcast that is not live-ready,")
			e.log("[ERROR] or another encoder already publishing with the same key.")
			e.log("[ERROR] Last FFmpeg output:")
			for _, l := range lastLogLines(e.Files.FFmpegLog(), 8) {
				e.log("    %s", l)
			}
			outputSide = true
		}
		if outputSide {
			backoff := min(e.startupFails*10, 120)
			e.log("Staying in normal mode (BRB would hit the same output). Retry #%d in %ds...", e.startupFails, backoff)
			e.event("encoder_fail", "error", fmt.Sprintf("Publishing failed (attempt %d) - ingest reachable but refused; retrying in %ds", e.startupFails, backoff))
			e.state("retry_wait", e.startupFails, time.Now().Unix()+int64(backoff), lastFFmpegError(e.Files.FFmpegLog()))
			e.cur = nil
			// Ends early on Stop or "Retry now"; a nudge also forgets the
			// failure streak, the operator has presumably fixed something.
			if !e.waitOrNudge(ctx, time.Duration(backoff)*e.Timing.BackoffUnit) {
				e.startupFails = 0
			}
			return false
		}
		if e.Cfg.FallbackEnabled {
			e.log("Camera unreachable at startup. Switching to Fallback...")
			e.event("camera_down", "error", "Camera unreachable at startup - showing BRB screen")
			e.mode = "fallback"
			e.setStreamMode("fallback")
			p, err := e.startFallback()
			if err != nil {
				e.log("[Fallback] could not start FFmpeg: %v", err)
				e.cur = nil
				return false
			}
			e.cur, *started = p, time.Now()
		} else {
			e.log("Startup failed and fallback is disabled. Retrying in 10s...")
			e.state("retry_wait", e.startupFails, time.Now().Unix()+10, lastFFmpegError(e.Files.FFmpegLog()))
			e.cur = nil
			if !e.waitOrNudge(ctx, 10*e.Timing.BackoffUnit) {
				e.startupFails = 0
			}
			return false
		}
	}
	e.startupFails = 0
	e.writePID(e.cur)
	e.log("FFmpeg started (PID: %d)", e.cur.PID())
	e.event("encoder_start", "success", fmt.Sprintf("Encoder started (PID %d, audio %s)", e.cur.PID(), *audio))
	phase := "running"
	if e.mode == "fallback" {
		phase = "fallback"
	}
	e.state(phase, 0, 0, "")
	return true
}

func (e *Engine) waitCameraRelay(ctx context.Context, ticks int) bool {
	if !e.Facts().CameraRelay {
		return true
	}
	if !e.Health.CameraHost() {
		return false
	}
	for i := 0; i < ticks && ctx.Err() == nil; i++ {
		if e.Health.CameraRelay() {
			return true
		}
		sleep(ctx, e.Timing.Tick)
	}
	return false
}

// monitor watches the running encoder until it exits or must be stopped.
// It returns true when it already dealt with the exit (operator stop, audio
// change), so the caller must not treat it as a failure.
func (e *Engine) monitor(ctx context.Context, started time.Time, audio string) bool {
	loops := 0
	relayLost := 0
	lastFrame := ""
	lastFrameAt := time.Now()
	for alive(e.cur) {
		if !sleep(ctx, e.Timing.Tick) {
			return true
		}
		if !alive(e.cur) {
			return false
		}
		loops++
		uptime := time.Since(started)
		// 1. Frozen encoder (both modes): FFmpeg reports progress about twice
		// a second. No report for FrozenAfter means it is wedged.
		if uptime > e.Timing.Warmup {
			pr := e.cur.Progress()
			last := pr.Updated
			if last.IsZero() || last.Before(started) {
				last = started
			}
			if time.Since(last) >= e.Timing.FrozenAfter {
				e.log("[ERROR] FFmpeg FROZEN (no progress for %ds after %ds uptime). Killing...", int(e.Timing.FrozenAfter.Seconds()), int(uptime.Seconds()))
				e.event("encoder_fail", "error", fmt.Sprintf("Encoder frozen (no progress for %ds) - restarting", int(e.Timing.FrozenAfter.Seconds())))
				e.stopCur(3 * time.Second)
				return false
			}
			// With silent or music audio progress keeps coming even when the
			// camera video stalls: the frame counter must advance too.
			if pr.Frame != "" && pr.Frame == lastFrame {
				if time.Since(lastFrameAt) >= e.Timing.VideoFrozen {
					e.log("[ERROR] Video FROZEN at frame %s for %ds (audio still flowing). Killing...", pr.Frame, int(e.Timing.VideoFrozen.Seconds()))
					e.event("encoder_fail", "error", fmt.Sprintf("Video frozen at frame %s while audio kept flowing - restarting", pr.Frame))
					e.stopCur(3 * time.Second)
					return false
				}
			} else {
				lastFrame, lastFrameAt = pr.Frame, time.Now()
			}
		} else {
			lastFrame, lastFrameAt = "", time.Now()
		}

		// 1b. Operator stop: the main loop stops the encoder.
		if e.paused() {
			return true
		}

		// 2. Audio mode changed in the WebUI
		if e.mode == "normal" {
			if na := readTrim(e.Files.AudioMode(), pipeline.AudioMuted); na != audio {
				e.log("Audio Change")
				e.event("audio", "info", fmt.Sprintf("Audio mode changed: %s -> %s", audio, na))
				// Confirm the old encoder is dead before respawning: two
				// encoders on one stream key glitch the ingest.
				e.stopCur(10 * time.Second)
				e.noteExit()
				e.cur = nil
				return true
			}
		}

		// 3. Camera health every 3 ticks
		if loops%3 == 0 && !e.sceneOnAir() {
			if e.mode == "normal" && e.Cfg.FallbackEnabled {
				if !e.Health.CameraHost() {
					e.log("[Fallback] RTSP Ping Failed - Killing PID %d...", e.cur.PID())
					e.event("camera_down", "error", "Camera stopped responding - switching to BRB screen")
					e.stopCur(3 * time.Second)
					return false
				}
				// Host answers but its stream is gone: the relay knows at once,
				// long before the video-freeze check.
				if !e.Health.CameraRelay() {
					relayLost++
					if relayLost >= 2 {
						e.log("[Fallback] Camera stream lost (host reachable, no stream) - Killing PID %d...", e.cur.PID())
						e.event("camera_down", "error", "Camera stream lost - switching to BRB screen")
						e.stopCur(3 * time.Second)
						return false
					}
				} else {
					relayLost = 0
				}
			}
			if e.mode == "fallback" && e.cameraReady() {
				e.log("[Fallback] RTSP Recovered! Killing BRB Stream (PID %d) to switch...", e.cur.PID())
				e.event("camera_up", "success", "Camera came back - leaving BRB screen")
				e.stopCur(5 * time.Second)
				return false
			}
		}
		if loops%10 == 0 && e.mode == "normal" {
			e.log("[Heartbeat] Monitoring Stream... PID:%d Uptime:%ds", e.cur.PID(), int(uptime.Seconds()))
		}
	}
	return false
}

// afterExit decides what to do once the encoder has gone.
func (e *Engine) afterExit(ctx context.Context, started time.Time) {
	code := "n/a"
	if e.cur != nil {
		code = fmt.Sprint(e.cur.ExitCode())
	}
	e.noteExit()
	switch {
	case e.mode == "normal" && exists(e.Files.RestartHold()):
		// Intentional restart (watchdog or WebUI): skip the BRB detour.
		e.log("FFmpeg stopped for a managed restart (Code %s). Respawning...", code)
		e.state("retry_wait", 0, e.Files.holdUntil(), "Managed restart")
	case e.mode == "normal" && e.Cfg.FallbackEnabled:
		if e.cameraReady() {
			// Camera is fine: the failure is output-side. The BRB pushes to
			// the same output and would fail identically, so retry normal
			// mode with a growing delay instead of flapping.
			if time.Since(started) >= 60*e.Timing.BackoffUnit {
				e.outputFails = 0
			}
			e.outputFails++
			delay := min(e.outputFails*5, 60)
			lastErr := lastFFmpegError(e.Files.FFmpegLog())
			e.log("[Fallback] Stream died (Code %s) but camera is reachable - output-side failure. Retrying normal mode in %ds...", code, delay)
			msg := fmt.Sprintf("Encoder exited after %ds with the camera reachable (attempt %d); retrying in %ds", int(time.Since(started).Seconds()), e.outputFails, delay)
			if lastErr != "" {
				e.log("[Fallback] Last FFmpeg output: %s", lastErr)
				msg += " - " + lastErr
			}
			e.event("encoder_retry", "warn", msg)
			e.state("retry_wait", e.outputFails, time.Now().Unix()+int64(delay), lastErr)
			if !e.waitOrNudge(ctx, time.Duration(delay)*e.Timing.BackoffUnit) {
				e.outputFails = 0
			}
		} else {
			e.log("[Fallback] Stream died (Code %s). Switching...", code)
			e.event("fallback_enter", "warn", "Encoder died and camera is unreachable - BRB screen live")
			e.mode = "fallback"
			e.setStreamMode("fallback")
		}
	case e.mode == "fallback":
		if e.cameraReady() {
			e.log("[Fallback] Ready. Switching to Normal...")
			e.event("fallback_exit", "success", "Returning to the camera feed")
			e.mode = "normal"
			e.setStreamMode("normal")
		} else {
			sleep(ctx, e.Timing.Tick)
		}
	default:
		sleep(ctx, 2*e.Timing.Tick)
	}
	e.cur = nil
}
