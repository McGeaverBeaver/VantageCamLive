package admin

// Setup code: lets a headless install (a Raspberry Pi or any Linux box with
// no screen) run the first-start wizard from a phone or laptop.
//
// Normally the first admin login can only be created on the machine itself
// (localRequest). The Linux installer writes a random code to setup_code in
// the config folder and prints http://<ip>/setup?code=<code>. A browser that
// presents the code gets a cookie and is treated like the machine itself
// until the login exists; then the file is deleted and the normal login
// applies. Wrong codes count towards the failed-login lockout.

import (
	"crypto/rand"
	"crypto/subtle"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// SetupCodeFile holds the one-time code, inside the config folder.
const SetupCodeFile = "setup_code"

const setupCookie = "vcl_setup"

// codeAlphabet leaves out letters and digits that are easy to mix up.
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// NormalizeSetupCode upper-cases a code and drops spaces and dashes, so
// "abcde-fghjk" typed on a phone still matches.
func NormalizeSetupCode(c string) string {
	c = strings.ToUpper(c)
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, c)
}

// NewSetupCode returns a random 10-character code (50 bits).
func NewSetupCode() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = codeAlphabet[int(b[i])%len(codeAlphabet)]
	}
	return string(b), nil
}

// FormatSetupCode shows a code as XXXXX-XXXXX.
func FormatSetupCode(c string) string {
	if len(c) == 10 {
		return c[:5] + "-" + c[5:]
	}
	return c
}

// ReadSetupCode returns the code stored in dir ("" when there is none).
func ReadSetupCode(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, SetupCodeFile))
	if err != nil {
		return ""
	}
	c := NormalizeSetupCode(strings.TrimSpace(string(data)))
	if len(c) < 8 {
		return ""
	}
	return c
}

// EnsureSetupCode returns the stored code, creating one when missing.
func EnsureSetupCode(dir string) (string, error) {
	if c := ReadSetupCode(dir); c != "" {
		return c, nil
	}
	c, err := NewSetupCode()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, SetupCodeFile), []byte(c+"\n"), 0o600); err != nil {
		return "", err
	}
	return c, nil
}

func (s *Server) setupCode() string { return ReadSetupCode(s.Dir) }

func (s *Server) clearSetupCode() { _ = os.Remove(filepath.Join(s.Dir, SetupCodeFile)) }

func codeMatches(given, want string) bool {
	given = NormalizeSetupCode(given)
	return want != "" && len(given) == len(want) && subtle.ConstantTimeCompare([]byte(given), []byte(want)) == 1
}

// setupCodeOK says whether the request carries the setup code in its cookie.
func (s *Server) setupCodeOK(r *http.Request) bool {
	want := s.setupCode()
	if want == "" {
		return false
	}
	c, err := r.Cookie(setupCookie)
	return err == nil && codeMatches(c.Value, want)
}

// trySetupCode handles GET /setup?code=... from another machine before the
// login exists. It returns true when it has answered the request.
func (s *Server) trySetupCode(w http.ResponseWriter, r *http.Request) bool {
	want := s.setupCode()
	if want == "" || r.Method != http.MethodGet || r.URL.Path != "/setup" {
		return false
	}
	ip := remoteIP(r)
	given, has := r.URL.Query()["code"]
	if !has {
		sendBytes(w, setupCodePage(""), "text/html; charset=utf-8", 200, "")
		return true
	}
	if s.lockout.blocked(ip, s.now()) > 0 {
		sendBytes(w, setupCodePage("Too many wrong codes. Wait ten minutes and try again."), "text/html; charset=utf-8", 429, "")
		return true
	}
	if len(given) == 0 || !codeMatches(given[0], want) {
		s.lockout.fail(ip, s.now())
		sendBytes(w, setupCodePage("That code is not right. Check the one the installer printed."), "text/html; charset=utf-8", 403, "")
		return true
	}
	s.lockout.ok(ip)
	http.SetCookie(w, &http.Cookie{Name: setupCookie, Value: want, Path: "/", HttpOnly: true,
		Secure: isHTTPS(r), SameSite: http.SameSiteStrictMode, MaxAge: 24 * 3600})
	// Drop the code from the address bar (and the browser history).
	w.Header().Set("Location", "/setup")
	sendBytes(w, nil, "text/plain", 302, "")
	return true
}

func setupCodePage(msg string) []byte {
	note := ""
	if msg != "" {
		note = "<p style='color:#ff8a80'>" + html.EscapeString(msg) + "</p>"
	}
	return []byte(`<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>VantageCam Live setup</title></head>
<body style="font-family:system-ui,sans-serif;background:#111;color:#eee;margin:0;display:flex;align-items:center;justify-content:center;min-height:100vh">
<form method="get" action="/setup" style="max-width:420px;width:100%;padding:24px;box-sizing:border-box">
<h2 style="margin-top:0">&#128274; Enter your setup code</h2>
<p>VantageCam Live is installed but has no admin login yet. Type the setup code the installer printed in the terminal.</p>
<p style="color:#aaa;font-size:14px">Lost it? On the device run <code>sudo vantagecam setup-link</code>.</p>` + note + `
<input name="code" autocomplete="one-time-code" autocapitalize="characters" spellcheck="false" placeholder="ABCDE-FGHJK" required
 style="width:100%;box-sizing:border-box;font-size:22px;padding:12px;border-radius:8px;border:1px solid #444;background:#1c1c1c;color:#fff;letter-spacing:2px;text-align:center">
<button style="margin-top:14px;width:100%;font-size:18px;padding:12px;border:0;border-radius:8px;background:#2e7d32;color:#fff">Continue</button>
</form></body></html>`)
}
