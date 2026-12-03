// Package notify sends Discord webhook alerts.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Embed colours.
const (
	Red    = 16711680
	Yellow = 16776960
	Green  = 65280
)

// Discord posts embeds to a webhook. URL is read on every send so a secret
// changed in the WebUI applies at once; an empty URL disables alerts.
type Discord struct {
	URL    func() string
	UserID string // DISCORD_USER_ID, @mentioned on alerts
	Footer string
	HTTP   *http.Client
	Logf   func(string)
}

// Configured reports whether a webhook is set.
func (d *Discord) Configured() bool { return d != nil && d.URL != nil && d.URL() != "" }

// Send posts one embed. It reports whether Discord accepted it.
func (d *Discord) Send(title, message string, color int, mention bool) bool {
	if !d.Configured() {
		return false
	}
	content := ""
	if mention && d.UserID != "" {
		content = "<@" + d.UserID + ">"
	}
	footer := d.Footer
	if footer == "" {
		footer = "VantageCam Watchdog"
	}
	payload, _ := json.Marshal(map[string]any{
		"content": content,
		"embeds": []any{map[string]any{
			"title": title, "description": message, "color": color,
			"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00"),
			"footer":    map[string]any{"text": footer},
		}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL(), bytes.NewReader(payload))
	if err != nil {
		d.logf("Failed to send Discord alert: " + err.Error())
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "VantageCam-Watchdog/3.0")
	client := d.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		d.logf("Failed to send Discord alert: " + err.Error())
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

func (d *Discord) logf(s string) {
	if d.Logf != nil {
		d.Logf(s)
	}
}
