package admin

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// browser sends a request with the given cookies and headers.
func browser(t *testing.T, h http.Handler, method, path, body string, cookies map[string]string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "cam:9999"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func cookiesOf(rec *httptest.ResponseRecorder) map[string]string {
	out := map[string]string{}
	for _, c := range rec.Result().Cookies() {
		out[c.Name] = c.Value
	}
	return out
}

func loginAs(t *testing.T, h http.Handler, remember bool) map[string]string {
	t.Helper()
	body := `{"user":"cam_admin","password":"` + pass + `","remember":` + map[bool]string{true: "true", false: "false"}[remember] + `}`
	rec := browser(t, h, "POST", "/api/auth/login", body, nil, map[string]string{"Origin": "http://cam:9999"})
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.SameSite != http.SameSiteStrictMode {
			t.Fatalf("%s is not SameSite=Strict", c.Name)
		}
		if c.Name == sessionCookie && !c.HttpOnly {
			t.Fatal("session cookie is readable by scripts")
		}
	}
	c := cookiesOf(rec)
	if c[sessionCookie] == "" || c[csrfCookie] == "" {
		t.Fatalf("no session cookies: %v", c)
	}
	return c
}

func TestLoginPageInsteadOfPopup(t *testing.T) {
	_, _, h := newServer(t, pass)
	rec := browser(t, h, "GET", "/", "", nil, nil)
	if rec.Code != 302 || rec.Header().Get("Location") != "/login?next=%2F" {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = browser(t, h, "GET", "/login", "", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Log in") ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'sha256-") {
		t.Fatalf("%d %s", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
	for _, p := range []string{"/index.html", "/api/status", "/api/secrets", "/api/preview/snapshot", "/api/preview/stream",
		"/api/overlay/weather", "/api/logs?name=ffmpeg", "/api/auth/session", "/api/ads/image?slot=topleft&mode=DAY&name=x.png",
		"/api/nope", "//api/status", "/api/status/../secrets"} {
		rec := browser(t, h, "GET", p, "", nil, nil)
		if rec.Code != 401 && rec.Code != 302 {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
		if rec.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("GET %s asks for a popup", p)
		}
	}
	for _, p := range []string{"/api/secrets", "/api/stream/stop", "/api/auth/logout", "/api/nope"} {
		if rec := browser(t, h, "POST", p, "{}", nil, nil); rec.Code != 401 {
			t.Errorf("POST %s: %d", p, rec.Code)
		}
	}
	if rec := browser(t, h, "PUT", "/api/secrets", "{}", nil, nil); rec.Code != 405 {
		t.Errorf("PUT: %d", rec.Code)
	}
}

func TestSessionCSRFAndLogout(t *testing.T) {
	s, _, h := newServer(t, pass)
	c := loginAs(t, h, false)
	if rec := browser(t, h, "GET", "/api/auth/session", "", c, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"via":"session"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// The sessions file holds only hashes.
	data, _ := os.ReadFile(filepath.Join(s.Dir, sessionsFile))
	if strings.Contains(string(data), c[sessionCookie]) || !strings.Contains(string(data), tokenHash(c[sessionCookie])) {
		t.Fatal("sessions file must keep only the token hash")
	}
	if fi, err := os.Stat(filepath.Join(s.Dir, sessionsFile)); err != nil || (fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("sessions file mode: %v %v", fi, err)
	}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", c, nil); rec.Code != 403 {
		t.Fatalf("no CSRF token: %d", rec.Code)
	}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", c, map[string]string{csrfHeader: "wrong"}); rec.Code != 403 {
		t.Fatalf("wrong CSRF token: %d", rec.Code)
	}
	good := map[string]string{csrfHeader: c[csrfCookie]}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", c, good); rec.Code != 200 {
		t.Fatalf("with token: %d %s", rec.Code, rec.Body.String())
	}
	cross := map[string]string{csrfHeader: c[csrfCookie], "Sec-Fetch-Site": "cross-site"}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", c, cross); rec.Code != 403 {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", c, map[string]string{csrfHeader: c[csrfCookie], "Origin": "http://evil.example"}); rec.Code != 403 {
		t.Fatalf("foreign origin: %d", rec.Code)
	}
	// A restart keeps the session (same file).
	s2 := &Server{Cfg: s.Cfg, Dir: s.Dir, Secrets: s.Secrets}
	s2.init(nil)
	if s2.sessions.check(c[sessionCookie], "cam_admin", pass) == nil {
		t.Fatal("session lost on restart")
	}
	if rec := browser(t, h, "POST", "/api/auth/logout", "{}", c, good); rec.Code != 200 {
		t.Fatalf("logout: %d", rec.Code)
	}
	if rec := browser(t, h, "GET", "/api/status", "", c, nil); rec.Code != 401 {
		t.Fatalf("after logout: %d", rec.Code)
	}
	if rec := browser(t, h, "GET", "/api/status", "", map[string]string{sessionCookie: "forged"}, nil); rec.Code != 401 {
		t.Fatalf("forged cookie: %d", rec.Code)
	}
}

