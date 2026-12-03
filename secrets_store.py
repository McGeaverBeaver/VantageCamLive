#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Secrets store for VantageCamLive.

Every credential the app uses is read through this module, never straight
from os.environ. Lookup order for each secret:

  1. <ENV>_FILE           path to a file holding the value (Docker/Compose
                          secrets convention, e.g. YOUTUBE_KEY_FILE)
  2. /run/secrets/<name>  Docker secret with the store name (e.g.
                          /run/secrets/youtube_key)
  3. /config/secrets.json the app's own store (chmod 600), written by the
                          migration below and by the WebUI "Replace" button
  4. <ENV>                plain environment variable - legacy fallback only

Migration: a secret still passed as a plain environment variable (the old
Unraid-template way) is copied into secrets.json on startup, start.sh then
unsets it so no child process inherits it, and the log says which ones to
delete from the template (docker inspect keeps showing a container's
environment until it is removed there). A changed env value - the operator
edited the template - is taken over again; an unchanged leftover never
overrides a value replaced in the WebUI.

Values are never printed. The CLI only reports names and masked forms.
"""

import os
import sys
import json
import time
import hashlib
import tempfile
from urllib.parse import urlsplit

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
SECRETS_FILE = os.getenv("VANTAGECAM_SECRETS_FILE", os.path.join(CONFIG_DIR, "secrets.json"))
DOCKER_SECRETS_DIR = os.getenv("VANTAGECAM_DOCKER_SECRETS_DIR", "/run/secrets")

# name, environment variable, label, kind, when a change takes effect
#   kind: rtsp_url | key | rtmp_list | password | token | url
#   applies: encoder   - the encoder is restarted automatically on save
#            immediate - read at use time
#            container - needs a container restart
SPEC = [
    ("rtsp_source", "RTSP_SOURCE", "Camera RTSP URL", "rtsp_url", "encoder"),
    ("youtube_key", "YOUTUBE_KEY", "YouTube stream key", "key", "encoder"),
    ("youtube_vertical_key", "YOUTUBE_VERTICAL_KEY", "Vertical (9:16) stream key", "key", "encoder"),
    ("simulcast_urls", "SIMULCAST_URLS", "Simulcast URLs (with keys)", "rtmp_list", "encoder"),
    ("admin_pass", "ADMIN_PASS", "Admin WebUI / RTSP output password", "password", "immediate"),
    ("youtube_client_secret", "YOUTUBE_CLIENT_SECRET", "YouTube OAuth client secret", "token", "container"),
    ("youtube_refresh_token", "YOUTUBE_REFRESH_TOKEN", "YouTube OAuth refresh token", "token", "container"),
    ("ha_token", "HA_TOKEN", "Home Assistant token", "token", "container"),
    ("mqtt_pass", "MQTT_PASS", "MQTT password", "password", "container"),
    ("audio_api_key", "AUDIO_API_KEY", "Audio API key", "token", "container"),
    ("discord_webhook_url", "DISCORD_WEBHOOK_URL", "Discord webhook URL", "url", "container"),
    ("gemini_api_key", "GEMINI_API_KEY", "Google Gemini API key (Lake Facts)", "key", "immediate"),
]
NAMES = [s[0] for s in SPEC]
BY_NAME = {s[0]: s for s in SPEC}
ENV_NAMES = [s[1] for s in SPEC]

_cache = {"stamp": None, "data": None}


# ------------------------------------------------------------------------------
#  File store
# ------------------------------------------------------------------------------

def _empty():
    return {"version": 1, "secrets": {}, "env_fingerprints": {}}


def store_stamp():
    try:
        st = os.stat(SECRETS_FILE)
        return (st.st_mtime_ns, st.st_size)
    except OSError:
        return None


def _load():
    stamp = store_stamp()
    if stamp is not None and stamp == _cache["stamp"] and _cache["data"] is not None:
        return _cache["data"]
    data = _empty()
    if stamp is not None:
        try:
            with open(SECRETS_FILE, "r", encoding="utf-8") as f:
                raw = json.load(f)
            if isinstance(raw, dict):
                data["secrets"] = {k: v for k, v in (raw.get("secrets") or {}).items()
                                   if k in BY_NAME and isinstance(v, str)}
                data["env_fingerprints"] = {k: v for k, v in (raw.get("env_fingerprints") or {}).items()
                                            if isinstance(v, str)}
        except (OSError, ValueError):
            pass
    _cache["stamp"] = stamp
    _cache["data"] = data
    return data


def _save(data):
    """Atomic write, 0600 from the first byte (never world-readable, even briefly)."""
    directory = os.path.dirname(SECRETS_FILE) or "."
    os.makedirs(directory, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".secrets.", suffix=".tmp", dir=directory)
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(data, f, indent=2, sort_keys=True)
            f.write("\n")
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, SECRETS_FILE)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise
    _cache["stamp"] = None
    _cache["data"] = None


def ensure_permissions():
    """Re-tighten the store if someone loosened it (e.g. a chmod -R on appdata)."""
    try:
        if os.path.exists(SECRETS_FILE) and (os.stat(SECRETS_FILE).st_mode & 0o077):
            os.chmod(SECRETS_FILE, 0o600)
            return True
    except OSError:
        pass
    return False


def _fingerprint(value):
    return hashlib.sha256(value.encode("utf-8", "surrogateescape")).hexdigest()


# ------------------------------------------------------------------------------
#  Lookup
# ------------------------------------------------------------------------------

def _read_file(path):
    try:
        with open(path, "r", encoding="utf-8") as f:
            return f.read().rstrip("\r\n")
    except OSError:
        return None


def _docker_secret(name, env):
    path = os.environ.get(env + "_FILE", "").strip()
    if path:
        val = _read_file(path)
        if val is not None:
            return val, "file:" + env + "_FILE"
    val = _read_file(os.path.join(DOCKER_SECRETS_DIR, name))
    if val is not None:
        return val, "docker_secret"
    return None, None


def lookup(name):
    """(value, source) for a secret; value is '' when unset.

    source: docker_secret | file:<ENV>_FILE | store | environment | unset
    """
    _, env, _, _, _ = BY_NAME[name]
    val, src = _docker_secret(name, env)
    if val is not None:
        return val, src
    stored = _load()["secrets"].get(name)
    if stored is not None:
        return stored, "store"
    val = os.environ.get(env)
    if val:
        return val, "environment"
    return "", "unset"


def get(name, default=""):
    val, _ = lookup(name)
    return val if val else default


def literal_values():
    """Every secret string worth masking verbatim in logs (incl. parts)."""
    out = []
    for name in NAMES:
        val = get(name)
        if not val:
            continue
        out.append(val)
        kind = BY_NAME[name][3]
        if kind == "rtsp_url":
            user, pw = url_credentials(val)
            if pw:
                out.append(pw)
        elif kind == "rtmp_list":
            for url in split_url_list(val):
                out.append(url)
                key = rtmp_split(url)[4] if rtmp_split(url) else ""
                if key:
                    out.append(key)
        elif kind == "url" and "/" in val:
            tail = val.rstrip("/").rsplit("/", 1)[-1]
            if tail:
                out.append(tail)
    return out


# ------------------------------------------------------------------------------
#  URL helpers (no values ever logged)
# ------------------------------------------------------------------------------

def split_url_list(value):
    return [u.strip() for u in (value or "").split(",") if u.strip()]


def url_credentials(url):
    """(user, password) from scheme://user:pass@host/... ; splits on the LAST '@'."""
    if not url or "://" not in url:
        return "", ""
    rest = url.split("://", 1)[1]
    authority = rest.split("/", 1)[0]
    if "@" not in authority:
        # A password containing '/' would put the '@' after the first '/'
        head = rest.rsplit("@", 1)[0] if "@" in rest else ""
        if not head:
            return "", ""
        authority = head + "@"
    userinfo = authority.rsplit("@", 1)[0]
    user, _, pw = userinfo.partition(":")
    return user, pw


