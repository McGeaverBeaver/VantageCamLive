package engine

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
)

// Run is the whole broadcast: boot, then supervise until ctx ends.
func (e *Engine) Run(ctx context.Context) error {
	if e.Timing == (Timing{}) {
		e.Timing = DefaultTiming()
	}
	if err := os.MkdirAll(e.Files.Dir, 0o755); err != nil {
		return err
	}
	// Leaked credentials from older versions go away
	for _, n := range []string{"ffmpeg.log", "watchdog.log", "events.jsonl", "supervisor_state.json", "watchdog_state.json", "ffmpeg_progress.txt"} {
		if redact.ScrubFile(filepath.Join(e.Files.Dir, n), 50<<20) {
			e.log("[Secrets] Removed credentials from %s", n)
		}
	}
	_ = os.MkdirAll(e.Relays.Opt.RuntimeDir, 0o700)
	// Rotate the relay token every start
	e.Relays.ResetToken()
	e.refreshFacts()
	f := e.Facts()
	if !f.RTSPConfigured {
		e.log("[init] WARNING: no camera configured (RTSP_SOURCE / secret rtsp_source).")
	}
	leg := filepath.Join(e.Relays.Opt.RuntimeDir, "youtube_leg")
	if f.HasYouTubeKey {
		_ = os.WriteFile(leg, nil, 0o644)
	} else {
		_ = os.Remove(leg)
	}
	for _, p := range []string{e.Files.RestartHold(), e.Files.PID(), e.Files.RetryNow()} {
		_ = os.Remove(p)
	}
	e.mode = "normal"
	e.state("starting", 0, 0, "Starting up")
	_ = os.WriteFile(e.Files.Progress(), nil, 0o644)

	e.log("--- 1. Checking Hardware Acceleration ---")
	e.checkFFmpeg(ctx)
	e.SelectEncoder(ctx, 0)

	l := e.Layout.Sync()
	e.log("Overlay layout: %s", layoutSummary(l))
	e.ensureAssets(l)
	if e.Hooks.Background != nil {
		e.Hooks.Background(ctx)
	}

	direct := f.HasYouTubeKey && !e.Cfg.EnableLocal
	e.log("--- Configuring Stream Output ---")
	if direct {
		e.log("Direct-to-YouTube mode enabled")
	} else {
		e.log("MediaMTX mode enabled")
		if e.Cfg.EnableLocal && f.AdminPassIsDefault {
			e.log("WARNING: ADMIN_PASS is a shipped default - the exposed RTSP output is protected by well-known credentials. Change it!")
		}
	}
	go e.superviseMediaMTX(ctx)
	e.log("Camera input: %s (relay: %t, camera host %s:%d)", f.CameraInputURL, f.CameraRelay, f.RTSPHost, f.RTSPPort)
	sleep(ctx, 2*e.Timing.Tick)

	e.log("--- Starting Main Stream (Encoder: %s, Direct YouTube: %t) ---", e.backend().Label(), direct)
	e.event("boot", "info", fmt.Sprintf("Started (encoder: %s, direct: %t)", e.backend().Label(), direct))
	if f.HasYouTubeKey {
		go e.bitrateMonitor(ctx)
	}
	if direct {
		e.log("--- Direct YouTube Mode: Single FFmpeg pipeline ---")
		e.RunDirect(ctx)
	} else {
		e.RunLocal(ctx)
	}
	if e.Relay != nil {
		e.Relay.Close()
	}
	return nil
}

