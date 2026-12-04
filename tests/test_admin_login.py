"""Admin WebUI login (admin_auth.py + admin_api.py): no popup, sessions,
CSRF, lockout, cross-site refusal, DISABLE_LOGIN."""
import base64
import http.client
import importlib
import json
import os
import shutil
import sys
import tempfile
import threading
import unittest
from http.server import ThreadingHTTPServer

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import admin_auth  # noqa: E402

PASSWORD = "lake-simcoe-sunrise-42"


class Clock:
    def __init__(self):
        self.t = 1_000_000.0

    def __call__(self):
        return self.t


class SessionStoreTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.path = os.path.join(self.dir, "admin_sessions.json")
        self.clock = Clock()

    def tearDown(self):
        shutil.rmtree(self.dir, ignore_errors=True)

    def test_session_round_trip_and_only_hash_stored(self):
        store = admin_auth.SessionStore(self.path, now=self.clock)
        token, csrf, max_age = store.create("admin", PASSWORD, False)
        self.assertIsNone(max_age)
        self.assertIsNotNone(store.check(token, "admin", PASSWORD))
        with open(self.path) as f:
            raw = f.read()
        self.assertNotIn(token, raw)
        self.assertEqual(oct(os.stat(self.path).st_mode & 0o777), "0o600")
        # Survives a restart
        again = admin_auth.SessionStore(self.path, now=self.clock)
        self.assertEqual(again.check(token, "admin", PASSWORD)["csrf"], csrf)

    def test_password_or_user_change_ends_sessions(self):
        store = admin_auth.SessionStore(self.path, now=self.clock)
        token, _, _ = store.create("admin", PASSWORD, False)
        self.assertIsNone(store.check(token, "admin", "a-new-password-1"))
        token, _, _ = store.create("admin", PASSWORD, False)
        self.assertIsNone(store.check(token, "someone", PASSWORD))

    def test_idle_and_absolute_expiry(self):
        store = admin_auth.SessionStore(self.path, now=self.clock)
        token, _, _ = store.create("admin", PASSWORD, False)
        self.clock.t += admin_auth.IDLE + 1
        self.assertIsNone(store.check(token, "admin", PASSWORD))
        token, _, _ = store.create("admin", PASSWORD, False)
        for _ in range(5):          # active all the time, still ends at ABSOLUTE
            self.clock.t += admin_auth.ABSOLUTE / 5
            store.check(token, "admin", PASSWORD)
        self.clock.t += 1
        self.assertIsNone(store.check(token, "admin", PASSWORD))
        token, _, max_age = store.create("admin", PASSWORD, True)
        self.assertEqual(max_age, admin_auth.REMEMBER_ABSOLUTE)
        self.clock.t += admin_auth.IDLE + 1
        self.assertIsNotNone(store.check(token, "admin", PASSWORD))

    def test_garbage_tokens(self):
        store = admin_auth.SessionStore(self.path, now=self.clock)
        for bad in ("", "x", "a" * 5000, None):
            self.assertIsNone(store.check(bad, "admin", PASSWORD))

    def test_limiter(self):
        lim = admin_auth.Limiter(now=self.clock)
        for _ in range(admin_auth.LOCKOUT_FAILURES - 1):
            lim.fail("1.2.3.4")
        self.assertEqual(lim.blocked("1.2.3.4"), 0)
        lim.fail("1.2.3.4")
        self.assertGreater(lim.blocked("1.2.3.4"), 0)
        self.assertEqual(lim.blocked("5.6.7.8"), 0)
        self.clock.t += admin_auth.LOCKOUT_WINDOW + 1
        self.assertEqual(lim.blocked("1.2.3.4"), 0)

    def test_helpers(self):
        self.assertTrue(admin_auth.credentials_match("admin", PASSWORD, "admin", PASSWORD))
        self.assertFalse(admin_auth.credentials_match("admin", PASSWORD + "x", "admin", PASSWORD))
        self.assertFalse(admin_auth.credentials_match("admin", "", "admin", ""))
        for bad in ("//evil.example", "/\\evil.example", "https://evil.example", "evil", "/a\r\nb"):
            self.assertEqual(admin_auth.safe_next(bad), "/")
        self.assertEqual(admin_auth.safe_next("/setup"), "/setup")
        self.assertTrue(admin_auth.cross_site({"Sec-Fetch-Site": "cross-site"}))
        self.assertTrue(admin_auth.cross_site({"Sec-Fetch-Site": "same-site"}))
        self.assertFalse(admin_auth.cross_site({"Sec-Fetch-Site": "same-origin"}))
        self.assertTrue(admin_auth.cross_site({"Origin": "http://evil.example", "Host": "cam:9999"}))
        self.assertTrue(admin_auth.cross_site({"Origin": "null", "Host": "cam:9999"}))
        self.assertFalse(admin_auth.cross_site({"Origin": "http://cam:9999", "Host": "cam:9999"}))
        self.assertFalse(admin_auth.cross_site({"Origin": "https://cam.example",
                                                "Host": "10.0.0.5:9999", "X-Forwarded-Host": "cam.example"}))
        self.assertFalse(admin_auth.cross_site({}))
        self.assertTrue(admin_auth.login_disabled(lambda k: "TRUE"))
        for v in ("", "1", "yes", "false", None):
            self.assertFalse(admin_auth.login_disabled(lambda k, v=v: v))


