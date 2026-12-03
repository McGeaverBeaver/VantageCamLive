package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

func TestToKbps(t *testing.T) {
	for in, want := range map[string]int{"14500k": 14500, "14M": 14000, "14500000": 14500, "4.5m": 4500, "x": 0, "": 0} {
		if got := ToKbps(in); got != want {
			t.Fatalf("%q: %d", in, got)
		}
	}
}

func TestParseIngest(t *testing.T) {
	cases := map[string][3]any{
		"rtmp://a.rtmp.youtube.com/live2":       {"rtmp", "a.rtmp.youtube.com", 1935},
		"rtmps://a.rtmps.youtube.com:443/live2": {"rtmps", "a.rtmps.youtube.com", 443},
		"rtmps://a.rtmps.youtube.com/live2":     {"rtmps", "a.rtmps.youtube.com", 443},
		"rtmp://h:abc/x":                        {"rtmp", "h", 1935},
	}
	for in, want := range cases {
		s, h, p := ParseIngest(in)
		if s != want[0] || h != want[1] || p != want[2] {
			t.Fatal(in, s, h, p)
		}
	}
}

func TestPlaylists(t *testing.T) {
	p := filepath.Join("data dir", "it's.png")
	q := "'" + strings.ReplaceAll(filepath.ToSlash(p), "'", `'\''`) + "'"
	if got := StillPlaylist(p); got != "file "+q+"\nduration 10\nfile "+q+"\n" || strings.Contains(got, `\\`) {
		t.Fatal(got)
	}
	if n := strings.Count(FlashPlaylist("a.png", "b.png", "0.7", "0.3"), "file "); n != 9 {
		t.Fatal(n)
	}
}

func TestMusicPlaylist(t *testing.T) {
	d := t.TempDir()
	for _, n := range []string{"b.mp3", "A.MP3", "notes.txt", "Don't Stop.mp3"} {
		_ = os.WriteFile(filepath.Join(d, n), []byte("x"), 0o644)
	}
	out := filepath.Join(d, "list.txt")
	n, err := MusicPlaylist(d, out)
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	b, _ := os.ReadFile(out)
	if !strings.Contains(string(b), `Don'\''t Stop.mp3'`) || strings.Contains(string(b), "notes") {
		t.Fatal(string(b))
	}
	if n, _ := MusicPlaylist(t.TempDir(), out); n != 0 {
		t.Fatal(n)
	}
}

func TestStateAndLastError(t *testing.T) {
	f := Files{Dir: t.TempDir()}
	f.WriteState(SupervisorState{Phase: "retry_wait", Attempt: 2, Reason: `bad "key" <x>`, Mode: "normal"})
	b, _ := os.ReadFile(f.SupervisorState())
	if !strings.Contains(string(b), `"reason":"bad \"key\" <x>"`) || !strings.Contains(string(b), `"phase":"retry_wait"`) {
		t.Fatal(string(b))
	}
	_ = os.WriteFile(f.FFmpegLog(), []byte("one\n\n"+strings.Repeat("y", 300)+"\n\n"), 0o644)
	if got := lastFFmpegError(f.FFmpegLog()); len(got) != 220 {
		t.Fatal(len(got))
	}
}

// A fake FFmpeg where only the listed encoders work.
func fakeProbe(working ...string) func(context.Context, []string) (string, error) {
	return func(_ context.Context, args []string) (string, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "-thread_queue_size") {
			return "Option thread_queue_size (set the maximum number of queued packets per stream on the muxer) cannot be applied to input url nullsrc\nError opening input files: Invalid argument", errors.New("exit status 1")
		}
		for _, enc := range working {
			if strings.Contains(line, enc) {
				return "", nil
			}
		}
		if strings.Contains(line, "libx264") {
			return "", nil
		}
		return "encoder not available", errors.New("exit status 1")
	}
}

func TestCheckFFmpegDropsRefusedInputQueue(t *testing.T) {
	defer pipeline.SetInputQueue(true)
	e := &Engine{Files: Files{Dir: t.TempDir()}, Probe: fakeProbe()}
	e.checkFFmpeg(context.Background())
	if got := strings.Join(pipeline.RTSPInput(), " "); strings.Contains(got, "thread_queue_size") {
		t.Fatalf("refused option still passed: %s", got)
	}
	e.Probe = func(context.Context, []string) (string, error) { return "", nil }
	e.checkFFmpeg(context.Background())
	if got := strings.Join(pipeline.RTSPInput(), " "); !strings.Contains(got, "thread_queue_size") {
		t.Fatalf("accepted option dropped: %s", got)
	}
}

// The encoder choice made in Settings is taken up before the next launch.
func TestEncoderChoiceApplies(t *testing.T) {
	ctx := context.Background()
	e := &Engine{Cfg: Config{HardwareAccel: true, EncoderPriority: "auto"}, Files: Files{Dir: t.TempDir()},
		Probe: fakeProbe("h264_nvenc")}
	e.SelectEncoder(ctx, 0)
	if e.backend() != pipeline.NVENC {
		t.Fatalf("auto picked %s", e.backend())
	}
	e.applyEncoderChoice(ctx) // nothing pending: no change
	if e.backend() != pipeline.NVENC {
		t.Fatalf("changed without a request: %s", e.backend())
	}
	e.SetEncoderChoice("x264")
	e.applyEncoderChoice(ctx)
	if e.backend() != pipeline.X264 || readTrim(e.Files.EncoderMode(), "") != "software" {
		t.Fatalf("x264 not applied: %s / %s", e.backend(), readTrim(e.Files.EncoderMode(), ""))
	}
	// A chosen graphics card that does not work leaves the CPU encoding.
	e.Probe = fakeProbe()
	e.SetEncoderChoice("nvenc")
	e.applyEncoderChoice(ctx)
	if e.backend() != pipeline.X264 {
		t.Fatalf("broken nvenc should fall back, got %s", e.backend())
	}
	e.Probe = fakeProbe("h264_nvenc")
	e.SetEncoderChoice("auto")
	e.applyEncoderChoice(ctx)
	if e.backend() != pipeline.NVENC || readTrim(e.Files.EncoderMode(), "") != "nvenc" {
		t.Fatalf("auto not applied: %s", e.backend())
	}
}
