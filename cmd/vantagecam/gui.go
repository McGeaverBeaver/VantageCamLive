package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/admin"
)

// localAdminURL is the address this PC uses to reach the admin page.
func localAdminURL(path string) string {
	cfg := admin.ConfigFromEnv("")
	host := cfg.Bind
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(cfg.Port)) + path
}

// adminUp says whether the admin page answers /api/health.
func adminUp(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, localAdminURL("/api/health"), nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

const notRunningPage = `<!doctype html><html><body style="font-family:Segoe UI,sans-serif;background:#111;color:#eee;
display:flex;align-items:center;justify-content:center;height:100vh;margin:0">
<div style="max-width:560px"><h2>VantageCam Live is not running</h2>
<p>The VantageCam Live service did not answer. It starts with Windows; if it was
stopped, start it from the tray icon (right-click, <b>Start service</b>) or from
Windows Services, then reopen this window.</p>
<p style="color:#999">Logs: %ProgramData%\VantageCamLive\vantagecam.log</p></div></body></html>`
