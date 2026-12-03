package admin

import (
	"os"
	"strings"
	"testing"

	"github.com/McGeaverBeaver/VantageCamLive/internal/settings"
)

const jsonCT = "application/json"

func TestEncoderChoice(t *testing.T) {
	_ = os.Unsetenv("ENCODER_PRIORITY")
	t.Cleanup(func() { _ = os.Unsetenv("ENCODER_PRIORITY") })
	s, eng, h := newServer(t, pass)

	if rec, _ := do(t, h, "GET", "/api/encoder", "", false, ""); rec.Code != 401 {
		t.Fatalf("needs the login, got %d", rec.Code)
	}
	rec, m := do(t, h, "GET", "/api/encoder", "", true, "")
	if rec.Code != 200 || m["choice"] != "auto" {
		t.Fatalf("%d %v", rec.Code, m)
	}
	ids := ""
	for _, o := range m["options"].([]any) {
		ids += o.(map[string]any)["id"].(string) + " "
	}
	if !strings.HasPrefix(ids, "auto ") || !strings.Contains(ids, "nvenc ") || !strings.HasSuffix(ids, "x264 ") {
		t.Fatalf("options: %s", ids)
	}

	// A form post (what another site could send) is refused; so is nonsense.
	if rec, _ := do(t, h, "POST", "/api/encoder", "choice=x264", true, "application/x-www-form-urlencoded"); rec.Code != 415 {
		t.Fatalf("form post: %d", rec.Code)
	}
	if rec, _ := do(t, h, "POST", "/api/encoder", `{"choice":"turbo"}`, true, jsonCT); rec.Code != 400 {
		t.Fatalf("bad choice: %d", rec.Code)
	}
	if eng.encoder != "" {
		t.Fatal("a refused request reached the engine")
	}

	// Nothing on air (the encoder keeps failing): save, tell the engine, retry now.
	if err := settings.Update(s.Dir, map[string]string{"HARDWARE_ACCEL": "false", "YOUTUBE_WIDTH": "1920"}); err != nil {
		t.Fatal(err)
	}
	rec, m = do(t, h, "POST", "/api/encoder", `{"choice":"nvenc"}`, true, jsonCT)
	if rec.Code != 200 || m["ok"] != true || m["choice"] != "nvenc" || !strings.Contains(m["message"].(string), "starting the stream on NVIDIA NVENC") {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if eng.encoder != "nvenc" || eng.nudges != 1 {
		t.Fatalf("engine: %q, %d nudges", eng.encoder, eng.nudges)
	}
	saved := settings.Read(s.Dir)
	if saved["ENCODER_PRIORITY"] != "nvenc" || saved["HARDWARE_ACCEL"] != "" || saved["YOUTUBE_WIDTH"] != "1920" {
		t.Fatalf("settings.env: %v", saved)
	}
	if os.Getenv("ENCODER_PRIORITY") != "nvenc" {
		t.Fatal("running process did not get the new value")
	}
	if _, m = do(t, h, "GET", "/api/encoder", "", true, ""); m["choice"] != "nvenc" || m["locked_by"] != nil {
		t.Fatalf("after save: %v", m)
	}

	// On air: the stream restarts on the new encoder.
	eng.pid = 4321
	_, m = do(t, h, "POST", "/api/encoder", `{"choice":"x264"}`, true, jsonCT)
	// (the fake engine also counts the restart that found nothing running)
	if eng.encoder != "x264" || len(eng.restarts) != 2 || eng.restarts[1] != "encoder choice" ||
		!strings.Contains(m["message"].(string), "restarting on CPU (x264)") {
		t.Fatalf("%q %v %v", eng.encoder, eng.restarts, m)
	}

	// Stopped by the operator: saved, nothing restarted.
	eng.paused = true
	_, m = do(t, h, "POST", "/api/encoder", `{"choice":"auto"}`, true, jsonCT)
	if eng.encoder != "auto" || len(eng.restarts) != 2 || !strings.Contains(m["message"].(string), "press Start") {
		t.Fatalf("%q %v %v", eng.encoder, eng.restarts, m)
	}
	if settings.Read(s.Dir)["ENCODER_PRIORITY"] != "auto" {
		t.Fatal("auto not saved")
	}
}

func TestEncoderChoiceOf(t *testing.T) {
	for _, c := range []struct {
		prio string
		hw   bool
		want string
	}{
		{"", true, "auto"}, {"auto", true, "auto"}, {"nvenc", false, "x264"}, {"x264", true, "x264"},
		{"nvenc,x264", true, "nvenc"}, {"cpu", true, "x264"}, {"bogus", true, "x264"},
	} {
		if got := encoderChoiceOf(c.prio, c.hw); got != c.want {
			t.Errorf("encoderChoiceOf(%q, %v) = %q, want %q", c.prio, c.hw, got, c.want)
		}
	}
}
