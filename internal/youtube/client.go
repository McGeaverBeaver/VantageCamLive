// Package youtube is the YouTube Live Data API client shared by the watchdog
// (Go Live, cold restarts, auto-public), the admin API (broadcast controls)
// and the Lake Facts chat game. Port of youtube_api.py.
package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Default endpoints.
const (
	DefaultTokenURL   = "https://oauth2.googleapis.com/token"
	DefaultAPIBase    = "https://www.googleapis.com/youtube/v3"
	DefaultUploadBase = "https://www.googleapis.com/upload/youtube/v3"
)

// PrivacyChoices are the visibilities a broadcast can have.
var PrivacyChoices = []string{"public", "unlisted", "private"}

// ValidPrivacy reports whether p is one of PrivacyChoices.
func ValidPrivacy(p string) bool {
	for _, c := range PrivacyChoices {
		if c == p {
			return true
		}
	}
	return false
}

// Error is a classified failure: Kind is one of not_configured,
// token_expired, invalid_credentials, insufficient_scope, api_error,
// bad_request.
type Error struct {
	Kind    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// AsError extracts a *Error (or wraps any other error as api_error).
func AsError(err error) *Error {
	var ye *Error
	if errors.As(err, &ye) {
		return ye
	}
	return &Error{Kind: "api_error", Message: err.Error()}
}

// Credentials are the OAuth values the client needs.
type Credentials struct {
	ClientID, ClientSecret, RefreshToken string
}

// Configured reports whether all three values are set.
func (c Credentials) Configured() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RefreshToken != ""
}

// Client talks to the API. Creds is read on every call, so a secret changed
// in the WebUI takes effect without a restart.
type Client struct {
	Creds      func() Credentials
	HTTP       *http.Client
	TokenURL   string
	APIBase    string
	UploadBase string
	// OnError receives every classified failure (the watchdog turns some
	// into Discord alerts).
	OnError func(kind, message string)
	Now     func() time.Time

	mu        sync.Mutex
	token     string
	tokenFor  string
	expiresAt time.Time
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) creds() Credentials {
	if c.Creds == nil {
		return Credentials{}
	}
	return c.Creds()
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func (c *Client) api(path string, q url.Values) string {
	u := orDefault(c.APIBase, DefaultAPIBase) + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// Configured reports whether credentials are present.
func (c *Client) Configured() bool { return c.creds().Configured() }

func (c *Client) fail(kind, msg string) error {
	if c.OnError != nil {
		func() {
			defer func() { _ = recover() }()
			c.OnError(kind, msg)
		}()
	}
	return &Error{Kind: kind, Message: msg}
}

// classify maps an OAuth/API HTTP error onto a stable kind and message.
func classify(code int, body string) (kind, msg string) {
	var data map[string]any
	_ = json.Unmarshal([]byte(body), &data)
	desc := ""
	if errObj, ok := data["error"].(map[string]any); ok {
		desc, _ = data["error_description"].(string)
		if desc == "" {
			desc, _ = errObj["message"].(string)
		}
	} else {
		desc, _ = data["error"].(string)
	}
	if desc == "" {
		desc = body
		if len(desc) > 300 {
			desc = desc[:300]
		}
	}
	switch {
	case code == 400 && (strings.Contains(body, "invalid_grant") || strings.Contains(strings.ToLower(body), "expired")):
		return "token_expired", "The YouTube refresh token has expired or been revoked. " +
			"Regenerate it and update YOUTUBE_REFRESH_TOKEN."
	case strings.Contains(body, "invalid_client") || code == 401:
		return "invalid_credentials", "YouTube API credentials rejected. Check " +
			"YOUTUBE_CLIENT_ID and YOUTUBE_CLIENT_SECRET."
	case code == 403 && (strings.Contains(body, "insufficientPermissions") || strings.Contains(strings.ToUpper(body), "SCOPE")):
		return "insufficient_scope", "The refresh token lacks the youtube scope. Regenerate it " +
			"with https://www.googleapis.com/auth/youtube."
	}
	return "api_error", fmt.Sprintf("YouTube API error %d: %s", code, desc)
}

// AccessToken returns a cached access token, refreshed a minute before it
// expires.
func (c *Client) AccessToken(ctx context.Context) (string, error) {
	cr := c.creds()
	if !cr.Configured() {
		return "", c.fail("not_configured", "YouTube API is not configured (set YOUTUBE_CLIENT_ID, "+
			"YOUTUBE_CLIENT_SECRET and YOUTUBE_REFRESH_TOKEN).")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.tokenFor == cr.ClientID+"\x00"+cr.RefreshToken && c.now().Before(c.expiresAt) {
		return c.token, nil
	}
	form := url.Values{
		"client_id":     {cr.ClientID},
		"client_secret": {cr.ClientSecret},
		"refresh_token": {cr.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, orDefault(c.TokenURL, DefaultTokenURL), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http().Do(req)
	if err != nil {
		return "", c.fail("api_error", "Could not reach the YouTube token endpoint: "+err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", c.fail(classify(resp.StatusCode, string(body)))
	}
	var tr struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	_ = json.Unmarshal(body, &tr)
	if tr.AccessToken == "" {
		return "", c.fail("api_error", "Token endpoint returned no access_token")
	}
	if tr.ExpiresIn == 0 {
		tr.ExpiresIn = 3600
	}
	c.token = tr.AccessToken
	c.tokenFor = cr.ClientID + "\x00" + cr.RefreshToken
	c.expiresAt = c.now().Add(time.Duration(max(60, int(tr.ExpiresIn))-60) * time.Second)
	return c.token, nil
}

// do performs an authorised API call and decodes the JSON answer into out.
func (c *Client) do(ctx context.Context, method, u string, body []byte, ctype string, timeout time.Duration, out any) error {
	token, err := c.AccessToken(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(ctx, method, u, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return c.fail("api_error", "YouTube API request failed: "+err.Error())
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		return c.fail(classify(resp.StatusCode, string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return c.fail("api_error", "YouTube API request failed: "+err.Error())
		}
	}
	return nil
}

func (c *Client) getJSON(ctx context.Context, u string, out any) error {
	return c.do(ctx, http.MethodGet, u, nil, "", 10*time.Second, out)
}

func (c *Client) sendJSON(ctx context.Context, method, u string, payload any, timeout time.Duration, out any) error {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			return err
		}
	} else {
		body = []byte{}
	}
	return c.do(ctx, method, u, body, "application/json", timeout, out)
}
