package admin

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupCodeLetsAnotherDeviceCreateTheLogin(t *testing.T) {
	s, _, h := newServer(t, "")
	s.Wizard.Enabled = true
	code, err := EnsureSetupCode(s.Dir)
	if err != nil || len(code) != 10 {
		t.Fatalf("code %q %v", code, err)
	}
	if again, _ := EnsureSetupCode(s.Dir); again != code {
		t.Fatal("code changed on the second call")
	}
	// "/" from a phone goes to the wizard, which asks for the code.
	if rec := local(t, h, "GET", "/", "", false, nil); rec.Code != 302 || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("redirect: %d %v", rec.Code, rec.Header())
	}
	if rec := local(t, h, "GET", "/setup", "", false, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Enter your setup code") {
		t.Fatalf("code page: %d", rec.Code)
	}
	// No cookie: the API stays shut.
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"0123456789ab"}`, false, nil); rec.Code != 503 {
		t.Fatalf("password without code: %d", rec.Code)
	}
	if rec := local(t, h, "GET", "/setup?code=WRONGWRONG", "", false, nil); rec.Code != 403 {
		t.Fatalf("wrong code: %d", rec.Code)
	}
	// Typed in lower case with the dash: accepted, cookie set, code dropped from the URL.
	rec := local(t, h, "GET", "/setup?code="+strings.ToLower(FormatSetupCode(code)), "", false, nil)
	if rec.Code != 302 || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("right code: %d %v", rec.Code, rec.Header())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie %+v", cookies)
	}
	withCookie := func(r *http.Request) { r.AddCookie(cookies[0]) }
	if rec := local(t, h, "GET", "/setup", "", false, withCookie); rec.Code != 200 || !strings.Contains(rec.Body.String(), "VantageCam Live setup") {
		t.Fatalf("wizard with cookie: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/apply", `{}`, false, withCookie); rec.Code != 401 {
		t.Fatalf("apply before login: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/password", `{"user":"bob","password":"lake-simcoe-2026"}`, false, withCookie); rec.Code != 200 {
		t.Fatalf("set password: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(s.Dir, SetupCodeFile)); !os.IsNotExist(err) {
		t.Fatal("setup code not removed after the login was created")
	}
	// The cookie is worthless now; the login applies.
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"another-password"}`, false, withCookie); rec.Code != 401 {
		t.Fatalf("cookie after login: %d", rec.Code)
	}
}

func TestSetupCodeWrongGuessesLockOut(t *testing.T) {
	s, _, h := newServer(t, "")
	s.Wizard.Enabled = true
	code, _ := EnsureSetupCode(s.Dir)
	for i := 0; i < lockoutFailures; i++ {
		local(t, h, "GET", "/setup?code=AAAAAAAAAA", "", false, nil)
	}
	if rec := local(t, h, "GET", "/setup?code="+code, "", false, nil); rec.Code != 429 {
		t.Fatalf("after %d wrong codes: %d", lockoutFailures, rec.Code)
	}
}

func TestNoSetupCodeKeepsWindowsBehaviour(t *testing.T) {
	s, _, h := newServer(t, "")
	s.Wizard.Enabled = true
	if rec := local(t, h, "GET", "/setup?code=ABCDEFGHJK", "", false, nil); rec.Code != 503 {
		t.Fatalf("no code file: %d", rec.Code)
	}
	if rec := local(t, h, "GET", "/", "", false, nil); rec.Code == 302 {
		t.Fatal("remote / redirected without a setup code")
	}
}
