package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bobSettings() Settings {
	return Settings{Backend: VAAPI, Composite: CompositeGPU, GOOS: "linux", VAAPIDevice: "/dev/dri/renderD128",
		ScalingMode: "fit", CamW: 5120, CamH: 1440, OutW: 2560, OutH: 1440, BitrateK: 14500, Quality: 22,
		VAAPIQVBR: true, KeyframeSeconds: 2}
}

func overlays() []Overlay {
	return []Overlay{
		{"/config/scene_layer.txt", 0, 0, 2560, 1440},
		{"/config/ad_playlist_tl.txt", 20, 20, 500, 500},
	}
}

func joined(a []string) string { return strings.Join(a, " ") }

// The VAAPI gpu pipeline must stay exactly what start.sh runs on Unraid.
func TestVAAPIGPUMatchesStartSh(t *testing.T) {
	j := Job{Settings: bobSettings(), Camera: "rtsp://127.0.0.1:8554/cam", Overlays: overlays(),
		Audio: AudioMuted, Output: BuildOutput("rtmp://127.0.0.1:19350/vcl/tok-0", nil)}
	got := joined(CameraArgs(j))
	camGPU := "[0:v]scale_vaapi=w=2560:h=720:mode=hq:format=nv12,split=2[camsc][camt];" +
		"[camt]scale_vaapi=w=16:h=16:format=nv12,procamp_vaapi=b=-100:c=0:s=0[corner];" +
		"[camsc][corner]xstack_vaapi=inputs=2:layout=0_360|2544_1424:fill=black[base]"
	chain := camGPU +
		";[1:v]scale=2560:1440:force_original_aspect_ratio=decrease,format=rgba,premultiply=inplace=1,format=bgra,hwupload[ovr1];[base][ovr1]overlay_vaapi=x=0:y=0:eof_action=pass:shortest=0[v1]" +
		";[2:v]scale=500:500:force_original_aspect_ratio=decrease,format=rgba,premultiply=inplace=1,format=bgra,hwupload[ovr2];[v1][ovr2]overlay_vaapi=x=20:y=20:eof_action=pass:shortest=0[v2]" +
		";[v2]scale_vaapi=w=2560:h=1440:mode=hq:format=nv12[vfinal]"
	want := "-hide_banner -loglevel warning -nostats -init_hw_device vaapi=va:/dev/dri/renderD128 -filter_hw_device va " +
		"-hwaccel vaapi -hwaccel_device va -hwaccel_output_format vaapi " + joined(RTSPInput()) + " -i rtsp://127.0.0.1:8554/cam " +
		"-f concat -safe 0 -stream_loop -1 -i /config/scene_layer.txt -f concat -safe 0 -stream_loop -1 -i /config/ad_playlist_tl.txt " +
		"-f lavfi -i anullsrc=channel_layout=stereo:sample_rate=44100 -filter_complex " + chain + " -map [vfinal] -map 3:a " +
		"-c:v h264_vaapi -profile:v high -compression_level 1 -bf 2 -g 60 -rc_mode QVBR -global_quality 22 -b:v 14500k -maxrate 14500k -bufsize 29000k " +
		"-force_key_frames expr:gte(t,n_forced*2) -c:a aac -b:a 128k -progress pipe:1 -f flv rtmp://127.0.0.1:19350/vcl/tok-0"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestFillGPUCropsOnCPU(t *testing.T) {
	s := bobSettings()
	s.ScalingMode = "fill"
	s.CamW, s.CamH = 1920, 1080
	if got := CameraFilterGPU(s); got != "[0:v]scale_vaapi=w=2560:h=1440:mode=hq:format=nv12[base]" {
		t.Fatal(got)
	}
	s.CamW, s.CamH = 5120, 1440
	if got := CameraFilterGPU(s); got != "[0:v]scale_vaapi=w=5120:h=1440:mode=hq:format=nv12,hwdownload,format=nv12,crop=2560:1440,hwupload[base]" {
		t.Fatal(got)
	}
}

func TestHWDecodeFilters(t *testing.T) {
	s := Settings{Backend: VAAPI, ScalingMode: "fill"}
	if got := CameraFilterHW(s); got != "[0:v]scale_vaapi=w=2560:h=1440:mode=hq:force_original_aspect_ratio=increase:force_divisible_by=2:format=nv12,hwdownload,format=nv12,crop=2560:1440,format=yuv420p[base]" {
		t.Fatal(got)
	}
	s = Settings{Backend: QSV, ScalingMode: "fit", CamW: 5120, CamH: 1440}
	if got := CameraFilterHW(s); got != "[0:v]scale_qsv=w=2560:h=720:format=nv12,hwdownload,format=nv12,pad=2560:1440:(ow-iw)/2:(oh-ih)/2,format=yuv420p[base]" {
		t.Fatal(got)
	}
	s.CamW = 0
	if got := CameraFilterHW(s); !strings.HasPrefix(got, "[0:v]hwdownload,format=nv12,scale=2560:1440:force_original_aspect_ratio=decrease") {
		t.Fatal(got)
	}
	s = Settings{Backend: AMF, ScalingMode: "fit"}
	if CameraFilterHW(s) != CameraFilterCPU(false) {
		t.Fatal("AMF should scale on the CPU")
	}
}

func TestWindowsQSVUsesD3D11(t *testing.T) {
	s := Settings{Backend: QSV, Composite: CompositeHWDec, GOOS: "windows", ScalingMode: "fill", OutW: 1920, OutH: 1080, BitrateK: 9000}
	got := joined(CameraArgs(Job{Settings: s, Camera: "rtsp://127.0.0.1:8554/cam", Audio: AudioUnmuted, Output: BuildOutput("rtmp://x/vcl/t", nil)}))
	for _, want := range []string{
		"-init_hw_device d3d11va=dx -init_hw_device qsv=qs@dx -filter_hw_device qs",
		"-hwaccel qsv -hwaccel_device qs -hwaccel_output_format qsv",
		"[base]scale=1920:1080,format=nv12[vfinal]",
		"-map 0:a? -c:v h264_qsv", "-b:v 7470k -maxrate 9000k -bufsize 18000k",
		"-c:a aac -b:a 128k -ac 2",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in\n%s", want, got)
		}
	}
}