func TestLoginFailuresLockOut(t *testing.T) {
	_, _, h := newServer(t, pass)
	o := map[string]string{"Origin": "http://cam:9999"}
	for _, body := range []string{`{"user":"cam_admin","password":"nope"}`, `{"user":"root","password":"` + pass + `"}`,
		`{"user":["cam_admin"],"password":{"x":1}}`} {
		rec := browser(t, h, "POST", "/api/auth/login", body, nil, o)
		if rec.Code != 401 || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("%s: %d", body, rec.Code)
		}
	}
	if rec := browser(t, h, "POST", "/api/auth/login", `{"user":"cam_admin","password":"`+pass+`"}`, nil,
		map[string]string{"Origin": "http://evil.example"}); rec.Code != 403 {
		t.Fatalf("cross-site login: %d", rec.Code)
	}
	req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader("user=cam_admin"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 415 {
		t.Fatalf("form post: %d", rec.Code)
	}
	for i := 0; i < lockoutFailures; i++ {
		browser(t, h, "POST", "/api/auth/login", `{"user":"cam_admin","password":"nope"}`, nil, o)
	}
	rec = browser(t, h, "POST", "/api/auth/login", `{"user":"cam_admin","password":"`+pass+`"}`, nil, o)
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("locked: %d", rec.Code)
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("cam_admin:"+pass))
	if rec := browser(t, h, "GET", "/api/status", "", nil, map[string]string{"Authorization": basic}); rec.Code != 429 {
		t.Fatalf("basic shares the lockout: %d", rec.Code)
	}
}

func TestBasicStillWorksForScriptsButNotCrossSite(t *testing.T) {
	_, _, h := newServer(t, pass)
	basic := map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("cam_admin:"+pass))}
	if rec := browser(t, h, "GET", "/api/auth/session", "", nil, basic); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"via":"basic"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	cross := map[string]string{"Authorization": basic["Authorization"], "Origin": "http://evil.example"}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", nil, cross); rec.Code != 403 {
		t.Fatalf("cached Basic used cross-site: %d", rec.Code)
	}
	img := map[string]string{"Authorization": basic["Authorization"], "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}
	if rec := browser(t, h, "GET", "/api/preview/snapshot", "", nil, img); rec.Code != 403 {
		t.Fatalf("cross-site image: %d", rec.Code)
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	_, _, h := newServer(t, pass)
	a, b := loginAs(t, h, false), loginAs(t, h, true)
	rec := browser(t, h, "POST", "/api/secrets", `{"name":"admin_pass","value":"brand-new-password-99"}`, a,
		map[string]string{csrfHeader: a[csrfCookie]})
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	fresh := cookiesOf(rec)
	if rec := browser(t, h, "GET", "/api/status", "", b, nil); rec.Code != 401 {
		t.Fatalf("other device still in: %d", rec.Code)
	}
	if rec := browser(t, h, "GET", "/api/auth/session", "", fresh, nil); rec.Code != 200 {
		t.Fatalf("this browser logged out: %d", rec.Code)
	}
}

func TestSessionExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	st := newSessionStore(filepath.Join(t.TempDir(), sessionsFile), func() time.Time { return now })
	tok, _, maxAge := st.create("u", "p", false)
	if maxAge != 0 {
		t.Fatal("browser-session cookie expected")
	}
	now = now.Add(sessionIdle + time.Second)
	if st.check(tok, "u", "p") != nil {
		t.Fatal("idle session still valid")
	}
	tok, _, _ = st.create("u", "p", false)
	for i := 0; i < 5; i++ {
		now = now.Add(sessionAbsolute / 5)
		st.check(tok, "u", "p")
	}
	now = now.Add(time.Second)
	if st.check(tok, "u", "p") != nil {
		t.Fatal("session outlived its absolute limit")
	}
	tok, _, _ = st.create("u", "p", true)
	now = now.Add(sessionIdle + time.Second)
	if st.check(tok, "u", "p") == nil {
		t.Fatal("remembered session ended early")
	}
	if st.check(tok, "u", "other") != nil || st.check(tok, "u", "p") != nil {
		t.Fatal("password change must end the session for good")
	}
}

