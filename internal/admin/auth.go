package admin

// Login for the admin page: a login page instead of the browser's Basic-auth
// popup, server-side sessions, CSRF tokens, cross-site refusal and the
// failed-login lockout. Same rules and same admin_sessions.json as
// admin_auth.py, so the Docker (Python) and Windows/Linux (Go) versions
// behave alike.
//
//   - GET /login serves login.html; POST /api/auth/login checks the user name
//     and password in constant time and starts a session.
//   - vcl_session: a random 256-bit token (HttpOnly, SameSite=Strict, Secure
//     over HTTPS). Only its SHA-256 is kept, so the file cannot be replayed.
//   - vcl_csrf: a second token the page sends back as X-CSRF-Token on every
//     POST, checked against the session.
//   - Sessions end after 12 h idle / 24 h total (14 days / 30 days with "Keep
//     me signed in"), on logout, and as soon as the user name or password
//     changes.
//   - HTTP Basic still works for scripts; no popup is ever asked for.
//   - DISABLE_LOGIN=true is the only way to switch the login off.

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

//go:embed login.html
var loginPageRaw []byte

// loginPage is login.html with its "how to reset it" link pointed at the
// part of the guide for this kind of install.
var loginPage = loginPageFor(loginPageRaw, installKind())

const resetGuide = `docs/reset-password.md"`

// loginPageFor adds #kind (windows, linux or docker) to the reset-guide link.
func loginPageFor(page []byte, kind string) []byte {
	if kind == "" {
		return page
	}
	return bytes.Replace(page, []byte(resetGuide), []byte(resetGuide[:len(resetGuide)-1]+"#"+kind+`"`), 1)
}

func installKind() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "linux":
		if _, err := os.Stat("/.dockerenv"); err == nil {
			return "docker"
		}
		return "linux"
	}
	return ""
}

const (
	sessionCookie = "vcl_session"
	csrfCookie    = "vcl_csrf"
	csrfHeader    = "X-CSRF-Token"
	sessionsFile  = "admin_sessions.json"

	sessionIdle             = 12 * time.Hour
	sessionAbsolute         = 24 * time.Hour
	sessionRememberIdle     = 14 * 24 * time.Hour
	sessionRememberAbsolute = 30 * 24 * time.Hour
	maxSessions             = 50
	seenPersist             = 10 * time.Minute
)

// LoginDisabled is true only when DISABLE_LOGIN is exactly "true" (any case).
func LoginDisabled(getenv func(string) string) bool {
	return strings.EqualFold(strings.TrimSpace(getenv("DISABLE_LOGIN")), "true")
}

func digest(s string) []byte {
	d := sha256.Sum256([]byte(s))
	return d[:]
}

// credentialsMatch compares without leaking either value's length.
func credentialsMatch(user, pass, wantUser, wantPass string) bool {
	if wantPass == "" {
		return false
	}
	u := hmac.Equal(digest(user), digest(wantUser))
	p := hmac.Equal(digest(pass), digest(wantPass))
	return u && p
}

func tokensEqual(given, want string) bool {
	return given != "" && want != "" && hmac.Equal(digest(given), digest(want))
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // no randomness: refuse to hand out guessable sessions
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func tokenHash(t string) string {
	d := sha256.Sum256([]byte(t))
	return hex.EncodeToString(d[:])
}

// ---------------------------------------------------------------- sessions

type session struct {
	Created  float64 `json:"created"`
	Seen     float64 `json:"seen"`
	Remember bool    `json:"remember"`
	CSRF     string  `json:"csrf"`
	FP       string  `json:"fp"`
	saved    float64
}

type sessionStore struct {
	path     string
	now      func() time.Time
	mu       sync.Mutex
	key      []byte
	sessions map[string]*session
}

type sessionsDoc struct {
	Version  int                 `json:"version"`
	Key      string              `json:"key"`
	Sessions map[string]*session `json:"sessions"`
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func newSessionStore(path string, now func() time.Time) *sessionStore {
	st := &sessionStore{path: path, now: now, sessions: map[string]*session{}}
	var doc sessionsDoc
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &doc)
	}
	if k, err := hex.DecodeString(doc.Key); err == nil && len(k) == 32 {
		st.key = k
		for h, s := range doc.Sessions {
			if s != nil && hex64.MatchString(h) && s.CSRF != "" && s.FP != "" {
				s.saved = s.Seen
				st.sessions[h] = s
			}
		}
	} else {
		st.key = make([]byte, 32)
		if _, err := rand.Read(st.key); err != nil {
			panic(err)
		}
	}
	return st
}

