// Package watchdog is the self-healing watchdog: it watches what YouTube
// says about the broadcast and recovers it (restart, cold restart, Go Live
// through the API, rebind, create a broadcast), keeps the broadcast public,
// and hides it during outages. Port of watchdog.py v2.9.
package watchdog

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Config mirrors watchdog.py's environment variables and defaults.
type Config struct {
	Enabled            bool          // WATCHDOG_ENABLED (start.sh default false)
	StatusURL          string        // WATCHDOG_STATUS_URL - fallback without API credentials
	CheckInterval      time.Duration // WATCHDOG_CHECK_INTERVAL 30
	InitialDelay       time.Duration // WATCHDOG_INITIAL_DELAY 10 (backoff base)
	MaxDelay           time.Duration // WATCHDOG_MAX_DELAY 900
	StabilityThreshold time.Duration // WATCHDOG_STABILITY_THRESHOLD 30
	VerificationWindow time.Duration // WATCHDOG_VERIFICATION_TIMEOUT 300
	VerificationPoll   time.Duration // 10
	RTSPCheck          bool          // WATCHDOG_RTSP_CHECK true
	Verbose            bool          // WATCHDOG_VERBOSE true
	StartupDelay       time.Duration // WATCHDOG_STARTUP_DELAY 180
	OfflineGrace       time.Duration // WATCHDOG_OFFLINE_GRACE 120
	MaxRecoveries      int           // WATCHDOG_MAX_RECOVERIES 3
	ColdMaxGap         time.Duration // WATCHDOG_COLD_RESTART_MAX_GAP 180
	ColdMargin         time.Duration // WATCHDOG_COLD_RESTART_MARGIN 45
	ColdInterval       time.Duration // WATCHDOG_COLD_RESTART_INTERVAL 600
	ColdMaxMargin      time.Duration // WATCHDOG_COLD_RESTART_MAX_MARGIN 300
	GoLive             bool          // WATCHDOG_GO_LIVE true
	GoLiveAttempts     int           // WATCHDOG_GO_LIVE_ATTEMPTS 2
	GoLiveReady        time.Duration // WATCHDOG_GO_LIVE_READY_SECONDS 60
	Rebind             bool          // WATCHDOG_REBIND true
	CreateBroadcast    bool          // WATCHDOG_CREATE_BROADCAST true
	BroadcastTitle     string        // YOUTUBE_BROADCAST_TITLE
	BroadcastDesc      string        // YOUTUBE_BROADCAST_DESCRIPTION
	AutoVisibility     bool          // AUTO_VISIBILITY_ENABLED false
	OutageVisibility   string        // OUTAGE_VISIBILITY unlisted
	HealthyVisibility  string        // HEALTHY_VISIBILITY public
	OutageGrace        time.Duration // OUTAGE_GRACE_SECONDS 120
	RecoveryGrace      time.Duration // RECOVERY_GRACE_SECONDS 120
	DiscordUserID      string        // DISCORD_USER_ID
}

// ConfigFromEnv reads the environment with watchdog.py's defaults.
func ConfigFromEnv() Config { return ConfigFrom(os.Getenv) }

// ConfigFrom reads settings through getenv.
func ConfigFrom(getenv func(string) string) Config {
	str := func(k, d string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return d
	}
	flag := func(k, d string) bool { return strings.ToLower(str(k, d)) == "true" }
	secs := func(k string, d int) time.Duration {
		n, err := strconv.Atoi(strings.TrimSpace(getenv(k)))
		if err != nil {
			n = d
		}
		return time.Duration(n) * time.Second
	}
	num := func(k string, d int) int {
		n, err := strconv.Atoi(strings.TrimSpace(getenv(k)))
		if err != nil {
			return d
		}
		return n
	}
	return Config{
		Enabled:            flag("WATCHDOG_ENABLED", "false"),
		StatusURL:          getenv("WATCHDOG_STATUS_URL"),
		CheckInterval:      secs("WATCHDOG_CHECK_INTERVAL", 30),
		InitialDelay:       secs("WATCHDOG_INITIAL_DELAY", 10),
		MaxDelay:           secs("WATCHDOG_MAX_DELAY", 900),
		StabilityThreshold: secs("WATCHDOG_STABILITY_THRESHOLD", 30),
		VerificationWindow: secs("WATCHDOG_VERIFICATION_TIMEOUT", 300),
		VerificationPoll:   10 * time.Second,
		RTSPCheck:          flag("WATCHDOG_RTSP_CHECK", "true"),
		Verbose:            flag("WATCHDOG_VERBOSE", "true"),
		StartupDelay:       secs("WATCHDOG_STARTUP_DELAY", 180),
		OfflineGrace:       secs("WATCHDOG_OFFLINE_GRACE", 120),
		MaxRecoveries:      num("WATCHDOG_MAX_RECOVERIES", 3),
		ColdMaxGap:         secs("WATCHDOG_COLD_RESTART_MAX_GAP", 180),
		ColdMargin:         secs("WATCHDOG_COLD_RESTART_MARGIN", 45),
		ColdInterval:       secs("WATCHDOG_COLD_RESTART_INTERVAL", 600),
		ColdMaxMargin:      secs("WATCHDOG_COLD_RESTART_MAX_MARGIN", 300),
		GoLive:             flag("WATCHDOG_GO_LIVE", "true"),
		GoLiveAttempts:     num("WATCHDOG_GO_LIVE_ATTEMPTS", 2),
		GoLiveReady:        secs("WATCHDOG_GO_LIVE_READY_SECONDS", 60),
		Rebind:             flag("WATCHDOG_REBIND", "true"),
		CreateBroadcast:    flag("WATCHDOG_CREATE_BROADCAST", "true"),
		BroadcastTitle:     getenv("YOUTUBE_BROADCAST_TITLE"),
		BroadcastDesc:      getenv("YOUTUBE_BROADCAST_DESCRIPTION"),
		AutoVisibility:     flag("AUTO_VISIBILITY_ENABLED", "false"),
		OutageVisibility:   strings.ToLower(str("OUTAGE_VISIBILITY", "unlisted")),
		HealthyVisibility:  strings.ToLower(str("HEALTHY_VISIBILITY", "public")),
		OutageGrace:        secs("OUTAGE_GRACE_SECONDS", 120),
		RecoveryGrace:      secs("RECOVERY_GRACE_SECONDS", 120),
		DiscordUserID:      getenv("DISCORD_USER_ID"),
	}
}