class ServerTest(unittest.TestCase):
    disable = ""

    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        cls.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = cls.dir
        os.environ["ADMIN_USER"] = "admin"
        os.environ["ADMIN_PASS"] = PASSWORD
        os.environ["DISABLE_LOGIN"] = cls.disable
        for m in ("secrets_store", "admin_api"):
            sys.modules.pop(m, None)
        cls.api = importlib.import_module("admin_api")
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), cls.api.AdminHandler)
        cls.port = cls.server.server_address[1]
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()
        os.environ.clear()
        os.environ.update(cls.env_backup)
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        self.api.LOGIN_LIMITER.hits.clear()
        self.api.LOGIN_LIMITER.until.clear()

    def req(self, method, path, body=None, headers=None):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)
        h = {"Host": f"127.0.0.1:{self.port}"}
        h.update(headers or {})
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            h.setdefault("Content-Type", "application/json")
        conn.request(method, path, body=data, headers=h)
        r = conn.getresponse()
        raw = r.read()
        conn.close()
        try:
            j = json.loads(raw)
        except ValueError:
            j = None
        return r, raw, j

    def login(self, remember=False):
        r, _, j = self.req("POST", "/api/auth/login",
                           {"user": "admin", "password": PASSWORD, "remember": remember},
                           {"Origin": f"http://127.0.0.1:{self.port}"})
        self.assertEqual(r.status, 200, j)
        cookies = {}
        for c in r.headers.get_all("Set-Cookie"):
            name, _, rest = c.partition("=")
            cookies[name] = rest.split(";")[0]
            self.assertIn("SameSite=Strict", c)
            if name == admin_auth.SESSION_COOKIE:
                self.assertIn("HttpOnly", c)
        return cookies