func (st *sessionStore) unix() float64 {
	return float64(st.now().UnixNano()) / 1e9
}

func (st *sessionStore) save() {
	doc := sessionsDoc{Version: 1, Key: hex.EncodeToString(st.key), Sessions: map[string]*session{}}
	for h, s := range st.sessions {
		c := *s
		c.Created, c.Seen = float64(int64(s.Created)), float64(int64(s.Seen))
		doc.Sessions[h] = &c
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(st.path), 0o750)
	// Sessions still work from memory if this fails; they just end on restart.
	_ = atomicfile.Write(st.path, data, 0o600)
}

func (st *sessionStore) fingerprint(user, pass string) string {
	m := hmac.New(sha256.New, st.key)
	m.Write([]byte(user))
	m.Write([]byte{0})
	m.Write([]byte(pass))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *session) expired(now float64) bool {
	idle, abs := sessionIdle, sessionAbsolute
	if s.Remember {
		idle, abs = sessionRememberIdle, sessionRememberAbsolute
	}
	return now-s.Created > abs.Seconds() || now-s.Seen > idle.Seconds() || now < s.Created-300
}

// create returns the session token, its CSRF token and the cookie lifetime
// (0: a browser-session cookie).
func (st *sessionStore) create(user, pass string, remember bool) (token, csrf string, maxAge int) {
	token, csrf = randomToken(), randomToken()
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.unix()
	for h, s := range st.sessions {
		if s.expired(now) {
			delete(st.sessions, h)
		}
	}
	for len(st.sessions) >= maxSessions {
		oldest, at := "", now+1
		for h, s := range st.sessions {
			if s.Seen < at {
				oldest, at = h, s.Seen
			}
		}
		delete(st.sessions, oldest)
	}
	st.sessions[tokenHash(token)] = &session{Created: now, Seen: now, Remember: remember,
		CSRF: csrf, FP: st.fingerprint(user, pass), saved: now}
	st.save()
	if remember {
		maxAge = int(sessionRememberAbsolute.Seconds())
	}
	return token, csrf, maxAge
}

// check returns a copy of the session for this cookie value, or nil.
func (st *sessionStore) check(token, user, pass string) *session {
	if token == "" || len(token) > 200 {
		return nil
	}
	h := tokenHash(token)
	st.mu.Lock()
	defer st.mu.Unlock()
	s, ok := st.sessions[h]
	if !ok {
		return nil
	}
	now := st.unix()
	if s.expired(now) || !hmac.Equal([]byte(s.FP), []byte(st.fingerprint(user, pass))) {
		delete(st.sessions, h)
		st.save()
		return nil
	}
	if now > s.Seen {
		s.Seen = now
	}
	if now-s.saved > seenPersist.Seconds() {
		s.saved = now
		st.save()
	}
	c := *s
	return &c
}

func (st *sessionStore) revoke(token string) {
	if token == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.sessions[tokenHash(token)]; ok {
		delete(st.sessions, tokenHash(token))
		st.save()
	}
}

// ---------------------------------------------------------------- request checks

// crossSite is true when a browser says a POST did not come from the admin
// page itself. Clients that send neither header (scripts) pass.
func crossSite(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		return sfs != "same-origin" && sfs != "none"
	}
	origin, has := r.Header["Origin"]
	if !has {
		return false
	}
	o := ""
	if len(origin) > 0 {
		o = strings.TrimSpace(origin[0])
	}
	if o == "" || o == "null" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return true
	}
	host := strings.ToLower(u.Host)
	if host == strings.ToLower(r.Host) {
		return false
	}
	fwd := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]))
	return fwd == "" || host != fwd
}

