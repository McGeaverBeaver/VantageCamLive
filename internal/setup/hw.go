package setup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

// GPU is one graphics adapter.
type GPU struct {
	Name   string `json:"name"`
	Vendor string `json:"vendor"` // nvidia | amd | intel | other
	Driver string `json:"driver,omitempty"`
}

// VendorOf guesses the vendor from an adapter name or PCI vendor id.
func VendorOf(s string) string {
	l := strings.ToLower(s)
	switch {
	case strings.Contains(l, "nvidia") || strings.Contains(l, "geforce") || strings.Contains(l, "quadro") || l == "0x10de":
		return "nvidia"
	case strings.Contains(l, "amd") || strings.Contains(l, "radeon") || l == "0x1002":
		return "amd"
	case strings.Contains(l, "intel") || l == "0x8086":
		return "intel"
	}
	return "other"
}

// GPUs lists the graphics adapters (Windows: WMI; Linux: /sys/class/drm).
func GPUs(ctx context.Context) []GPU {
	var out []GPU
	switch runtime.GOOS {
	case "windows":
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Get-CimInstance Win32_VideoController | ForEach-Object { \"$($_.Name)|$($_.DriverVersion)\" }")
		hideWindow(cmd)
		raw, err := cmd.Output()
		if err != nil {
			return nil
		}
		for _, l := range strings.Split(strings.ReplaceAll(string(raw), "\r", ""), "\n") {
			name, drv, _ := strings.Cut(strings.TrimSpace(l), "|")
			if name == "" || strings.Contains(strings.ToLower(name), "basic display") || strings.Contains(strings.ToLower(name), "remote display") {
				continue
			}
			out = append(out, GPU{Name: name, Vendor: VendorOf(name), Driver: drv})
		}
	case "linux":
		cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/vendor")
		for _, v := range cards {
			raw, err := os.ReadFile(v)
			if err != nil {
				continue
			}
			vendor := VendorOf(strings.TrimSpace(string(raw)))
			card := filepath.Base(filepath.Dir(filepath.Dir(v)))
			out = append(out, GPU{Name: strings.ToUpper(vendor[:1]) + vendor[1:] + " GPU (" + card + ")", Vendor: vendor})
		}
	}
	return out
}

// EncoderResult is one encoder's test.
type EncoderResult struct {
	Backend  string  `json:"backend"`
	Label    string  `json:"label"`
	OK       bool    `json:"ok"`
	Speed    float64 `json:"speed"`    // times real time at the chosen size; 0 when it failed
	Realtime bool    `json:"realtime"` // fast enough for a live stream
	Error    string  `json:"error,omitempty"`
}

// TestArgs encodes seconds of a synthetic picture at w x h and fps.
func TestArgs(s pipeline.Settings, w, h, fps, seconds int) []string {
	args := pipeline.EncoderTestArgs(s)
	for i, a := range args {
		if strings.HasPrefix(a, "testsrc2=") {
			args[i] = fmt.Sprintf("testsrc2=s=%dx%d:r=%d", w, h, fps)
		}
		if a == "-t" && i+1 < len(args) {
			args[i+1] = strconv.Itoa(seconds)
		}
	}
	return args
}

// TestEncoders tries every encoder this OS can have, one after another, at
// the stream's size, and reports which work and how fast.
func TestEncoders(ctx context.Context, ffmpeg string, base pipeline.Settings, w, h, fps int) []EncoderResult {
	var out []EncoderResult
	for _, b := range pipeline.DefaultPriority(pipeline.CurrentOS) {
		out = append(out, testEncoder(ctx, ffmpeg, base, b, w, h, fps))
	}
	return out
}

func testEncoder(ctx context.Context, ffmpeg string, base pipeline.Settings, b pipeline.Backend, w, h, fps int) EncoderResult {
	const seconds = 4
	s := base
	s.Backend = b
	r := EncoderResult{Backend: string(b), Label: b.Label()}
	tctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, ffmpeg, TestArgs(s, w, h, fps, seconds)...)
	hideWindow(cmd)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = msg[i+1:]
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg == "" {
			msg = err.Error()
		}
		if errors.Is(tctx.Err(), context.DeadlineExceeded) {
			msg = "timed out"
		}
		r.Error = msg
		return r
	}
	r.OK = true
	// Start-up (device and driver load) is not part of the steady speed.
	busy := elapsed.Seconds() - 0.7
	if busy < 0.1 {
		busy = 0.1
	}
	r.Speed = float64(int(float64(seconds)/busy*10)) / 10
	r.Realtime = r.Speed >= 1.15
	return r
}

