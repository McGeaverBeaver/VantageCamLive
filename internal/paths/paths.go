// Package paths says where VantageCam Live keeps its data.
//
// Docker keeps everything under /config (a mounted volume). Windows keeps it
// under %ProgramData%\VantageCamLive. VANTAGECAM_CONFIG_DIR overrides both, as
// it does for the Python modules, so tests and old setups keep working.
package paths

import (
	"os"
	"path/filepath"
	"runtime"
)

// ConfigDir is the folder holding settings, secrets, logs and state.
func ConfigDir() string {
	if d := os.Getenv("VANTAGECAM_CONFIG_DIR"); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		base := os.Getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "VantageCamLive")
	}
	return "/config"
}

// Config joins name onto ConfigDir.
func Config(name ...string) string {
	return filepath.Join(append([]string{ConfigDir()}, name...)...)
}

// DockerSecretsDir is where Docker/Compose mounts secrets (unused on Windows).
func DockerSecretsDir() string {
	if d := os.Getenv("VANTAGECAM_DOCKER_SECRETS_DIR"); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		return ""
	}
	return "/run/secrets"
}

// RuntimeDir holds per-boot private files (relay configs, tokens). It is
// never the config folder on Docker, so nothing in it is backed up.
func RuntimeDir() string {
	if d := os.Getenv("VANTAGECAM_RUNTIME_DIR"); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		return Config("runtime")
	}
	return "/tmp/vantagecam"
}
