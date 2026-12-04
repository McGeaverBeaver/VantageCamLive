#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Admin WebUI login: sessions, CSRF tokens, failed-login lockout.

The Go port (internal/admin/auth.go) follows the same rules and reads and
writes the same admin_sessions.json, so the two versions behave alike.

How a browser logs in:
  1. GET /login serves the login page (no auth needed).
  2. POST /api/auth/login with {"user", "password", "remember"} as JSON.
     The server compares both in constant time, counts failures per client
     address (10 wrong tries in 10 minutes block that address for 10 minutes)
     and on success creates a session:
       - vcl_session: a random 256-bit token, HttpOnly, SameSite=Strict,
         Secure when the request came over HTTPS. Only its SHA-256 is stored,
         so the sessions file cannot be replayed.
       - vcl_csrf: a second random token the page's script reads and sends
         back as X-CSRF-Token on every POST (synchronizer token, checked
         against the session, not against the cookie).
  3. Every other route needs a valid session (or HTTP Basic credentials, for
     scripts - no popup is ever asked for). Sessions end after 12 hours idle
     / 24 hours total, or 14 days idle / 30 days total with "Keep me signed
     in", on logout, and the moment the user name or password changes.

Cross-site requests: every POST must come from the admin page itself
(Sec-Fetch-Site same-origin, or a matching Origin), on top of the CSRF token.

DISABLE_LOGIN=true is the only way to switch the login off.
"""

import hashlib
import hmac
import json
import os
import secrets
import threading
import time
from urllib.parse import urlparse

SESSION_COOKIE = "vcl_session"
CSRF_COOKIE = "vcl_csrf"
CSRF_HEADER = "X-CSRF-Token"
SESSIONS_FILE = "admin_sessions.json"

IDLE = 12 * 3600
ABSOLUTE = 24 * 3600
REMEMBER_IDLE = 14 * 86400
REMEMBER_ABSOLUTE = 30 * 86400
MAX_SESSIONS = 50
SEEN_PERSIST = 600          # write last-seen to disk at most this often

LOCKOUT_FAILURES = 10
LOCKOUT_WINDOW = 600


def login_disabled(getenv=os.getenv):
    """True only when DISABLE_LOGIN is exactly true (any case)."""
    return (getenv("DISABLE_LOGIN") or "").strip().lower() == "true"


def _digest(s):
    return hashlib.sha256((s or "").encode("utf-8", "surrogatepass")).digest()


def credentials_match(user, password, want_user, want_pass):
    """Constant-time check that does not leak either value's length."""
    if not want_pass:
        return False
    user_ok = hmac.compare_digest(_digest(user), _digest(want_user))
    pass_ok = hmac.compare_digest(_digest(password), _digest(want_pass))
    return user_ok and pass_ok


def tokens_equal(given, want):
    return bool(given) and bool(want) and hmac.compare_digest(_digest(given), _digest(want))


def token_hash(token):
    return hashlib.sha256(token.encode("utf-8", "surrogatepass")).hexdigest()


# ------------------------------------------------------------------ lockout

class Limiter:
    """Blocks an address for LOCKOUT_WINDOW after LOCKOUT_FAILURES wrong
    logins within LOCKOUT_WINDOW."""

    def __init__(self, now=time.time):
        self.now = now
        self.lock = threading.Lock()
        self.hits = {}
        self.until = {}

    def blocked(self, ip):
        """Seconds the address must still wait (0 = free)."""
        with self.lock:
            t = self.until.get(ip)
            if t is not None:
                left = t - self.now()
                if left > 0:
                    return left
                del self.until[ip]
            return 0

    def fail(self, ip):
        with self.lock:
            now = self.now()
            keep = [t for t in self.hits.get(ip, []) if now - t < LOCKOUT_WINDOW]
            keep.append(now)
            if len(keep) >= LOCKOUT_FAILURES:
                self.until[ip] = now + LOCKOUT_WINDOW
                keep = []
            self.hits[ip] = keep
            if len(self.hits) > 10000:      # never grow without bound
                self.hits = {}
            if len(self.until) > 10000:
                self.until = {k: v for k, v in self.until.items() if v > now}

    def ok(self, ip):
        with self.lock:
            self.hits.pop(ip, None)


# ------------------------------------------------------------------ sessions

