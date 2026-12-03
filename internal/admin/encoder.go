package admin

import (
	"fmt"
	"mime"
	"net/http"
	"os"
	"strings"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
	"github.com/McGeaverBeaver/VantageCamLive/internal/settings"
	"github.com/McGeaverBeaver/VantageCamLive/internal/setup"
)

// The encoder choice in Settings: which video encoder the broadcast uses.
//
//	GET  /api/encoder       the choice, what is in use, and the options
//	POST /api/encoder       {"choice": "auto" | "amf" | "x264" | ...} - saves
//	                        it and restarts the stream on the new encoder
//	POST /api/encoder/test  test-encodes on every encoder this computer could
//	                        have and reports which ones work
//
// The choice is ENCODER_PRIORITY in settings.env, the same variable the setup
// wizard and a Docker template set.

// encoderChoiceOf turns the two variables into one choice: "auto", one
// backend, or a custom order such as "nvenc,qsv".
func encoderChoiceOf(priority string, hardware bool) string {
	if !hardware {
		return string(pipeline.X264)
	}
	p := strings.ToLower(strings.TrimSpace(priority))
	if p == "" || p == "auto" {
		return "auto"
	}
	var hw []string
	for _, b := range pipeline.ParsePriority(p, pipeline.CurrentOS) {
		if b.IsHardware() {
			hw = append(hw, string(b))
		}
	}
	if len(hw) == 0 {
		return string(pipeline.X264)
	}
	return strings.Join(hw, ",")
}

func (s *Server) getenv(k string) string {
	if s.Cfg.Getenv != nil {
		return s.Cfg.Getenv(k)
	}
	return os.Getenv(k)
}

// encoderChoice is the choice in force (the saved one until it is changed).
func (s *Server) encoderChoice() string {
	s.encMu.Lock()
	defer s.encMu.Unlock()
	if s.encChoice == "" {
		hardware := !strings.EqualFold(strings.TrimSpace(s.getenv("HARDWARE_ACCEL")), "false")
		s.encChoice = encoderChoiceOf(s.getenv("ENCODER_PRIORITY"), hardware)
	}
	return s.encChoice
}

func orderLabel(choice string) string {
	var names []string
	for _, b := range pipeline.ParsePriority(choice, pipeline.CurrentOS) {
		names = append(names, b.Label())
	}
	return strings.Join(names, ", then ")
}

func encoderOptions(current string) []obj {
	opts := []obj{{"id": "auto", "label": "Automatic (recommended)",
		"detail": "Uses the first one that works: " + orderLabel("auto") + "."}}
	known := map[string]bool{"auto": true}
	for _, b := range pipeline.DefaultPriority(pipeline.CurrentOS) {
		o := obj{"id": string(b), "label": b.Label()}
		if b.IsHardware() {
			o["detail"] = "Falls back to the CPU if it stops working."
		} else {
			o["detail"] = "Works on every computer; uses more processor."
		}
		opts = append(opts, o)
		known[string(b)] = true
	}
	if !known[current] {
		opts = append(opts, obj{"id": current, "label": "Custom order: " + orderLabel(current),
			"detail": "Set in settings.env or by the setup wizard."})
	}
	return opts
}

// encoderLock names the variable that the real environment sets and that
// would undo a saved choice at the next start ("" when nothing does).
func encoderLock(choice string) string {
	if settings.FromEnvironment("ENCODER_PRIORITY") {
		return "ENCODER_PRIORITY"
	}
	if choice != string(pipeline.X264) && settings.FromEnvironment("HARDWARE_ACCEL") &&
		strings.EqualFold(strings.TrimSpace(os.Getenv("HARDWARE_ACCEL")), "false") {
		return "HARDWARE_ACCEL"
	}
	return ""
}

func (s *Server) encoderView() obj {
	choice := s.encoderChoice()
	inUse := readText(s.p("encoder_mode"), "")
	if inUse == "software" {
		inUse = string(pipeline.X264)
	}
	v := obj{"ok": true, "choice": choice, "options": encoderOptions(choice), "in_use": inUse, "in_use_label": ""}
	if inUse != "" {
		v["in_use_label"] = pipeline.Backend(inUse).Label()
	}
	// A chosen graphics card that failed its test leaves the CPU encoding.
	first := pipeline.ParsePriority(choice, pipeline.CurrentOS)[0]
	v["fell_back"] = choice != "auto" && inUse != "" && first.IsHardware() && inUse == string(pipeline.X264)
	if k := encoderLock(choice); k != "" {
		v["locked_by"] = k
	}
	return v
}

