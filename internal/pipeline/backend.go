// Package pipeline builds FFmpeg command lines for every encoder VantageCam
// Live can drive. It is pure: no processes are started here, so every
// pipeline is unit-tested as an argument list. Arguments are passed straight
// to FFmpeg (no shell), so paths with spaces or quotes are safe.
//
// The pipelines are a port of the ones in start.sh, generalised from VAAPI
// to a set of backends:
//
//	vaapi  Intel/AMD on Linux (the Docker image's original path)
//	nvenc  NVIDIA, Linux and Windows
//	qsv    Intel Quick Sync, Windows (Direct3D 11, works inside a service) and Linux
//	amf    AMD, Windows
//	x264   CPU
//
// and three ways of building the camera picture, best first:
//
//	gpu    decode, scale, letterbox and overlay blending on the GPU (vaapi only for now)
//	hwdec  decode (and scale where the backend can) on the GPU, overlays on the CPU
//	cpu    everything but the encode on the CPU
package pipeline

import (
	"runtime"
	"strings"
)

// Backend is a video encoder family.
type Backend string

const (
	VAAPI Backend = "vaapi"
	NVENC Backend = "nvenc"
	QSV   Backend = "qsv"
	AMF   Backend = "amf"
	X264  Backend = "x264"
)

// AllBackends lists every backend.
var AllBackends = []Backend{NVENC, AMF, QSV, VAAPI, X264}

// Composite is how the camera picture is built.
type Composite string

const (
	CompositeGPU   Composite = "gpu"
	CompositeHWDec Composite = "hwdec"
	CompositeCPU   Composite = "cpu"
)

// Label is the name shown to people.
func (b Backend) Label() string {
	switch b {
	case VAAPI:
		return "VAAPI (Intel/AMD GPU)"
	case NVENC:
		return "NVIDIA NVENC"
	case QSV:
		return "Intel Quick Sync"
	case AMF:
		return "AMD AMF"
	case X264:
		return "CPU (x264)"
	}
	return string(b)
}

// Encoder is FFmpeg's H.264 encoder name for the backend.
func (b Backend) Encoder() string {
	switch b {
	case VAAPI:
		return "h264_vaapi"
	case NVENC:
		return "h264_nvenc"
	case QSV:
		return "h264_qsv"
	case AMF:
		return "h264_amf"
	}
	return "libx264"
}

// IsHardware is false only for the CPU encoder.
func (b Backend) IsHardware() bool { return b != X264 }

// SupportsOS says whether the backend can exist on this operating system.
func (b Backend) SupportsOS(goos string) bool {
	switch b {
	case VAAPI:
		return goos == "linux"
	case AMF:
		return goos == "windows"
	}
	return true
}

// DefaultPriority is the order backends are tried in when the operator has
// not chosen one: a dedicated video card first, then the integrated GPU, then
// the CPU. On Linux VAAPI stays ahead of Quick Sync because it is the path
// the Docker image has always used.
func DefaultPriority(goos string) []Backend {
	if goos == "windows" {
		return []Backend{NVENC, AMF, QSV, X264}
	}
	return []Backend{NVENC, VAAPI, X264}
}

// ParsePriority reads a comma-separated list such as "nvenc,qsv,x264".
// Unknown names and backends this OS cannot run are dropped; "auto" or an
// empty list gives DefaultPriority. The CPU encoder is always last resort.
func ParsePriority(s, goos string) []Backend {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "auto" {
		return DefaultPriority(goos)
	}
	seen := map[Backend]bool{}
	var out []Backend
	for _, part := range strings.Split(s, ",") {
		b := Backend(strings.TrimSpace(part))
		if b == "cpu" || b == "software" {
			b = X264
		}
		if b == "quicksync" {
			b = QSV
		}
		valid := false
		for _, known := range AllBackends {
			if b == known {
				valid = true
			}
		}
		if !valid || seen[b] || !b.SupportsOS(goos) {
			continue
		}
		seen[b] = true
		out = append(out, b)
	}
	if !seen[X264] {
		out = append(out, X264)
	}
	return out
}

// CurrentOS is runtime.GOOS, overridable in tests.
var CurrentOS = runtime.GOOS