// Recommend orders the working encoders the way the program tries them:
// dedicated card, then the integrated GPU, then the CPU. Only working ones
// are listed; x264 is always last.
func Recommend(results []EncoderResult) string {
	var hw []string
	for _, r := range results {
		if r.OK && r.Backend != string(pipeline.X264) {
			hw = append(hw, r.Backend)
		}
	}
	return strings.Join(append(hw, string(pipeline.X264)), ",")
}

// Interface is one network adapter with its IPv4 addresses.
type Interface struct {
	Name  string   `json:"name"`
	Addrs []string `json:"addrs"`
}

// Interfaces lists the adapters that are up and have an IPv4 address.
func Interfaces() []Interface {
	var out []Interface
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		var list []string
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
				list = append(list, n.IP.String())
			}
		}
		if len(list) > 0 {
			out = append(out, Interface{Name: ifc.Name, Addrs: list})
		}
	}
	return out
}

// CameraTest is what the camera test found.
type CameraTest struct {
	OK       bool    `json:"ok"`
	Codec    string  `json:"codec,omitempty"`
	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	FPS      float64 `json:"fps,omitempty"`
	Audio    bool    `json:"audio"`
	Snapshot string  `json:"snapshot,omitempty"` // data:image/jpeg;base64,...
	Error    string  `json:"error,omitempty"`
}

type ffprobeOut struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
		CodecName string `json:"codec_name"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		Rate      string `json:"avg_frame_rate"`
		RRate     string `json:"r_frame_rate"`
	} `json:"streams"`
}

func parseRate(s string) float64 {
	a, b, ok := strings.Cut(s, "/")
	n, _ := strconv.ParseFloat(a, 64)
	if !ok {
		return n
	}
	d, _ := strconv.ParseFloat(b, 64)
	if d == 0 {
		return 0
	}
	return float64(int(n/d*100)) / 100
}

// ParseProbe reads ffprobe's JSON into t.
func ParseProbe(data []byte, t *CameraTest) bool {
	var p ffprobeOut
	if json.Unmarshal(data, &p) != nil {
		return false
	}
	for _, s := range p.Streams {
		switch s.CodecType {
		case "video":
			if t.Codec == "" {
				t.Codec, t.Width, t.Height = s.CodecName, s.Width, s.Height
				t.FPS = parseRate(s.Rate)
				if t.FPS == 0 {
					t.FPS = parseRate(s.RRate)
				}
			}
		case "audio":
			t.Audio = true
		}
	}
	return t.Codec != ""
}

// TestCamera opens the RTSP address, reads its streams and grabs one frame.
// Errors never include the address (it holds the password).
func TestCamera(ctx context.Context, ffprobe, ffmpeg, rtsp string) CameraTest {
	var t CameraTest
	if !strings.HasPrefix(strings.ToLower(rtsp), "rtsp://") && !strings.HasPrefix(strings.ToLower(rtsp), "rtsps://") {
		t.Error = "the camera address must start with rtsp://"
		return t
	}
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, ffprobe, "-v", "error", "-rtsp_transport", "tcp", "-timeout", "10000000",
		"-show_entries", "stream=codec_type,codec_name,width,height,avg_frame_rate,r_frame_rate", "-of", "json", rtsp)
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil || !ParseProbe(out, &t) {
		t.Error = cameraError(err, out)
		return t
	}
	t.OK = true
	sctx, cancel2 := context.WithTimeout(ctx, 20*time.Second)
	defer cancel2()
	snap := exec.CommandContext(sctx, ffmpeg, "-hide_banner", "-v", "error", "-nostdin", "-rtsp_transport", "tcp",
		"-timeout", "10000000", "-i", rtsp, "-frames:v", "1", "-vf", "scale=960:-2", "-q:v", "4",
		"-f", "image2pipe", "-vcodec", "mjpeg", "-")
	hideWindow(snap)
	if jpg, err := snap.Output(); err == nil && len(jpg) > 0 {
		t.Snapshot = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpg)
	}
	return t
}

func cameraError(err error, out []byte) string {
	msg := ""
	if ee, ok := err.(*exec.ExitError); ok {
		msg = strings.ToLower(string(ee.Stderr))
	}
	switch {
	case strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized"):
		return "the camera refused the user name or password"
	case strings.Contains(msg, "404") || strings.Contains(msg, "not found"):
		return "the camera has no stream at that path"
	case strings.Contains(msg, "connection refused"):
		return "nothing answered on that port (check the RTSP port, often 554)"
	case strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout"):
		return "no answer from the camera (wrong address, or it is offline)"
	case errors.Is(err, exec.ErrNotFound):
		return "ffprobe is missing from the install folder"
	case err == nil:
		return "the camera sent no video stream"
	}
	return "could not open the camera stream"
}
