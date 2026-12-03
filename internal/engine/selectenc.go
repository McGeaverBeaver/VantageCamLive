package engine

import (
	"context"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

func (e *Engine) runProbe(ctx context.Context, args []string, timeout time.Duration) (string, error) {
	if e.Probe != nil {
		return e.Probe(ctx, args)
	}
	return RunCapture(ctx, timeout, e.Cfg.FFmpeg, args...)
}

// checkFFmpeg finds out, once per start, which options this FFmpeg takes.
// FFmpeg versions differ (the Docker image, a Windows install and a
// Raspberry Pi all carry different ones), and a refused option stops the
// encoder from starting at all.
func (e *Engine) checkFFmpeg(ctx context.Context) {
	out, err := e.runProbe(ctx, pipeline.InputQueueProbeArgs(), 20*time.Second)
	rejected := pipeline.InputQueueRejected(out)
	if err != nil && !rejected {
		rejected = pipeline.InputQueueRejected(err.Error())
	}
	pipeline.SetInputQueue(!rejected)
	if rejected {
		e.log("[FFmpeg] this FFmpeg has no input queue option - leaving it out")
	}
}

// encoderWorks test-encodes one second on a backend.
func (e *Engine) encoderWorks(ctx context.Context, b pipeline.Backend) bool {
	s := e.settings()
	s.Backend = b
	_, err := e.runProbe(ctx, pipeline.EncoderTestArgs(s), 30*time.Second)
	return err == nil
}

// SelectEncoder picks the first working backend from index from on, in the
// configured priority order. It reports whether one other than the CPU
// fallback was found.
func (e *Engine) SelectEncoder(ctx context.Context, from int) {
	e.encMu.Lock()
	if e.backends == nil {
		e.backends = e.Cfg.Priority()
	}
	backends := e.backends
	e.encMu.Unlock()
	idx := len(backends) // nothing found: backend() is x264
	for i := from; i < len(backends); i++ {
		b := backends[i]
		if b == pipeline.X264 || e.encoderWorks(ctx, b) {
			idx = i
			break
		}
		e.log("[Encoder] %s is not available on this machine - trying the next one", b.Label())
	}
	e.encMu.Lock()
	e.backendIdx = idx
	e.encMu.Unlock()
	b := e.backend()
	if b == pipeline.VAAPI {
		_, err := e.runProbe(ctx, pipeline.VAAPIQVBRTestArgs(e.settings()), 30*time.Second)
		e.vaapiQVBR = err == nil
		if e.vaapiQVBR {
			e.log("[Encoder] h264_vaapi QVBR q=%d, cap %dk", e.Cfg.YouTubeQuality, e.Cfg.YouTubeBitrateK)
		} else {
			e.log("[Encoder] driver rejected QVBR - h264_vaapi VBR %dk, cap %dk", e.Cfg.YouTubeBitrateK*83/100, e.Cfg.YouTubeBitrateK)
		}
	}
	if b.IsHardware() {
		e.log("%s hardware encoding enabled", b.Label())
	} else {
		e.log("Software encoding mode")
	}
	e.composite, e.compositeDecided, e.ceiling = pipeline.CompositeCPU, false, pipeline.CompositeGPU
	e.writeEncoderMode()
}

// SetEncoderChoice asks for another encoder order ("auto", "amf", "x264",
// "nvenc,qsv" ...) from the next launch on. The caller then restarts the
// broadcast (Restart, or Nudge when nothing is running) to make that now.
func (e *Engine) SetEncoderChoice(priority string) {
	p := priority
	e.pendingEnc.Store(&p)
}

// applyEncoderChoice takes up a choice made in Settings. It runs before
// every launch.
func (e *Engine) applyEncoderChoice(ctx context.Context) {
	p := e.pendingEnc.Swap(nil)
	if p == nil {
		return
	}
	e.encMu.Lock()
	e.Cfg.EncoderPriority, e.Cfg.HardwareAccel = *p, true
	e.backends = nil
	e.encMu.Unlock()
	e.log("[Encoder] Encoder choice changed in Settings: %s", *p)
	e.SelectEncoder(ctx, 0)
}

// nextBackend moves to the next backend in the priority list (used when the
// current one stops working). It returns false when there is none left.
func (e *Engine) nextBackend(ctx context.Context) bool {
	if e.backend() == pipeline.X264 {
		return false
	}
	from := e.backend()
	e.encMu.RLock()
	next := e.backendIdx + 1
	e.encMu.RUnlock()
	e.SelectEncoder(ctx, next)
	e.log("[Encoder] %s stopped working - now encoding with %s", from.Label(), e.backend().Label())
	e.event("gpu_step_down", "warn", from.Label()+" stopped working - now encoding with "+e.backend().Label())
	return true
}

func gpuModes(b pipeline.Backend) []pipeline.Composite {
	switch b {
	case pipeline.VAAPI:
		return []pipeline.Composite{pipeline.CompositeGPU, pipeline.CompositeHWDec}
	case pipeline.NVENC, pipeline.QSV, pipeline.AMF:
		return []pipeline.Composite{pipeline.CompositeHWDec}
	}
	return nil
}

func (e *Engine) modeAllowed(m pipeline.Composite) bool {
	switch m {
	case pipeline.CompositeGPU:
		return e.Cfg.GPUOverlays != "false" && e.ceiling == pipeline.CompositeGPU
	case pipeline.CompositeHWDec:
		return e.ceiling != pipeline.CompositeCPU
	}
	return true
}

// probeMode runs the exact chain a mode would use against the camera.
func (e *Engine) probeMode(ctx context.Context, m pipeline.Composite) bool {
	if m == pipeline.CompositeCPU {
		return true
	}
	if m == pipeline.CompositeGPU && e.camW <= 0 {
		return false
	}
	s := e.settings()
	s.Composite = m
	j := pipeline.Job{Settings: s, Camera: e.Facts().CameraInputURL}
	if m == pipeline.CompositeGPU {
		j.Overlays, _ = e.overlays()
	}
	out, err := e.runProbe(ctx, pipeline.ProbeArgs(j), 30*time.Second)
	if err != nil {
		n := 0
		lines := strings.Split(out, "\n")
		for i := len(lines) - 1; i >= 0 && n < 3; i-- {
			l := strings.ToLower(lines[i])
			if strings.Contains(l, "error") || strings.Contains(l, "fail") || strings.Contains(l, "invalid") || strings.Contains(l, "not support") {
				e.log("[GPU]   %s", lines[i])
				n++
			}
		}
		return false
	}
	if !pipeline.ProbeHasFrameRate(out) {
		e.log("[GPU]   encoder would not know the frame rate on this pipeline")
		return false
	}
	return true
}

// decideComposite picks the best camera pipeline once (after a real probe
// against the camera). A GPU that cannot do a stage fails the probe here and
// the broadcast starts on the next mode down instead of failing on air.
func (e *Engine) decideComposite(ctx context.Context) {
	if e.compositeDecided {
		return
	}
	b := e.backend()
	if !b.IsHardware() || e.Cfg.HWDecode == "false" {
		e.composite, e.compositeDecided = pipeline.CompositeCPU, true
		return
	}
	// Camera not up yet: start on GPU decode optimistically (needs no camera
	// size); the startup failure path steps down if it does not work out.
	if !e.Health.CameraRelay() {
		if e.modeAllowed(pipeline.CompositeHWDec) {
			e.composite = pipeline.CompositeHWDec
		} else {
			e.composite = pipeline.CompositeCPU
		}
		return
	}
	e.camW, e.camH = e.Health.CameraSize()
	if e.camW == 0 {
		e.log("[GPU] Could not read the camera resolution - GPU overlays skipped this time")
	}
	for _, m := range gpuModes(b) {
		if !e.modeAllowed(m) {
			continue
		}
		if e.probeMode(ctx, m) {
			e.composite, e.compositeDecided = m, true
			e.log("[GPU] %s (camera %dx%d)", e.describeComposite(), e.camW, e.camH)
			return
		}
		e.log("[GPU] '%s' pipeline failed its probe - trying the next one down", m)
	}
	e.composite, e.compositeDecided = pipeline.CompositeCPU, true
	e.log("[GPU] %s could not decode the camera - decoding on the CPU instead (encode stays on the GPU)", b.Label())
}

func (e *Engine) cameraReady() bool { return e.Health.CameraHost() && e.Health.CameraRelay() }

// compositeStepDown: the encoder would not start while the camera is up.
// Re-probe the current mode so an unrelated failure (rejected key, bad
// overlay) never costs the GPU path; only a failing probe steps down one
// mode, for the rest of this run. Reports whether it stepped down.
func (e *Engine) compositeStepDown(ctx context.Context) bool {
	if e.composite == pipeline.CompositeCPU || !e.cameraReady() {
		return false
	}
	if w, h := e.Health.CameraSize(); w > 0 {
		e.camW, e.camH = w, h
	}
	if e.probeMode(ctx, e.composite) {
		return false
	}
	from := e.composite
	if from == pipeline.CompositeGPU {
		e.ceiling = pipeline.CompositeHWDec
	} else {
		e.ceiling = pipeline.CompositeCPU
	}
	e.compositeDecided = false
	e.decideComposite(ctx)
	e.log("[GPU] Encoder would not start on the '%s' pipeline - now: %s", from, e.describeComposite())
	e.event("gpu_step_down", "warn", "GPU '"+string(from)+"' pipeline failed - now: "+e.describeComposite())
	return true
}
