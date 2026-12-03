package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
