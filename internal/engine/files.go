package engine

import (
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

// Files are the control and state files in the config folder. The names are
// the ones start.sh used, so the WebUI and watchdog work against either.
type Files struct{ Dir string }

func (f Files) p(name string) string { return filepath.Join(f.Dir, name) }

func (f Files) RestartHold() string     { return f.p("restart_hold") }
func (f Files) Paused() string          { return f.p("stream_paused") }
func (f Files) RetryNow() string        { return f.p("retry_now") }
func (f Files) SupervisorState() string { return f.p("supervisor_state.json") }
func (f Files) StreamMode() string      { return f.p("stream_mode") }
func (f Files) Program() string         { return f.p("program_state") }
func (f Files) AudioMode() string       { return f.p("audio_mode") }
func (f Files) EncoderMode() string     { return f.p("encoder_mode") }
func (f Files) PID() string             { return f.p("youtube_restreamer.pid") }
func (f Files) CompositorPID() string   { return f.p("compositor.pid") }
func (f Files) FFmpegLog() string       { return f.p("ffmpeg.log") }
func (f Files) Progress() string        { return f.p("ffmpeg_progress.txt") }
func (f Files) MusicDir() string        { return f.p("music") }
func (f Files) MusicPlaylist() string   { return f.p("music_playlist.txt") }
func (f Files) SceneLayer() string      { return f.p("scene_layer.txt") }
func (f Files) Fallback() string        { return f.p("fallback.png") }
func (f Files) WeatherList() string     { return f.p("weather_list.txt") }
func (f Files) WeatherPNG() string      { return f.p("weather_combined.png") }
func (f Files) AdListTL() string        { return f.p("ad_playlist_tl.txt") }
func (f Files) AdListTR() string        { return f.p("ad_playlist_tr.txt") }
func (f Files) AdPNGTL() string         { return f.p("current_ad_tl.png") }
func (f Files) AdPNGTR() string         { return f.p("current_ad_tr.png") }
func (f Files) FactsList() string       { return f.p("facts_list.txt") }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readTrim(path, def string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	if s := strings.TrimSpace(string(b)); s != "" {
		return s
	}
	return def
}

// writeAtomic writes via a temp file and rename, so a reader (FFmpeg, the
// WebUI) never sees half a file.
func writeAtomic(path string, data []byte) error { return atomicfile.Write(path, data, 0o644) }

// SupervisorState is what the WebUI shows about the encoder.
type SupervisorState struct {
	Phase       string `json:"phase"` // starting | running | retry_wait | stopped | fallback
	Attempt     int    `json:"attempt"`
	NextRetryAt int64  `json:"next_retry_at"`
	Reason      string `json:"reason"`
	Mode        string `json:"mode"`
	Updated     int64  `json:"updated"`
}

func (f Files) WriteState(st SupervisorState) {
	st.Updated = time.Now().Unix()
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(st) == nil {
		_ = writeAtomic(f.SupervisorState(), []byte(b.String()))
	}
}

// concatQuote quotes a path for FFmpeg's concat demuxer. Forward slashes
// work on Windows too and avoid backslash escaping.
func concatQuote(path string) string {
	return "'" + strings.ReplaceAll(filepath.ToSlash(path), "'", `'\''`) + "'"
}

// StillPlaylist is a playlist that shows one image, re-read every 10 s so an
// atomically replaced file appears on air without restarting FFmpeg.
func StillPlaylist(image string) string {
	q := concatQuote(image)
	return fmt.Sprintf("file %s\nduration 10\nfile %s\n", q, q)
}

// FlashPlaylist alternates the normal and flash frames (weather warnings).
func FlashPlaylist(normal, flash string, on, off string) string {
	n, f := concatQuote(normal), concatQuote(flash)
	var b strings.Builder
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&b, "file %s\nduration %s\nfile %s\nduration %s\n", n, on, f, off)
	}
	fmt.Fprintf(&b, "file %s\n", n)
	return b.String()
}

// BlankPNG writes a fully transparent w x h PNG.
func BlankPNG(path string, w, h int) error {
	w, h = max(1, w), max(1, h)
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(f, img); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, path)
}

// MusicPlaylist lists the MP3s in dir (case-insensitive, no duplicates).
// It returns the number of files.
func MusicPlaylist(dir, out string) (int, error) {
	_ = os.MkdirAll(dir, 0o755)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".mp3") {
			continue
		}
		key := strings.ToLower(e.Name())
		if seen[key] {
			continue
		}
		seen[key] = true
		files = append(files, filepath.Join(dir, e.Name()))
	}
	if len(files) == 0 {
		return 0, nil
	}
	sort.Strings(files)
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "file %s\n", concatQuote(f))
	}
	return len(files), writeAtomic(out, []byte(b.String()))
}

// holdUntil reads restart_hold (an epoch time; 0 when absent or invalid).
func (f Files) holdUntil() int64 {
	n, err := strconv.ParseInt(readTrim(f.RestartHold(), "0"), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// lastLogLine is the last non-empty line of the FFmpeg log (already
// redacted), cut to 220 characters, for the WebUI's retry message.
func lastLogLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, _ := f.Stat()
	off := max(0, st.Size()-16384)
	buf := make([]byte, st.Size()-off)
	_, _ = f.ReadAt(buf, off)
	var out []string
	for _, l := range strings.Split(string(buf), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

func lastFFmpegError(path string) string {
	l := lastLogLines(path, 1)
	if len(l) == 0 {
		return ""
	}
	r := []rune(l[0])
	if len(r) > 220 {
		r = r[:220]
	}
	return string(r)
}

// trimLog keeps a log under ~5 MB by keeping its last 1 MB.
func trimLog(path string) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= 5<<20 {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	buf := make([]byte, 1<<20)
	n, _ := f.ReadAt(buf, st.Size()-int64(len(buf)))
	f.Close()
	_ = writeAtomic(path, buf[:n])
}

// DarkPNG writes a plain dark card, the last-resort BRB image when the
// scene renderer is not available.
func DarkPNG(path string, w, h int) error {
	w, h = max(16, w), max(16, h)
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 0x10, 0x18, 0x24, 0xff
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, path)
}
