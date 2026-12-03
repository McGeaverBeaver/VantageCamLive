package engine

import (
	"os"
	"path/filepath"
	"runtime"
)

// binary finds a bundled tool next to the program (the Windows install
// ships ffmpeg.exe, ffprobe.exe and mediamtx.exe beside vantagecam.exe), or
// falls back to the PATH.
func binary(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return name
}

func mediamtxDefault() string {
	if runtime.GOOS != "windows" {
		if _, err := os.Stat("/usr/local/bin/mediamtx"); err == nil {
			return "/usr/local/bin/mediamtx"
		}
	}
	return binary("mediamtx")
}