func TestNVENCAndCPUPaths(t *testing.T) {
	s := Settings{Backend: NVENC, Composite: CompositeCPU, ScalingMode: "fit", OutW: 2560, OutH: 1440, BitrateK: 12000}
	got := joined(CameraArgs(Job{Settings: s, Camera: "c", Audio: AudioMusic, Music: "C:/data/music playlist.txt", Output: BuildOutput("y", nil)}))
	if strings.Contains(got, "-hwaccel") || !strings.Contains(got, "-init_hw_device cuda=cu") || !strings.Contains(got, "[base]format=nv12[vfinal]") {
		t.Fatal(got)
	}
	args := CameraArgs(Job{Settings: s, Camera: "c", Audio: AudioMusic, Music: "C:/data/music playlist.txt", Output: BuildOutput("y", nil)})
	found := false
	for i, a := range args {
		if a == "-i" && args[i+1] == "C:/data/music playlist.txt" {
			found = true
		}
	}
	if !found {
		t.Fatal("music playlist with a space must stay one argument")
	}
	s = Settings{Backend: X264, Composite: CompositeHWDec, ScalingMode: "fill", OutW: 1920, OutH: 1080, BitrateK: 4500}
	got = joined(CameraArgs(Job{Settings: s, Camera: "c", Audio: AudioMuted, Output: BuildOutput("y", nil)}))
	if strings.Contains(got, "hwaccel") || !strings.Contains(got, "-c:v libx264 -preset faster -crf 23 -b:v 4500k") ||
		!strings.Contains(got, "[base]scale=1920:1080,format=yuv420p[vfinal]") {
		t.Fatal(got)
	}
}

func TestFallbackAndTee(t *testing.T) {
	s := bobSettings()
	out := BuildOutput("rtmp://127.0.0.1:19350/vcl/t-0", []string{"rtmp://127.0.0.1:19351/vcl/t-1"})
	got := joined(FallbackArgs(Job{Settings: s, Overlays: overlays(), Output: out}, "/config/fallback.png"))
	for _, want := range []string{
		"-loop 1 -re -i /config/fallback.png",
		"[v2]format=nv12,hwupload,scale_vaapi=w=2560:h=1440:mode=hq[vfinal] -map [vfinal] -map 3:a",
		"overlay=20:20:eof_action=pass",
		"-flags +global_header -f tee [f=flv:onfail=ignore]rtmp://127.0.0.1:19350/vcl/t-0|[f=flv:onfail=ignore]rtmp://127.0.0.1:19351/vcl/t-1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "hwaccel") || strings.Contains(got, "overlay_vaapi") {
		t.Fatal("BRB must not use GPU decode or GPU overlays")
	}
	s.Backend = X264
	if got := joined(FallbackArgs(Job{Settings: s, Output: out}, "f.png")); !strings.Contains(got, "-tune stillimage") {
		t.Fatal(got)
	}
}

