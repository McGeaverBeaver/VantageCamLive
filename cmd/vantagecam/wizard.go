package main

import (
	"context"
	"fmt"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/admin"
	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/setup"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winfw"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winsvc"
)

// wizardHooks connects the setup wizard to the service, the firewall and
// the network list. Off Windows only the wizard's own checks are available.
func wizardHooks(cfg engine.Config, exe string) admin.WizardHooks {
	h := admin.WizardHooks{Enabled: admin.WizardDefault(), FFprobe: cfg.FFprobe, IsService: winsvc.IsService()}
	if h.IsService || underSystemd() {
		h.Restart = restartService
	}
	if isWindows {
		h.Firewall = func(ctx context.Context, mode string, p winfw.Ports) error {
			return winfw.Apply(ctx, winfw.Plan(mode, p, exe))
		}
		h.Networks = func(ctx context.Context) []string {
			n, _ := winfw.NetworkCategories(ctx)
			return n
		}
	}
	return h
}

// keepPortForward renews the router's port forward at start and every 30
// minutes (some routers forget forwards when they reboot).
func keepPortForward(ctx context.Context, logf func(string)) {
	port := admin.ConfigFromEnv("").Port
	last := ""
	for {
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		msg := ""
		if r, err := setup.FindRouter(fctx); err != nil {
			msg = "[UPnP] " + err.Error()
		} else if err := r.AddPortMapping(fctx, port); err != nil {
			msg = "[UPnP] port forward not renewed: " + err.Error()
		} else {
			msg = fmt.Sprintf("[UPnP] router forwards port %d to this PC", port)
		}
		cancel()
		if msg != last {
			logf(msg)
			last = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Minute):
		}
	}
}