// ensureAssets creates the overlay images and playlists FFmpeg reads, so a
// fresh install starts with transparent overlays instead of failing.
func (e *Engine) ensureAssets(l layout.Layout) {
	for _, slot := range []string{"topleft", "topright"} {
		for _, m := range []string{"DAY", "NIGHT"} {
			_ = os.MkdirAll(filepath.Join(e.Files.Dir, "ads", slot, m), 0o755)
		}
	}
	if !exists(e.Files.WeatherPNG()) {
		_ = BlankPNG(e.Files.WeatherPNG(), 900, 500)
	}
	_ = writeAtomic(e.Files.WeatherList(), []byte(StillPlaylist(e.Files.WeatherPNG())))
	tl, tr := l["tl"], l["tr"]
	_ = BlankPNG(e.Files.AdPNGTL(), tl.W, tl.H)
	_ = writeAtomic(e.Files.AdListTL(), []byte(StillPlaylist(e.Files.AdPNGTL())))
	_ = BlankPNG(e.Files.AdPNGTR(), tr.W, tr.H)
	_ = writeAtomic(e.Files.AdListTR(), []byte(StillPlaylist(e.Files.AdPNGTR())))
	if e.Cfg.FallbackEnabled {
		e.log("--- Generating Fallback Screen ---")
		if e.Hooks.EnsureFallback != nil {
			if err := e.Hooks.EnsureFallback(e.Files.Fallback(), e.Cfg.YouTubeWidth, e.Cfg.YouTubeHeight); err != nil {
				e.log("[Scenes] Could not draw the BRB card (%v)", err)
			}
		}
		if !exists(e.Files.Fallback()) {
			_ = DarkPNG(e.Files.Fallback(), e.Cfg.YouTubeWidth, e.Cfg.YouTubeHeight)
		}
	}
	// Always reset at boot: a stale "fallback" would make the watchdog skip
	// every recovery.
	e.setStreamMode("normal")
	if !exists(e.Files.AudioMode()) {
		_ = os.WriteFile(e.Files.AudioMode(), []byte("muted\n"), 0o644)
	}
}

// superviseMediaMTX keeps the camera relay running: a crash must not leave
// the encoder blind.
func (e *Engine) superviseMediaMTX(ctx context.Context) {
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, e.Cfg.MediaMTX, e.Relays.MediaMTXConf())
		hideWindow(cmd)
		out, err := cmd.StdoutPipe()
		if err == nil {
			cmd.Stderr = cmd.Stdout
			err = cmd.Start()
		}
		if err != nil {
			e.log("[MediaMTX] could not start (%v) - retrying in 3s", err)
		} else {
			sc := bufio.NewScanner(out)
			for sc.Scan() {
				if line := strings.TrimSpace(sc.Text()); line != "" {
					e.log("[MediaMTX] %s", line)
				}
			}
			_ = cmd.Wait()
			if ctx.Err() != nil {
				return
			}
			e.log("[MediaMTX] exited - restarting in 3s")
		}
		sleep(ctx, 3*e.Timing.Tick)
	}
}

// bitrateMonitor logs what actually goes to YouTube every 30 s and warns
// when it stays under 40%% of the target for 5 minutes on the camera.
func (e *Engine) bitrateMonitor(ctx context.Context) {
	target := e.Cfg.YouTubeBitrateK
	var prev int64 = -1
	var lowSince time.Time
	warned := false
	for sleep(ctx, 30*e.Timing.Tick) {
		// Read from the progress mirror, as the WebUI does: total_size is
		// cumulative, so its change over 30 s is what is going out now.
		size := lastTotalSize(e.Files.Progress())
		if size <= 0 || prev < 0 || size < prev {
			prev = size
			continue
		}
		br := int((size - prev) * 8 / 1000 / 30)
		prev = size
		if readTrim(e.Files.StreamMode(), "") != "normal" {
			lowSince, warned = time.Time{}, false
			continue
		}
		e.log("[Bitrate] output %d kbps (target %d kbps)", br, target)
		if br < target*40/100 {
			if lowSince.IsZero() {
				lowSince = time.Now()
			}
			if !warned && time.Since(lowSince) >= 300*e.Timing.Tick {
				e.log("[Bitrate] WARNING: output under 40%% of %d kbps for 5 minutes (now %d kbps)", target, br)
				e.event("bitrate_low", "warn", fmt.Sprintf("Output bitrate %d kbps, under 40%% of %d kbps for 5 minutes", br, target))
				warned = true
			}
		} else {
			lowSince, warned = time.Time{}, false
		}
	}
}

