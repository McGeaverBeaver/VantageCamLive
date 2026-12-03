// Package engine is the supervisor that replaces start.sh: it renders the
// relays, starts MediaMTX and the RTMP relay, picks an encoder, builds the
// FFmpeg pipeline, keeps it running, falls back to the "We'll Be Right Back"
// screen when the camera goes away and returns when it comes back.
//
// It keeps the same control files in the config folder as start.sh
// (stream_paused, restart_hold, retry_now, audio_mode, program_state,
// stream_mode, supervisor_state.json, youtube_restreamer.pid, ...), so the
// WebUI, watchdog and audio API keep working against it unchanged.
package engine

import (
	"os"
	"strconv"
	"strings"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

// Config holds the settings start.sh read from the environment. Names and
// defaults are unchanged.
type Config struct {
	HardwareAccel   bool   // HARDWARE_ACCEL (false forces the CPU encoder)
	EncoderPriority string // ENCODER_PRIORITY, e.g. "nvenc,qsv,x264" (new; "auto" by default)
	VAAPIDevice     string // VAAPI_DEVICE
	HWDecode        string // HW_DECODE: auto | false
	GPUOverlays     string // GPU_OVERLAYS: auto | false
	EnableLocal     bool   // ENABLE_LOCAL_STREAM
	YouTubeURL      string // YOUTUBE_URL
	YouTubeBitrateK int    // YOUTUBE_BITRATE
	YouTubeWidth    int
	YouTubeHeight   int
	ScalingMode     string // fill | fit
	VideoBitrate    string // VIDEO_BITRATE (local preview leg)
	VideoFPS        int
	WeatherEnabled  bool
	SoftwarePreset  string
	SoftwareCRF     int
	FallbackEnabled bool
	ReconnectSettle int // RECONNECT_SETTLE_SECONDS
	KeyframeSeconds int
	YouTubeQuality  int

	FFmpeg   string // FFMPEG_BIN, default "ffmpeg" (next to the program on Windows)
	FFprobe  string
	MediaMTX string
}

func env(k, d string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return d
}

func envBool(k string, d bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
	if v == "" {
		return d
	}
	return v == "true" || v == "1" || v == "yes" || v == "on"
}

func envInt(k string, d int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k))); err == nil {
		return n
	}
	return d
}

// ToKbps reads "14500k", "14M" or "14500000" as kbps (0 when unreadable).
func ToKbps(v string) int {
	v = strings.ToLower(strings.TrimSpace(v))
	mult := 0.001
	switch {
	case strings.HasSuffix(v, "k"):
		v, mult = strings.TrimSuffix(v, "k"), 1
	case strings.HasSuffix(v, "m"):
		v, mult = strings.TrimSuffix(v, "m"), 1000
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0
	}
	return int(f * mult)
}

// ConfigFromEnv reads the environment with start.sh's defaults.
func ConfigFromEnv() Config {
	br := ToKbps(env("YOUTUBE_BITRATE", "4500k"))
	if br <= 0 {
		br = 4500
	}
	return Config{
		HardwareAccel:   envBool("HARDWARE_ACCEL", true),
		EncoderPriority: env("ENCODER_PRIORITY", "auto"),
		VAAPIDevice:     env("VAAPI_DEVICE", "/dev/dri/renderD128"),
		HWDecode:        strings.ToLower(env("HW_DECODE", "auto")),
		GPUOverlays:     strings.ToLower(env("GPU_OVERLAYS", "auto")),
		EnableLocal:     envBool("ENABLE_LOCAL_STREAM", false),
		YouTubeURL:      env("YOUTUBE_URL", "rtmp://a.rtmp.youtube.com/live2"),
		YouTubeBitrateK: br,
		YouTubeWidth:    envInt("YOUTUBE_WIDTH", 2560),
		YouTubeHeight:   envInt("YOUTUBE_HEIGHT", 1440),
		ScalingMode:     env("SCALING_MODE", "fill"),
		VideoBitrate:    env("VIDEO_BITRATE", "14M"),
		VideoFPS:        envInt("VIDEO_FPS", 30),
		WeatherEnabled:  envBool("WEATHER_ENABLED", true),
		SoftwarePreset:  env("SOFTWARE_PRESET", "faster"),
		SoftwareCRF:     envInt("SOFTWARE_CRF", 23),
		FallbackEnabled: envBool("FALLBACK_ENABLED", true),
		ReconnectSettle: envInt("RECONNECT_SETTLE_SECONDS", 3),
		KeyframeSeconds: envInt("KEYFRAME_SECONDS", 2),
		YouTubeQuality:  envInt("YOUTUBE_QUALITY", 22),
		FFmpeg:          env("FFMPEG_BIN", binary("ffmpeg")),
		FFprobe:         env("FFPROBE_BIN", binary("ffprobe")),
		MediaMTX:        env("MEDIAMTX_BIN", mediamtxDefault()),
	}
}

// Priority is the encoder order to try.
func (c Config) Priority() []pipeline.Backend {
	if !c.HardwareAccel {
		return []pipeline.Backend{pipeline.X264}
	}
	return pipeline.ParsePriority(c.EncoderPriority, pipeline.CurrentOS)
}