def rtsp_host_port(url):
    """Camera host/port for TCP health checks (no credentials)."""
    if not url or "://" not in url:
        return "", 554
    hostport = url.split("://", 1)[-1].rsplit("@", 1)[-1].split("/", 1)[0]
    if hostport.startswith("["):
        host, _, rest = hostport[1:].partition("]")
        port = rest[1:] if rest.startswith(":") else ""
    elif ":" in hostport:
        host, _, port = hostport.rpartition(":")
    else:
        host, port = hostport, ""
    return host, int(port) if port.isdigit() else 554


def rtmp_split(url):
    """Split an RTMP(S) URL the way FFmpeg does for publishing.

    Returns (scheme, host, port, app, playpath) or None when it is not an
    rtmp/rtmps URL with both an application and a stream name.
    """
    try:
        parts = urlsplit(url.strip())
    except ValueError:
        return None
    scheme = (parts.scheme or "").lower()
    if scheme not in ("rtmp", "rtmps"):
        return None
    host = parts.hostname or ""
    try:
        port = parts.port
    except ValueError:
        return None
    if not port:
        port = 443 if scheme == "rtmps" else 1935
    path = parts.path.lstrip("/")
    if parts.query:
        path += "?" + parts.query
    app, _, playpath = path.partition("/")
    if not host or not app or not playpath:
        return None
    return scheme, host, port, app, playpath


