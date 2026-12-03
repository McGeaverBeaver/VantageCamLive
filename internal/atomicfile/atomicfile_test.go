package atomicfile

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	if err := Write(p, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	st1, _ := os.Stat(p)
	time.Sleep(20 * time.Millisecond)
	if err := Write(p, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	st2, _ := os.Stat(p)
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatal("identical content was rewritten")
	}
	if err := Write(p, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "two" {
		t.Fatalf("got %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func solidPNG(t *testing.T, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 36))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The scene layer the way the broadcast reads it: FFmpeg keeps the playlist
// open and re-reads the picture every second. Taking a scene rewrites the
// playlist (same text) and swaps the picture; both must work while FFmpeg
// runs. This is what failed on Windows with "Access is denied".
func TestSwapWhileFFmpegReads(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found")
	}
	dir := t.TempDir()
	pic, list := filepath.Join(dir, "scene_layer.png"), filepath.Join(dir, "scene_layer.txt")
	q := "'" + filepath.ToSlash(pic) + "'"
	text := []byte(fmt.Sprintf("file %s\nduration 1\nfile %s\n", q, q))
	if err := Write(pic, solidPNG(t, color.NRGBA{0, 0, 0, 0}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(list, text, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The overlay input exactly as the broadcast builds it on this system.
	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-f", "lavfi", "-re", "-i", "color=c=gray:s=64x36:r=10"}
	args = append(args, pipeline.OverlayInput(list, runtime.GOOS)...)
	t.Logf("overlay input: %v", pipeline.OverlayInput(list, runtime.GOOS))
	args = append(args, "-filter_complex", "[0:v][1:v]overlay=0:0:eof_action=pass:shortest=0[v]", "-map", "[v]",
		"-t", "15", "-f", "null", "-")
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	time.Sleep(2 * time.Second)

	colors := []color.NRGBA{{255, 0, 0, 255}, {0, 0, 255, 255}, {0, 0, 0, 0}}
	swaps := 0
	for i := 0; i < 40; i++ {
		if err := Write(list, text, 0o644); err != nil {
			t.Fatalf("rewriting the unchanged playlist (%s): %v", runtime.GOOS, err)
		}
		start := time.Now()
		if err := Write(pic, solidPNG(t, colors[i%len(colors)]), 0o644); err != nil {
			t.Fatalf("swap %d of the picture (%s): %v", i, runtime.GOOS, err)
		}
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Logf("swap %d waited %v for FFmpeg to let go", i, d)
		}
		swaps++
		time.Sleep(time.Duration(97+i*13%150) * time.Millisecond)
	}
	// For the record: a playlist with new text cannot replace the open one on
	// Windows, which is why an unchanged one must not be rewritten at all.
	other := filepath.Join(dir, "other.txt")
	_ = os.WriteFile(other, append([]byte("# changed\n"), text...), 0o644)
	if err := os.Rename(other, list); err != nil {
		t.Logf("changed playlist while FFmpeg has it open: %v", err)
	} else {
		t.Logf("changed playlist while FFmpeg has it open: replaced")
	}
	if err := <-done; err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out.String())
	}
	if s := strings.TrimSpace(out.String()); s != "" {
		t.Logf("ffmpeg said: %s", s)
	}
	t.Logf("%d swaps while FFmpeg was reading", swaps)
}
