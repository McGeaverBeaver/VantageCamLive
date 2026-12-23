#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Dedicated 9:16 vertical YouTube stream, sent alongside the 16:9 broadcast.

The broadcast encoder splits its composited 2560x1440 picture (overlays and
all) in two: the 16:9 output is untouched, the second branch takes the centre
9:16 (the same region the layout editor's mobile crop guide shows), scales it
and encodes it with the same encoder strategy. That encode goes to a
loopback-only MediaMTX path; a separate forwarder copies it (no re-encode) to
the vertical ingest through the RTMP relay that injects the key. A dead
vertical ingest therefore only restarts the forwarder, never the 16:9 stream.

Files in /config:
  vertical_stream.json         settings (WebUI)
  vertical_status.json         forwarder state for the WebUI's live indicator

The stream key is the secret 'youtube_vertical_key' (secrets_store).

    python3 vertical_stream.py shell            # facts for start.sh
    python3 vertical_stream.py status STATE [NOTE]
"""

import os
import sys
import json
import time
import shlex
import hashlib
import tempfile

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
SETTINGS_FILE = os.path.join(CONFIG_DIR, "vertical_stream.json")
STATUS_FILE = os.path.join(CONFIG_DIR, "vertical_status.json")

CANVAS_W, CANVAS_H = 2560, 1440
# Centre 9:16 of the canvas: what YouTube's phone crop shows by default
CROP_W = CANVAS_H * 9 // 16              # 810
CROP_H = CANVAS_H                        # 1440
CROP_X = (CANVAS_W - CROP_W) // 2        # 875
CROP_Y = 0

RESOLUTIONS = {"1080x1920": (1080, 1920), "810x1440": (810, 1440)}
DEFAULT_URL = "rtmp://a.rtmp.youtube.com/live2"
KEY_SECRET = "youtube_vertical_key"

DEFAULTS = {
    "enabled": False,
    "url": DEFAULT_URL,
    "resolution": "1080x1920",
    "bitrate_kbps": 6000,
    # Keep the vertical broadcast's visibility (public/unlisted/private) the
    # same as the primary's (youtube_api.sync_vertical_privacy)
    "follow_privacy": True,
}

# Forwarder states shown in the WebUI
STATES = {
    "off": "Off",
    "no_key": "No stream key",
    "waiting": "Waiting for the encoder",
    "connecting": "Connecting",
    "streaming": "Streaming",
    "retrying": "Retrying",
    "suspended": "Suspended",
    "unsupported": "Not available in this mode",
}


def _read_json(path, default):
    try:
        with open(path, "r", encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def _write_json(path, data):
    directory = os.path.dirname(path) or "."
    os.makedirs(directory, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".vs.", suffix=".tmp", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(data, f, indent=1)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _valid_url(url):
    url = str(url or "").strip().rstrip("/")
    if not url.lower().startswith(("rtmp://", "rtmps://")) or len(url) > 300:
        return ""
    if any(c.isspace() for c in url):
        return ""
    return url


def sanitize(raw):
    raw = raw if isinstance(raw, dict) else {}
    s = {}
    s["enabled"] = bool(raw.get("enabled", DEFAULTS["enabled"]))
    s["url"] = _valid_url(raw.get("url", DEFAULTS["url"])) or DEFAULT_URL
    res = str(raw.get("resolution", DEFAULTS["resolution"]))
    s["resolution"] = res if res in RESOLUTIONS else DEFAULTS["resolution"]
    try:
        br = int(float(raw.get("bitrate_kbps", DEFAULTS["bitrate_kbps"])))
    except (TypeError, ValueError):
        br = DEFAULTS["bitrate_kbps"]
    s["bitrate_kbps"] = max(1000, min(20000, br))
    s["follow_privacy"] = bool(raw.get("follow_privacy", DEFAULTS["follow_privacy"]))
    return s


def load_settings():
    return sanitize(_read_json(SETTINGS_FILE, {}))


def save_settings(raw):
    s = sanitize(raw)
    _write_json(SETTINGS_FILE, s)
    return s


def signature(settings):
    """Changes whenever the settings are saved (a re-save after a suspension
    is the operator's 'try again')."""
    try:
        mtime = int(os.stat(SETTINGS_FILE).st_mtime_ns)
    except OSError:
        mtime = 0
    blob = json.dumps([settings, mtime], sort_keys=True).encode()
    return hashlib.sha1(blob).hexdigest()[:12]


def has_key():
    import secrets_store
    return bool(secrets_store.get(KEY_SECRET))


def target_url(settings=None):
    """Real ingest URL incl. key (for the relay only - never printed)."""
    import secrets_store
    settings = settings or load_settings()
    key = secrets_store.get(KEY_SECRET)
    if not settings["enabled"] or not key:
        return ""
    return secrets_store.youtube_target(settings["url"], key)


RUNTIME_DIR = os.getenv("VANTAGECAM_RUNTIME_DIR", "/tmp/vantagecam")
RECONNECT_FILE = os.path.join(RUNTIME_DIR, "vertical_reconnect")


RECONNECT_PAUSE_MAX = 60


def request_reconnect(pause=0):
    """Ask the forwarder to drop and re-open its ingest connection (new key).
    With a pause (seconds, up to 60) it stays disconnected that long first, so
    YouTube notices the stream key went away and came back: that is the
    moment YouTube starts a waiting broadcast by itself. The main 16:9 stream
    is not involved."""
    pause = max(0, min(RECONNECT_PAUSE_MAX, int(pause or 0)))
    try:
        with open(RECONNECT_FILE, "w") as f:
            f.write(f"pause={pause}\n" if pause else str(int(time.time())))
        return True
    except OSError:
        return False


def crop_filter():
    return f"crop={CROP_W}:{CROP_H}:{CROP_X}:{CROP_Y}"


def shell_facts():
    s = load_settings()
    w, h = RESOLUTIONS[s["resolution"]]
    facts = {
        "VERTICAL_ENABLED": "true" if s["enabled"] else "false",
        "VERTICAL_HAS_KEY": "true" if has_key() else "false",
        "VERTICAL_W": str(w),
        "VERTICAL_H": str(h),
        "VERTICAL_BITRATE_K": str(s["bitrate_kbps"]),
        "VERTICAL_CROP": crop_filter(),
        "VERTICAL_SIG": signature(s),
    }
    return "".join(f"{k}={shlex.quote(v)}\n" for k, v in facts.items())


def write_status(state, note="", now=None):
    now = int(now if now is not None else time.time())
    prev = _read_json(STATUS_FILE, {})
    prev = prev if isinstance(prev, dict) else {}
    since = prev.get("since", now) if prev.get("state") == state else now
    data = {"state": state if state in STATES else "retrying", "since": since,
            "updated": now, "note": str(note or "")[:300]}
    if state == "streaming":
        data["last_streaming"] = now
    elif prev.get("last_streaming"):
        data["last_streaming"] = prev["last_streaming"]
    try:
        _write_json(STATUS_FILE, data)
    except OSError:
        pass
    return data


def read_status(now=None):
    now = now if now is not None else time.time()
    st = _read_json(STATUS_FILE, {})
    st = st if isinstance(st, dict) else {}
    state = st.get("state", "off")
    # A forwarder that stopped reporting (container down) is not streaming
    if state == "streaming" and now - st.get("updated", 0) > 90:
        state, st["note"] = "retrying", "no report from the forwarder for 90s"
    return {"state": state, "label": STATES.get(state, state),
            "since": st.get("since"), "note": st.get("note", ""),
            "last_streaming": st.get("last_streaming")}


def view():
    s = load_settings()
    import secrets_store
    return {"settings": s, "key": secrets_store.masked(KEY_SECRET) or "",
            "has_key": has_key(), "status": read_status(),
            "crop": {"w": CROP_W, "h": CROP_H, "x": CROP_X, "y": CROP_Y},
            "resolutions": list(RESOLUTIONS)}


def main(argv):
    cmd = argv[1] if len(argv) > 1 else "shell"
    if cmd == "shell":
        sys.stdout.write(shell_facts())
        return 0
    if cmd == "status" and len(argv) >= 3:
        write_status(argv[2], " ".join(argv[3:]))
        return 0
    print("usage: vertical_stream.py [shell | status STATE [NOTE]]", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