func TestDisableLogin(t *testing.T) {
	s, _, _ := newServer(t, pass)
	s.Cfg.LoginDisabled = true
	h := http.HandlerFunc(s.serve)
	if rec := browser(t, h, "GET", "/api/auth/session", "", nil, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"login_disabled":true`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := browser(t, h, "POST", "/api/preview/stop", "{}", nil, map[string]string{"Origin": "http://evil.example"}); rec.Code != 403 {
		t.Fatalf("cross-site with login off: %d", rec.Code)
	}
	for v, want := range map[string]bool{"true": true, "TRUE": true, "1": false, "yes": false, "": false, "false": false} {
		if LoginDisabled(func(string) string { return v }) != want {
			t.Errorf("DISABLE_LOGIN=%q", v)
		}
	}
}

func TestSafeNextAndCrossSite(t *testing.T) {
	for _, bad := range []string{"//evil.example", "/\\evil.example", "https://evil.example", "evil", "/a\r\nb"} {
		if safeNext(bad) != "/" {
			t.Errorf("safeNext(%q)", bad)
		}
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Host = "10.0.0.5:9999"
	r.Header.Set("Origin", "https://cam.example")
	r.Header.Set("X-Forwarded-Host", "cam.example")
	if crossSite(r) {
		t.Fatal("reverse proxy origin refused")
	}
	r.Header.Del("X-Forwarded-Host")
	if !crossSite(r) {
		t.Fatal("foreign origin allowed")
	}
}

func TestWizardLoginStartsSession(t *testing.T) {
	s, _, h := newServer(t, "")
	s.Wizard.Enabled = true
	rec := local(t, h, "POST", "/api/setup/password", `{"password":"lake-simcoe-2026"}`, true, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	c := cookiesOf(rec)
	if c[sessionCookie] == "" || c[csrfCookie] == "" {
		t.Fatal("creating the login should log this browser in")
	}
	withSession := func(r *http.Request) {
		for k, v := range c {
			r.AddCookie(&http.Cookie{Name: k, Value: v})
		}
	}
	if rec := local(t, h, "GET", "/setup", "", true, withSession); rec.Code != 200 {
		t.Fatalf("wizard with session: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/encoders", `{}`, true, withSession); rec.Code != 403 {
		t.Fatalf("wizard POST without CSRF: %d", rec.Code)
	}
	// Without a session the wizard page now goes to the login page.
	if rec := local(t, h, "GET", "/setup", "", true, nil); rec.Code != 302 || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("wizard without session: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestLoginPageLinksToTheResetGuide(t *testing.T) {
	const link = `/docs/reset-password.md"`
	if !bytes.Contains(loginPageRaw, []byte(link)) {
		t.Fatal("login.html lost its link to docs/reset-password.md")
	}
	for _, kind := range []string{"windows", "linux", "docker"} {
		page := loginPageFor(loginPageRaw, kind)
		if !bytes.Contains(page, []byte(`/docs/reset-password.md#`+kind+`"`)) {
			t.Errorf("%s: link does not point at #%s", kind, kind)
		}
		if bytes.Contains(page, []byte(link)) {
			t.Errorf("%s: plain link left behind", kind)
		}
	}
	if !bytes.Equal(loginPageFor(loginPageRaw, ""), loginPageRaw) {
		t.Error("unknown install kind should leave the page alone")
	}
	// The guide has the heading each link jumps to.
	guide, err := os.ReadFile("../../docs/reset-password.md")
	if err != nil {
		t.Fatal(err)
	}
	// A Windows checkout can turn the line ends into CRLF
	guide = bytes.ReplaceAll(guide, []byte("\r\n"), []byte("\n"))
	for _, h := range []string{"\n## Windows\n", "\n## Linux\n", "\n## Docker\n"} {
		if !bytes.Contains(guide, []byte(h)) {
			t.Errorf("docs/reset-password.md has no %q heading", strings.TrimSpace(h))
		}
	}
}