// crossSiteRead is a GET another site's page makes in the background (an
// <img>, a script, a fetch). Following a link is fine: the SameSite=Strict
// cookie is not sent with it, so it lands on the login page.
func crossSiteRead(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") &&
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")), "navigate")
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")
}

func setSessionCookies(w http.ResponseWriter, r *http.Request, token, csrf string, maxAge int) {
	sec := isHTTPS(r)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		Secure: sec, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
	http.SetCookie(w, &http.Cookie{Name: csrfCookie, Value: csrf, Path: "/",
		Secure: sec, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func clearSessionCookies(w http.ResponseWriter, r *http.Request) {
	sec := isHTTPS(r)
	for _, n := range []string{sessionCookie, csrfCookie} {
		http.SetCookie(w, &http.Cookie{Name: n, Value: "", Path: "/", HttpOnly: n == sessionCookie,
			Secure: sec, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	}
}

func cookieValue(r *http.Request, name string) string {
	if c, err := r.Cookie(name); err == nil {
		return c.Value
	}
	return ""
}

// safeNext only allows a path on this site: never //host or /\host.
func safeNext(t string) string {
	t = strings.TrimSpace(t)
	if !strings.HasPrefix(t, "/") || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/\\") ||
		strings.ContainsAny(t, "\r\n\t\\") || len(t) > 500 {
		return "/"
	}
	return t
}

var loginCSP = func() string {
	m := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindSubmatch(loginPage)
	var body []byte
	if m != nil {
		body = m[1]
	}
	sum := sha256.Sum256(body)
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; " +
		"style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; " +
		"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
}()

// ---------------------------------------------------------------- the gate

type authVia string

const (
	viaNone     authVia = ""
	viaDisabled authVia = "disabled"
	viaSession  authVia = "session"
	viaBasic    authVia = "basic"
)

func (s *Server) loginDisabled() bool { return s.Cfg.LoginDisabled }

func (s *Server) tooMany(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	sendJSON(w, obj{"ok": false, "error": "too many failed logins - try again later",
		"message": "Too many wrong logins from this device. Wait 10 minutes and try again."}, 429)
}

// authenticate answers the request itself (login page, 401, 403, 429, the
// locked page) unless it may go on, and says how it was let in. Every route
// but /api/health, /login, /api/auth/login and the first-run wizard goes
// through here. POSTs must come from the admin page itself and, with a
// session, carry its CSRF token.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (authVia, *session) {
	post := r.Method == http.MethodPost
	if (post && crossSite(r)) || (!post && crossSiteRead(r)) {
		sendJSON(w, obj{"ok": false, "error": "cross-site request refused"}, 403)
		return viaNone, nil
	}
	if s.loginDisabled() {
		return viaDisabled, nil
	}
	if !s.PasswordUsable() {
		sendBytes(w, []byte(lockedPage), "text/html; charset=utf-8", 503, "")
		return viaNone, nil
	}
	token := cookieValue(r, sessionCookie)
	if token != "" {
		if sess := s.sessions.check(token, s.adminUser(), s.secret("admin_pass")); sess != nil {
			if post && !tokensEqual(r.Header.Get(csrfHeader), sess.CSRF) {
				sendJSON(w, obj{"ok": false, "error": "security token missing or out of date - reload the page"}, 403)
				return viaNone, nil
			}
			return viaSession, sess
		}
	}
	if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Basic ") {
		ip := remoteIP(r)
		if wait := s.lockout.blocked(ip, s.now()); wait > 0 {
			s.tooMany(w, wait)
			return viaNone, nil
		}
		good := false
		if dec, err := base64.StdEncoding.DecodeString(hdr[6:]); err == nil {
			user, pass, _ := strings.Cut(string(dec), ":")
			good = credentialsMatch(user, pass, s.adminUser(), s.secret("admin_pass"))
		}
		if good {
			s.lockout.ok(ip)
			return viaBasic, nil
		}
		s.lockout.fail(ip, s.now())
	}
	if token != "" {
		clearSessionCookies(w, r)
	}
	if r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/index.html" || r.URL.Path == "/setup") {
		w.Header().Set("Location", "/login?next="+url.QueryEscape(safeNext(r.URL.Path)))
		sendBytes(w, nil, "text/plain", 302, "")
		return viaNone, nil
	}
	// No WWW-Authenticate on purpose: that is what made browsers pop up their
	// own login box. The page sends people to /login instead.
	sendJSON(w, obj{"error": "login required", "login": true}, 401)
	return viaNone, nil
}

func (s *Server) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	via, _ := s.authenticate(w, r)
	return via != viaNone
}

func (s *Server) serveLogin(w http.ResponseWriter, r *http.Request) {
	if s.loginDisabled() {
		w.Header().Set("Location", "/")
		sendBytes(w, nil, "text/plain", 302, "")
		return
	}
	if !s.PasswordUsable() {
		if s.Wizard.Enabled && (localRequest(r) || s.setupCode() != "") {
			w.Header().Set("Location", "/setup")
			sendBytes(w, nil, "text/plain", 302, "")
			return
		}
		sendBytes(w, []byte(lockedPage), "text/html; charset=utf-8", 503, "")
		return
	}
	if t := cookieValue(r, sessionCookie); t != "" && s.sessions.check(t, s.adminUser(), s.secret("admin_pass")) != nil {
		w.Header().Set("Location", safeNext(r.URL.Query().Get("next")))
		sendBytes(w, nil, "text/plain", 302, "")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(loginPage)))
	h.Set("Cache-Control", "no-store")
	securityHeaders(h)
	h.Set("Content-Security-Policy", loginCSP)
	w.WriteHeader(200)
	_, _ = w.Write(loginPage)
}