func (s *Server) handleEncoderPost(w http.ResponseWriter, r *http.Request) {
	// JSON only, like /api/secrets: a cross-site form cannot send it.
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if strings.ToLower(ct) != "application/json" {
		sendJSON(w, obj{"ok": false, "message": "send application/json"}, 415)
		return
	}
	req, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	choice := strings.ToLower(strings.TrimSpace(str(req["choice"])))
	if !wizardSettings["ENCODER_PRIORITY"].MatchString(choice) {
		sendJSON(w, obj{"ok": false, "message": "unknown encoder choice"}, 400)
		return
	}
	choice = encoderChoiceOf(choice, true) // drops encoders this system cannot have
	label := "Automatic"
	if choice != "auto" {
		label = orderLabel(choice)
		if first := pipeline.ParsePriority(choice, pipeline.CurrentOS)[0]; !strings.Contains(choice, ",") {
			label = first.Label()
		}
	}

	// HARDWARE_ACCEL=false in the file would override any choice but the CPU.
	changes := map[string]string{"ENCODER_PRIORITY": choice}
	if strings.EqualFold(settings.Read(s.Dir)["HARDWARE_ACCEL"], "false") {
		changes["HARDWARE_ACCEL"] = ""
	}
	if err := settings.Remember(s.Dir, changes); err != nil {
		sendJSON(w, obj{"ok": false, "message": fmt.Sprintf("could not save: %v", err)}, 500)
		return
	}
	s.encMu.Lock()
	s.encChoice = choice
	s.encMu.Unlock()
	s.log("Encoder choice set to " + choice)
	s.record("encoder_choice", "Encoder choice changed to "+label, "info")

	msg := "Saved."
	if s.Engine != nil {
		s.Engine.SetEncoderChoice(choice)
		switch {
		case s.Engine.Paused():
			msg = "Saved - applies when you press Start."
		default:
			if ok, _ := s.Engine.Restart("encoder choice"); ok {
				msg = "Saved - the stream is restarting on " + label + " (a few seconds off air)."
			} else {
				s.Engine.Nudge()
				msg = "Saved - starting the stream on " + label + " now."
			}
		}
	}
	if k := encoderLock(choice); k != "" {
		msg += " This install also sets " + k + " as a system or container variable, which wins at the next start - change it there to keep this choice."
	}
	sendJSON(w, merge(s.encoderView(), obj{"ok": true, "message": msg, "choice": choice}), 200)
}

// runEncoderTest test-encodes on every encoder at the output size.
func (s *Server) runEncoderTest(w http.ResponseWriter, r *http.Request, width, height, fps int) {
	if !encoderTestMu.TryLock() {
		sendJSON(w, obj{"ok": false, "message": "an encoder test is already running"}, 409)
		return
	}
	defer encoderTestMu.Unlock()
	cfg := engine.ConfigFromEnv()
	if width <= 0 {
		width = cfg.YouTubeWidth
	}
	if height <= 0 {
		height = cfg.YouTubeHeight
	}
	if fps <= 0 {
		fps = cfg.VideoFPS
	}
	width, height, fps = max(320, min(3840, width)), max(240, min(2160, height)), max(15, min(60, fps))
	base := pipeline.Settings{VAAPIDevice: cfg.VAAPIDevice, SoftwarePreset: cfg.SoftwarePreset, SoftwareCRF: cfg.SoftwareCRF}
	ctx := r.Context()
	gpus := setup.GPUs(ctx)
	results := setup.TestEncoders(ctx, cfg.FFmpeg, base, width, height, fps)
	sendJSON(w, obj{"ok": true, "gpus": orEmptyList(gpus), "results": results,
		"recommended": setup.Recommend(results), "width": width, "height": height, "fps": fps}, 200)
}