class SessionStore:
    def __init__(self, path, now=time.time):
        self.path = path
        self.now = now
        self.lock = threading.Lock()
        self.key = b""
        self.sessions = {}
        self._load()

    def _load(self):
        data = {}
        try:
            with open(self.path, "r", encoding="utf-8") as f:
                data = json.load(f)
        except (OSError, ValueError):
            data = {}
        if not isinstance(data, dict):
            data = {}
        try:
            self.key = bytes.fromhex(str(data.get("key", "")))
        except ValueError:
            self.key = b""
        if len(self.key) != 32:
            self.key = secrets.token_bytes(32)
            data = {}
        raw = data.get("sessions")
        self.sessions = {}
        if isinstance(raw, dict):
            for k, v in raw.items():
                if (isinstance(k, str) and len(k) == 64 and isinstance(v, dict)
                        and isinstance(v.get("csrf"), str) and isinstance(v.get("fp"), str)):
                    try:
                        self.sessions[k] = {
                            "created": float(v.get("created", 0)),
                            "seen": float(v.get("seen", 0)),
                            "remember": bool(v.get("remember")),
                            "csrf": v["csrf"],
                            "fp": v["fp"],
                        }
                        self.sessions[k]["saved"] = self.sessions[k]["seen"]
                    except (TypeError, ValueError):
                        pass

    def _save(self):
        doc = {"version": 1, "key": self.key.hex(), "sessions": {
            k: {"created": int(v["created"]), "seen": int(v["seen"]), "remember": v["remember"],
                "csrf": v["csrf"], "fp": v["fp"]}
            for k, v in self.sessions.items()}}
        tmp = self.path + ".tmp"
        try:
            os.makedirs(os.path.dirname(self.path) or ".", exist_ok=True)
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as f:
                json.dump(doc, f)
            os.chmod(tmp, 0o600)
            os.replace(tmp, self.path)
        except OSError:
            # Sessions still work from memory; they just won't survive a restart.
            try:
                os.remove(tmp)
            except OSError:
                pass

    def fingerprint(self, user, password):
        msg = (user or "").encode("utf-8", "surrogatepass") + b"\0" + \
              (password or "").encode("utf-8", "surrogatepass")
        return hmac.new(self.key, msg, hashlib.sha256).hexdigest()

    @staticmethod
    def _limits(sess):
        if sess["remember"]:
            return REMEMBER_IDLE, REMEMBER_ABSOLUTE
        return IDLE, ABSOLUTE

    def _expired(self, sess, now):
        idle, absolute = self._limits(sess)
        return now - sess["created"] > absolute or now - sess["seen"] > idle or now < sess["created"] - 300

    def create(self, user, password, remember):
        """Returns (token, csrf, max_age). max_age is None for a browser-session cookie."""
        token = secrets.token_urlsafe(32)
        csrf = secrets.token_urlsafe(32)
        with self.lock:
            now = self.now()
            for k in [k for k, v in self.sessions.items() if self._expired(v, now)]:
                del self.sessions[k]
            while len(self.sessions) >= MAX_SESSIONS:
                oldest = min(self.sessions, key=lambda k: self.sessions[k]["seen"])
                del self.sessions[oldest]
            self.sessions[token_hash(token)] = {
                "created": now, "seen": now, "remember": bool(remember),
                "csrf": csrf, "fp": self.fingerprint(user, password), "saved": now,
            }
            self._save()
        return token, csrf, (REMEMBER_ABSOLUTE if remember else None)

    def check(self, token, user, password):
        """The session for this cookie value, or None. Refreshes last-seen."""
        if not token or len(token) > 200:
            return None
        key = token_hash(token)
        with self.lock:
            sess = self.sessions.get(key)
            if sess is None:
                return None
            now = self.now()
            if self._expired(sess, now) or not hmac.compare_digest(
                    sess["fp"], self.fingerprint(user, password)):
                del self.sessions[key]
                self._save()
                return None
            sess["seen"] = max(sess["seen"], now)
            if now - sess.get("saved", 0) > SEEN_PERSIST:
                sess["saved"] = now
                self._save()
            return dict(sess)

    def revoke(self, token):
        if not token:
            return
        with self.lock:
            if self.sessions.pop(token_hash(token), None) is not None:
                self._save()

    def revoke_all(self):
        with self.lock:
            self.sessions = {}
            self._save()


# ------------------------------------------------------------------ request helpers

def parse_cookies(header):
    """Cookie header -> dict (first value wins). Never raises."""
    out = {}
    for part in (header or "").split(";"):
        name, sep, value = part.strip().partition("=")
        if sep and name and name not in out:
            out[name] = value.strip().strip('"')
    return out


def cross_site(headers):
    """True when a browser says the request did not come from the admin page
    itself. Non-browser clients (no Origin, no Sec-Fetch-Site) pass."""
    sfs = (headers.get("Sec-Fetch-Site") or "").strip().lower()
    if sfs:
        return sfs not in ("same-origin", "none")
    origin = headers.get("Origin")
    if origin is None:
        return False
    origin = origin.strip()
    if not origin or origin == "null":
        return True
    o = urlparse(origin)
    if o.scheme not in ("http", "https") or not o.netloc:
        return True
    allowed = set()
    for h in (headers.get("Host"), (headers.get("X-Forwarded-Host") or "").split(",")[0]):
        h = (h or "").strip().lower()
        if h:
            allowed.add(h)
    return o.netloc.lower() not in allowed


def cross_site_read(headers):
    """True for a GET another website's page makes in the background (an
    <img>, a script, a fetch). Following a link (navigate) is fine: the
    SameSite=Strict cookie is not sent with it, so it lands on the login."""
    return ((headers.get("Sec-Fetch-Site") or "").strip().lower() == "cross-site"
            and (headers.get("Sec-Fetch-Mode") or "").strip().lower() != "navigate")


def is_https(headers, tls=False):
    if tls:
        return True
    proto = (headers.get("X-Forwarded-Proto") or "").split(",")[0].strip().lower()
    return proto == "https"


def cookie_header(name, value, http_only, secure, max_age):
    parts = [f"{name}={value}", "Path=/", "SameSite=Strict"]
    if http_only:
        parts.append("HttpOnly")
    if secure:
        parts.append("Secure")
    if max_age is not None:
        parts.append(f"Max-Age={int(max_age)}")
    return "; ".join(parts)


def session_cookies(token, csrf, max_age, secure):
    return [cookie_header(SESSION_COOKIE, token, True, secure, max_age),
            cookie_header(CSRF_COOKIE, csrf, False, secure, max_age)]


def clear_cookies(secure):
    return [cookie_header(SESSION_COOKIE, "", True, secure, 0),
            cookie_header(CSRF_COOKIE, "", False, secure, 0)]


def safe_next(target):
    """Only a path on this site: '/...' but never '//host' or '/\\host'."""
    target = (target or "").strip()
    if (not target.startswith("/") or target.startswith("//") or target.startswith("/\\")
            or any(c in target for c in "\r\n\t\\") or len(target) > 500):
        return "/"
    return target