// startSession logs this browser in (a fresh token every time).
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, remember bool) {
	s.sessions.revoke(cookieValue(r, sessionCookie))
	token, csrf, maxAge := s.sessions.create(s.adminUser(), s.secret("admin_pass"), remember)
	setSessionCookies(w, r, token, csrf, maxAge)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if crossSite(r) {
		sendJSON(w, obj{"ok": false, "message": "cross-site request refused"}, 403)
		return
	}
	if ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0])); ct != "application/json" {
		sendJSON(w, obj{"ok": false, "message": "send application/json"}, 415)
		return
	}
	if s.loginDisabled() {
		sendJSON(w, obj{"ok": true, "message": "login is turned off (DISABLE_LOGIN)"}, 200)
		return
	}
	if !s.PasswordUsable() {
		sendBytes(w, []byte(lockedPage), "text/html; charset=utf-8", 503, "")
		return
	}
	ip := remoteIP(r)
	if wait := s.lockout.blocked(ip, s.now()); wait > 0 {
		s.tooMany(w, wait)
		return
	}
	var req struct {
		User     any `json:"user"`
		Password any `json:"password"`
		Remember any `json:"remember"`
	}
	data := readBody(r, 8*1024)
	if data == nil || json.Unmarshal(data, &req) != nil {
		sendJSON(w, obj{"ok": false, "message": "invalid JSON"}, 400)
		return
	}
	user, uok := req.User.(string)
	pass, pok := req.Password.(string)
	if !uok || !pok || !credentialsMatch(strings.TrimSpace(user), pass, s.adminUser(), s.secret("admin_pass")) {
		s.lockout.fail(ip, s.now())
		s.log("Failed admin login from " + ip)
		sendJSON(w, obj{"ok": false, "message": "Wrong user name or password."}, 401)
		return
	}
	s.lockout.ok(ip)
	remember, _ := req.Remember.(bool)
	s.startSession(w, r, remember)
	s.log("Admin logged in from " + ip)
	sendJSON(w, obj{"ok": true, "user": s.adminUser()}, 200)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.sessions.revoke(cookieValue(r, sessionCookie))
	clearSessionCookies(w, r)
	sendJSON(w, obj{"ok": true}, 200)
}