def youtube_target(youtube_url, key):
    base = (youtube_url or "rtmp://a.rtmp.youtube.com/live2").rstrip("/")
    return f"{base}/{key}"


# ------------------------------------------------------------------------------
#  Masked view (the only form the WebUI / API ever sees)
# ------------------------------------------------------------------------------

def masked(name, value=None):
    if value is None:
        value = get(name)
    if not value:
        return ""
    kind = BY_NAME[name][3]
    if kind == "rtsp_url":
        import redact
        return redact.mask_rtsp_url(value) if "@" in value else value
    if kind == "rtmp_list":
        import redact
        return ", ".join(redact.mask_rtmp_url(u) for u in split_url_list(value))
    if kind == "url":
        try:
            p = urlsplit(value)
            return f"{p.scheme}://{p.hostname or ''}/••••"
        except ValueError:
            return "••••"
    return f"•••••••• ({len(value)} chars)"


def describe():
    """Public status of every secret: name, label, set?, masked form, source."""
    out = []
    for name, env, label, kind, applies in SPEC:
        val, src = lookup(name)
        out.append({
            "name": name,
            "env": env,
            "label": label,
            "kind": kind,
            "applies": applies,
            "set": bool(val),
            "masked": masked(name, val) if val else "",
            "source": src,
            "editable": src in ("store", "environment", "unset"),
            "env_still_set": bool(os.environ.get(env)),
        })
    return out


def validate(name, value):
    """Return an error string or '' - never echoes the value."""
    kind = BY_NAME[name][3]
    if any(c in value for c in "\r\n\0"):
        return "contains a line break or NUL character"
    if value != value.strip():
        return "has leading or trailing whitespace"
    if not value:
        return ""
    if kind == "rtsp_url":
        if not value.lower().startswith(("rtsp://", "rtsps://")):
            return "must start with rtsp:// or rtsps://"
        if not rtsp_host_port(value)[0]:
            return "has no host"
    elif kind == "rtmp_list":
        for url in split_url_list(value):
            if not rtmp_split(url):
                return "every entry must be a complete rtmp:// or rtmps:// URL including its stream key"
    elif kind == "key":
        if any(c.isspace() for c in value):
            return "contains whitespace"
    elif kind == "url":
        if not value.lower().startswith(("http://", "https://")):
            return "must start with https://"
    return ""


def set_secret(name, value):
    """Replace (or clear, with '') one secret in secrets.json."""
    if name not in BY_NAME:
        raise KeyError(name)
    err = validate(name, value)
    if err:
        raise ValueError(err)
    data = _load()
    data = {"version": 1, "secrets": dict(data["secrets"]),
            "env_fingerprints": dict(data["env_fingerprints"])}
    data["secrets"][name] = value
    _save(data)


