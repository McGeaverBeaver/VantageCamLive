package watchdog

import (
	"fmt"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/notify"
)

// visibility keeps the broadcast's YouTube visibility in step with stream
// health: hidden (OUTAGE_VISIBILITY) while the BRB screen has been up past
// the grace period, restored once the camera has been back long enough.
type visibility struct {
	w         *Watchdog
	state     string // healthy | outage
	since     time.Time
	restoreTo string
	lastErr   time.Time
}

func (v *visibility) apply(target, reason string) bool {
	w := v.w
	b, err := w.API.ActiveBroadcast(w.ctx)
	if err == nil && b != nil {
		if b.Privacy == target {
			return true
		}
		if _, err = w.API.SetPrivacy(w.ctx, b.ID, target); err == nil {
			w.logf("Visibility: %s -> %s (%s)", b.Privacy, target, reason)
			w.event("visibility", fmt.Sprintf("Visibility %s -> %s (%s)", b.Privacy, target, reason), "info")
			w.discord("Broadcast visibility changed", fmt.Sprintf("**%s**\n\n`%s` -> `%s`\n%s", b.Title, b.Privacy, target, reason),
				notify.Yellow, false)
			w.API.Invalidate()
			return true
		}
	}
	if err != nil && w.now().Sub(v.lastErr) > time.Minute {
		// At most once a minute - a missing token should not spam
		w.logf("Visibility change failed: %s", ytMsg(err))
		v.lastErr = w.now()
	}
	return false
}

func (v *visibility) current() string {
	b, err := v.w.API.ActiveBroadcast(v.w.ctx)
	if err != nil || b == nil {
		return ""
	}
	return b.Privacy
}

// update runs once per cycle with the current health verdict.
func (v *visibility) update(inOutage bool) {
	w := v.w
	if !w.Cfg.AutoVisibility || w.API == nil || !w.API.Configured() {
		return
	}
	now := w.now()
	desired := "healthy"
	if inOutage {
		desired = "outage"
	}
	if desired != v.state {
		v.state, v.since = desired, now // start the grace timer, act later
		return
	}
	held := now.Sub(v.since)
	never := now.Add(1e6 * time.Second) // applied: do not repeat until the state flips
	switch {
	case v.state == "outage" && held >= w.Cfg.OutageGrace:
		if v.restoreTo == "" {
			cur := v.current()
			// Never "restore" to the outage value itself
			if cur != "" && cur != w.Cfg.OutageVisibility {
				v.restoreTo = cur
			} else {
				v.restoreTo = w.Cfg.HealthyVisibility
			}
		}
		if v.apply(w.Cfg.OutageVisibility, fmt.Sprintf("stream unhealthy for %ds", int(held.Seconds()))) {
			v.since = never
		}
	case v.state == "healthy" && held >= w.Cfg.RecoveryGrace && v.restoreTo != "":
		if v.apply(v.restoreTo, fmt.Sprintf("stream healthy for %ds", int(held.Seconds()))) {
			v.restoreTo = ""
			v.since = never
		}
	}
}