// RunLocal is MediaMTX mode (ENABLE_LOCAL_STREAM, or no stream key): a
// compositor publishes camera plus overlays to the local RTSP server, and a
// restreamer (when there is a key) sends that to YouTube.
func (e *Engine) RunLocal(ctx context.Context) {
	if e.Facts().HasYouTubeKey {
		go e.runRestreamer(ctx)
	}
	for ctx.Err() == nil {
		e.applyEncoderChoice(ctx)
		e.refreshFacts()
		e.waitCameraRelay(ctx, e.Timing.RelayWait)
		e.decideComposite(ctx)
		ovs, l := e.overlays()
		e.log("Overlay layout: %s", layoutSummary(l))
		e.log("Pipeline: %s", e.describeComposite())
		j := pipeline.Job{Settings: e.settings(), Camera: e.Facts().CameraInputURL, Overlays: ovs}
		runner := e.Runner
		if er, ok := runner.(*ExecRunner); ok {
			// The progress file belongs to the YouTube leg in this mode
			cp := *er
			cp.ProgressFile, cp.LogFile = "", ""
			runner = &cp
		}
		p, err := runner.Start(pipeline.CompositorArgs(j, e.Facts().LocalOutputURL))
		start := time.Now()
		if err == nil {
			_ = os.WriteFile(e.Files.CompositorPID(), []byte(fmt.Sprintf("%d\n", p.PID())), 0o644)
			e.comp.Store(&published{p: p, started: time.Now()})
			select {
			case <-p.Done():
			case <-ctx.Done():
				p.Stop(10 * time.Second)
			}
			_ = os.Remove(e.Files.CompositorPID())
		} else {
			e.log("Could not run FFmpeg (%v)", err)
		}
		if ctx.Err() != nil {
			return
		}
		// Died within seconds on a GPU pipeline while the camera is up: step
		// down a pipeline (if the re-probe agrees) rather than crash-looping.
		if time.Since(start) < 10*e.Timing.Tick {
			e.compositeStepDown(ctx)
		}
		e.log("FFmpeg exited, restarting in 5 seconds...")
		sleep(ctx, 5*e.Timing.Tick)
	}
}

func (e *Engine) runRestreamer(ctx context.Context) {
	sleep(ctx, 10*e.Timing.Tick)
	hwDecodeFailed := false
	for ctx.Err() == nil {
		if e.paused() {
			sleep(ctx, e.Timing.PauseTick)
			continue
		}
		e.honorRestartHold(ctx)
		e.applyEncoderChoice(ctx)
		hwDecode := !hwDecodeFailed && e.Cfg.HWDecode != "false" && e.backend().IsHardware()
		e.refreshFacts()
		trimLog(e.Files.FFmpegLog())
		audio := e.audioMode()
		j := pipeline.Job{Settings: e.settings(), Audio: audio, Music: e.Files.MusicPlaylist(), Output: e.output}
		p, err := e.Runner.Start(pipeline.RestreamerArgs(j, e.Facts().LocalOutputURL, hwDecode))
		if err != nil {
			e.log("[Restreamer] could not run FFmpeg (%v)", err)
			sleep(ctx, 3*e.Timing.Tick)
			continue
		}
		e.cur = p
		start := time.Now()
		e.writePID(p)
		e.log("[Restreamer] YouTube leg started (PID: %d, audio: %s)", p.PID(), audio)
	watch:
		for {
			select {
			case <-p.Done():
				break watch
			case <-ctx.Done():
				p.Stop(10 * time.Second)
				return
			case <-time.After(2 * e.Timing.Tick):
			}
			if e.paused() {
				e.log("[Control] Broadcast stopped by operator - terminating YouTube leg")
				p.Stop(10 * time.Second)
				break
			}
			if na := readTrim(e.Files.AudioMode(), pipeline.AudioMuted); na != audio {
				e.log("[Restreamer] Audio change (%s -> %s). Restarting YouTube leg...", audio, na)
				p.Stop(10 * time.Second)
				break
			}
		}
		<-p.Done()
		if hwDecode && time.Since(start) < 10*e.Timing.Tick && !e.paused() && e.backend() == pipeline.VAAPI {
			s := e.settings()
			s.Composite = pipeline.CompositeHWDec
			if _, err := e.runProbe(ctx, pipeline.RestreamerArgs(pipeline.Job{Settings: s, Output: pipeline.Output{Format: "null", Target: "-"}}, e.Facts().LocalOutputURL, true), 30*time.Second); err != nil {
				e.log("[Restreamer] Leg died at once with GPU decode - decoding on the CPU from now on")
				hwDecodeFailed = true
			}
		}
		sleep(ctx, 3*e.Timing.Tick)
	}
}

func lastTotalSize(path string) int64 {
	lines := lastLogLines(path, 40)
	for i := len(lines) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(lines[i], "total_size="); ok {
			var n int64
			if _, err := fmt.Sscan(strings.TrimSpace(v), &n); err == nil {
				return n
			}
			return -1
		}
	}
	return -1
}