# ------------------------------------------------------------------------------
#  Migration
# ------------------------------------------------------------------------------

def _needs_store(name, value):
    """A camera URL without credentials is not a secret - leave it in env."""
    if BY_NAME[name][3] == "rtsp_url":
        return bool(url_credentials(value)[0] or url_credentials(value)[1])
    return True


def migrate(log=print):
    """Copy secrets still passed as plain env vars into secrets.json.

    Returns (ok, env_names_to_unset). ok is False when the store could not be
    written; callers then keep the environment as the fallback.
    """
    data = _load()
    secrets = dict(data["secrets"])
    prints = dict(data["env_fingerprints"])
    changed = False
    to_unset = []
    leftovers = []
    for name, env, label, _, _ in SPEC:
        env_val = os.environ.get(env, "")
        if not env_val:
            continue
        docker_val, _ = _docker_secret(name, env)
        if docker_val is not None:
            to_unset.append(env)
            leftovers.append(env)
            continue
        if not _needs_store(name, env_val):
            continue
        fp = _fingerprint(env_val)
        to_unset.append(env)
        leftovers.append(env)
        if name not in secrets:
            secrets[name] = env_val
            prints[name] = fp
            changed = True
            log(f"[Secrets] Migrated {env} from the container environment into the secrets store.")
        elif prints.get(name) != fp:
            if secrets[name] != env_val:
                log(f"[Secrets] {env} changed in the container environment - "
                    f"taking the new value into the secrets store.")
            secrets[name] = env_val
            prints[name] = fp
            changed = True
    if changed:
        try:
            _save({"version": 1, "secrets": secrets, "env_fingerprints": prints})
        except OSError as e:
            log(f"[Secrets] ERROR: could not write {SECRETS_FILE} ({e.strerror}). "
                f"Secrets stay in the environment for now.")
            return False, []
    if not get("admin_pass"):
        # Fresh install with no password anywhere: generate one rather than
        # asking for it in the template (where it would be visible). The log
        # says where to find it, never what it is.
        import secrets as pysecrets
        try:
            set_secret("admin_pass", pysecrets.token_urlsafe(18))
            log(f"[Secrets] No admin password was set - generated one into {SECRETS_FILE} "
                f"(\"admin_pass\"). Read it on the host, log in to the WebUI as ADMIN_USER, "
                f"and change it under Settings -> Secrets.")
        except (OSError, ValueError) as e:
            log(f"[Secrets] Could not generate an admin password ({e}).")
    ensure_permissions()
    if leftovers:
        log("[Secrets] WARNING: these secrets are still set as container variables and stay "
            "visible in 'docker inspect' and the Unraid template until you remove them: "
            + ", ".join(sorted(set(leftovers))))
        log("[Secrets] They are now kept in " + SECRETS_FILE + " (chmod 600); delete the "
            "variables from the template (or compose file) and restart the container.")
    return True, sorted(set(to_unset))


def summary_lines():
    lines = []
    for item in describe():
        state = item["masked"] if item["set"] else "(not set)"
        lines.append(f"  {item['name']:<24} {item['source']:<14} {state}")
    return lines


def main(argv):
    cmd = argv[1] if len(argv) > 1 else "status"
    if cmd == "migrate":
        ok, unset = migrate()
        # Machine-readable last line for start.sh: the env vars it may unset
        if ok:
            print("UNSET " + " ".join(unset))
        return 0 if ok else 1
    if cmd == "status":
        for line in summary_lines():
            print(line)
        return 0
    if cmd == "has":
        return 0 if get(argv[2]) else 1
    if cmd == "set":
        # Value from stdin only - never from argv
        name = argv[2]
        value = sys.stdin.read().rstrip("\r\n")
        try:
            set_secret(name, value)
        except (KeyError, ValueError) as e:
            print(f"error: {name}: {e}", file=sys.stderr)
            return 2
        print(f"{name} saved ({masked(name) or 'cleared'})")
        return 0
    print("usage: secrets_store.py [status | migrate | has NAME | set NAME < value]", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