class LoginTest(ServerTest):
    def cookie_header(self, cookies):
        return "; ".join(f"{k}={v}" for k, v in cookies.items())

    def test_no_popup_and_redirect_to_login(self):
        r, _, j = self.req("GET", "/api/status")
        self.assertEqual(r.status, 401)
        self.assertIsNone(r.getheader("WWW-Authenticate"))
        self.assertTrue(j["login"])
        r, _, _ = self.req("GET", "/")
        self.assertEqual(r.status, 302)
        self.assertEqual(r.getheader("Location"), "/login?next=/")
        r, raw, _ = self.req("GET", "/login")
        self.assertEqual(r.status, 200)
        self.assertIn(b"Log in", raw)
        self.assertIn("script-src 'sha256-", r.getheader("Content-Security-Policy"))
        r, _, j = self.req("GET", "/api/health")
        self.assertEqual(r.status, 200)

    def test_every_route_needs_login(self):
        for path in ("/index.html", "/api/secrets", "/api/config", "/api/preview/snapshot",
                     "/api/preview/stream", "/api/overlay/weather", "/api/logs?name=ffmpeg",
                     "/api/auth/session", "/api/ads/image?slot=topleft&mode=DAY&name=x.png",
                     "/api/nope", "//api/status", "/api/status/../secrets"):
            r, _, _ = self.req("GET", path)
            self.assertIn(r.status, (302, 401), path)
        for path in ("/api/secrets", "/api/stream/stop", "/api/auth/logout", "/api/nope"):
            r, _, _ = self.req("POST", path, {})
            self.assertEqual(r.status, 401, path)

    def test_session_and_csrf(self):
        cookies = self.login()
        ch = self.cookie_header(cookies)
        r, _, j = self.req("GET", "/api/auth/session", headers={"Cookie": ch})
        self.assertEqual(r.status, 200)
        self.assertEqual(j["via"], "session")
        # POST without the CSRF token is refused, with it accepted
        r, _, j = self.req("POST", "/api/preview/stop", {}, {"Cookie": ch})
        self.assertEqual(r.status, 403)
        r, _, j = self.req("POST", "/api/preview/stop", {},
                           {"Cookie": ch, "X-CSRF-Token": "wrong"})
        self.assertEqual(r.status, 403)
        r, _, j = self.req("POST", "/api/preview/stop", {},
                           {"Cookie": ch, "X-CSRF-Token": cookies[admin_auth.CSRF_COOKIE]})
        self.assertEqual(r.status, 200, j)
        # Cross-site POST is refused even with a valid token
        r, _, _ = self.req("POST", "/api/preview/stop", {},
                           {"Cookie": ch, "X-CSRF-Token": cookies[admin_auth.CSRF_COOKIE],
                            "Sec-Fetch-Site": "cross-site"})
        self.assertEqual(r.status, 403)
        # Logout ends the session
        r, _, _ = self.req("POST", "/api/auth/logout", {},
                           {"Cookie": ch, "X-CSRF-Token": cookies[admin_auth.CSRF_COOKIE]})
        self.assertEqual(r.status, 200)
        r, _, _ = self.req("GET", "/api/status", headers={"Cookie": ch})
        self.assertEqual(r.status, 401)

    def test_cross_site_reads_refused(self):
        basic = "Basic " + base64.b64encode(f"admin:{PASSWORD}".encode()).decode()
        r, _, _ = self.req("GET", "/api/preview/snapshot", headers={
            "Authorization": basic, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"})
        self.assertEqual(r.status, 403)
        r, _, _ = self.req("GET", "/api/auth/session", headers={
            "Authorization": basic, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"})
        self.assertEqual(r.status, 200)

    def test_forged_cookie_rejected(self):
        r, _, _ = self.req("GET", "/api/status",
                           headers={"Cookie": f"{admin_auth.SESSION_COOKIE}=forged-token-value"})
        self.assertEqual(r.status, 401)

    def test_wrong_password_and_lockout(self):
        origin = {"Origin": f"http://127.0.0.1:{self.port}"}
        r, _, j = self.req("POST", "/api/auth/login", {"user": "admin", "password": "nope"}, origin)
        self.assertEqual(r.status, 401)
        self.assertFalse(j["ok"])
        self.assertIsNone(r.getheader("Set-Cookie"))
        r, _, _ = self.req("POST", "/api/auth/login", {"user": "root", "password": PASSWORD}, origin)
        self.assertEqual(r.status, 401)
        r, _, _ = self.req("POST", "/api/auth/login", {"user": ["admin"], "password": {"x": 1}}, origin)
        self.assertEqual(r.status, 401)
        for _ in range(admin_auth.LOCKOUT_FAILURES):
            self.req("POST", "/api/auth/login", {"user": "admin", "password": "nope"}, origin)
        # Locked out: even the right password is refused now
        r, _, _ = self.req("POST", "/api/auth/login", {"user": "admin", "password": PASSWORD}, origin)
        self.assertEqual(r.status, 429)
        self.assertIsNotNone(r.getheader("Retry-After"))
        # Basic auth shares the lockout
        basic = "Basic " + base64.b64encode(f"admin:{PASSWORD}".encode()).decode()
        r, _, _ = self.req("GET", "/api/status", headers={"Authorization": basic})
        self.assertEqual(r.status, 429)

    def test_login_refuses_cross_site_and_forms(self):
        r, _, _ = self.req("POST", "/api/auth/login", {"user": "admin", "password": PASSWORD},
                           {"Origin": "http://evil.example"})
        self.assertEqual(r.status, 403)
        r, _, _ = self.req("POST", "/api/auth/login", {"user": "admin", "password": PASSWORD},
                           {"Content-Type": "application/x-www-form-urlencoded"})
        self.assertEqual(r.status, 415)

    def test_basic_auth_still_works_for_scripts(self):
        basic = "Basic " + base64.b64encode(f"admin:{PASSWORD}".encode()).decode()
        r, _, j = self.req("GET", "/api/auth/session", headers={"Authorization": basic})
        self.assertEqual(r.status, 200)
        self.assertEqual(j["via"], "basic")
        r, _, _ = self.req("GET", "/api/status", headers={
            "Authorization": "Basic " + base64.b64encode(b"admin:wrong").decode()})
        self.assertEqual(r.status, 401)
        self.assertIsNone(r.getheader("WWW-Authenticate"))
        # A browser with cached Basic credentials cannot be used cross-site
        r, _, _ = self.req("POST", "/api/preview/stop", {},
                           {"Authorization": basic, "Origin": "http://evil.example"})
        self.assertEqual(r.status, 403)

    def test_password_change_logs_out_others_keeps_this_browser(self):
        a = self.login()
        b = self.login(remember=True)
        r, _, j = self.req("POST", "/api/secrets", {"name": "admin_pass", "value": "brand-new-password-99"},
                           {"Cookie": self.cookie_header(a), "X-CSRF-Token": a[admin_auth.CSRF_COOKIE]})
        try:
            self.assertEqual(r.status, 200, j)
            fresh = {}
            for c in r.headers.get_all("Set-Cookie") or []:
                name, _, rest = c.partition("=")
                fresh[name] = rest.split(";")[0]
            self.assertIn(admin_auth.SESSION_COOKIE, fresh)
            r, _, _ = self.req("GET", "/api/status", headers={"Cookie": self.cookie_header(b)})
            self.assertEqual(r.status, 401)
            r, _, _ = self.req("GET", "/api/auth/session", headers={"Cookie": self.cookie_header(fresh)})
            self.assertEqual(r.status, 200)
        finally:
            self.api.secrets_store.set_secret("admin_pass", PASSWORD)


class LoginDisabledTest(ServerTest):
    disable = "true"

    def test_open_but_still_no_cross_site_posts(self):
        r, _, j = self.req("GET", "/api/auth/session")
        self.assertEqual(r.status, 200)
        self.assertTrue(j["login_disabled"])
        r, _, _ = self.req("GET", "/login")
        self.assertEqual(r.status, 302)
        r, _, _ = self.req("POST", "/api/preview/stop", {}, {"Origin": "http://evil.example"})
        self.assertEqual(r.status, 403)


if __name__ == "__main__":
    unittest.main()