func TestPriority(t *testing.T) {
	if joined(bs(ParsePriority("", "windows"))) != "nvenc amf qsv x264" {
		t.Fatal(ParsePriority("", "windows"))
	}
	if joined(bs(ParsePriority("auto", "linux"))) != "nvenc vaapi x264" {
		t.Fatal()
	}
	if got := joined(bs(ParsePriority("QuickSync, nvenc, amf, bogus, qsv", "linux"))); got != "qsv nvenc x264" {
		t.Fatal(got)
	}
	if got := joined(bs(ParsePriority("cpu,nvenc", "windows"))); got != "x264 nvenc" {
		t.Fatal(got)
	}
}

func bs(b []Backend) []string {
	var out []string
	for _, x := range b {
		out = append(out, string(x))
	}
	return out
}

func TestProbeHasFrameRate(t *testing.T) {
	good := "Input #0...\nOutput #0, null, to 'pipe:':\n  Stream #0:0: Video: h264 (High), vaapi(tv), 2560x1440, q=2-31, 20 fps, 20 tbn\n"
	bad := "Output #0, null, to 'pipe:':\n  Stream #0:0: Video: h264, vaapi, 2560x1440, q=2-31, 90k tbn\n"
	if !ProbeHasFrameRate(good) || ProbeHasFrameRate(bad) || ProbeHasFrameRate("") {
		t.Fatal()
	}
}

func TestLocalCompositorAndRestreamer(t *testing.T) {
	s := bobSettings()
	s.Composite = CompositeHWDec
	j := Job{Settings: s, Camera: "rtsp://127.0.0.1:8554/cam", Overlays: overlays(), Audio: AudioUnmuted,
		Output: BuildOutput("rtmp://127.0.0.1:19350/vcl/t", nil)}
	got := joined(CompositorArgs(j, "rtsp://127.0.0.1:8554/live"))
	if !strings.Contains(got, "format=nv12[soft_final];[soft_final]hwupload[vfinal] -map [vfinal] -map 0:a? -c:v h264_vaapi -b:v 14M") ||
		!strings.HasSuffix(got, "-c:a copy -f rtsp -rtsp_transport tcp rtsp://127.0.0.1:8554/live") {
		t.Fatal(got)
	}
	got = joined(RestreamerArgs(j, "rtsp://127.0.0.1:8554/live", true))
	if !strings.Contains(got, "-hwaccel vaapi -hwaccel_device va -hwaccel_output_format vaapi -rtsp_transport tcp -i rtsp://127.0.0.1:8554/live") ||
		!strings.Contains(got, "-vf scale_vaapi=w=2560:h=1440:mode=hq:format=nv12 -map 0:v:0 -map 0:a:0?") {
		t.Fatal(got)
	}
}

// Newer FFmpeg builds refuse -thread_queue_size before an input; the engine
// probes for that and the option must then disappear from every command.
func TestInputQueueOptional(t *testing.T) {
	defer SetInputQueue(true)
	if got := joined(RTSPInput()); !strings.HasPrefix(got, "-thread_queue_size 2048 -rtsp_transport tcp") {
		t.Fatalf("default input options: %s", got)
	}
	SetInputQueue(false)
	if got := joined(RTSPInput()); strings.Contains(got, "thread_queue_size") || !strings.HasPrefix(got, "-rtsp_transport tcp") {
		t.Fatalf("input options without the queue: %s", got)
	}
	if InputQueue(512) != nil {
		t.Fatal("InputQueue should be empty when unsupported")
	}
	msg := "Option thread_queue_size (set the maximum number of queued packets per stream on the muxer) cannot be applied to input url nullsrc -- you are trying to apply an input option to an output file or vice versa.\nError opening input files: Invalid argument"
	if !InputQueueRejected(msg) {
		t.Fatal("rejection message not recognised")
	}
	if InputQueueRejected("") || InputQueueRejected("Unknown encoder 'h264_amf'") {
		t.Fatal("unrelated output read as a rejection")
	}
}

// Windows reads the overlay picture itself; elsewhere the playlist.
func TestOverlayInput(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "scene_layer.txt")
	pic := filepath.Join(dir, "it's here.png")
	q := "'" + strings.ReplaceAll(filepath.ToSlash(pic), "'", `'\''`) + "'"
	if err := os.WriteFile(list, []byte("file "+q+"\nduration 1\nfile "+q+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := joined(OverlayInput(list, "linux")); got != "-f concat -safe 0 -stream_loop -1 -i "+list {
		t.Fatalf("linux: %s", got)
	}
	win := OverlayInput(list, "windows")
	if joined(win[:len(win)-1]) != "-re -f image2 -pattern_type none -loop 1 -framerate 1 -i" || filepath.Clean(win[len(win)-1]) != filepath.Clean(pic) {
		t.Fatalf("windows: %q", win)
	}
	// No readable playlist: the playlist input, as before.
	if got := OverlayInput(filepath.Join(dir, "missing.txt"), "windows"); got[1] != "concat" {
		t.Fatalf("missing playlist: %v", got)
	}
}
