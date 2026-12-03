#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Renders the two local relays that keep credentials out of FFmpeg's argv, and
hands start.sh only non-secret facts about them.

  Camera  : MediaMTX pulls the camera with the credentials from its own
            config file and re-serves it, credential-free and on loopback
            only, at rtsp://127.0.0.1:8554/cam. MediaMTX is a single Go
            process that pulls in-process: no child process ever sees the
            camera URL.
  Outputs : rtmp_relay.py forwards rtmp://127.0.0.1:<port>/vcl/<token> to
            YouTube (and each simulcast target), adding the real key in
            memory.

Both config files live in a private runtime directory (chmod 700, files
chmod 600) on the container's own filesystem, never under /config.

    python3 relays.py render        # (re)write both configs
    python3 relays.py shell         # print shell assignments for start.sh
"""

import os
import sys
import json
import shlex
import secrets as pysecrets
import tempfile

import secrets_store

RUNTIME_DIR = os.getenv("VANTAGECAM_RUNTIME_DIR", "/tmp/vantagecam")
MEDIAMTX_CONF = os.path.join(RUNTIME_DIR, "mediamtx.yml")
RELAY_CONF = os.path.join(RUNTIME_DIR, "rtmp_relay.json")
TOKEN_FILE = os.path.join(RUNTIME_DIR, "relay_token")

CAMERA_PATH = "cam"
LOCAL_PATH = "live"
VERTICAL_PATH = "vertical"   # 9:16 encode, loopback only (vertical_stream.py)
RTSP_PORT = 8554
RELAY_PORT_BASE = int(os.getenv("RTMP_RELAY_PORT_BASE", "19350"))
LOCAL_APP = "vcl"


def _env_bool(name, default):
    return os.getenv(name, default).strip().lower() in ("1", "true", "yes", "on")


def _write_private(path, text):
    # Skip identical rewrites: MediaMTX hot-reloads its config on every change,
    # and a needless reload must never bounce the camera pull.
    try:
        with open(path, "r", encoding="utf-8") as f:
            if f.read() == text:
                return
    except OSError:
        pass
    os.makedirs(RUNTIME_DIR, mode=0o700, exist_ok=True)
    try:
        os.chmod(RUNTIME_DIR, 0o700)
    except OSError:
        pass
    fd, tmp = tempfile.mkstemp(prefix=".tmp.", dir=RUNTIME_DIR)
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(text)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _token():
    """Per-boot placeholder the encoder publishes with (not a credential:
    it only works from loopback and changes every container start)."""
    try:
        with open(TOKEN_FILE, "r", encoding="utf-8") as f:
            tok = f.read().strip()
        if tok:
            return tok
    except OSError:
        pass
    tok = "vcl-" + pysecrets.token_hex(12)
    _write_private(TOKEN_FILE, tok + "\n")
    return tok


def camera_relay_enabled():
    """CAMERA_RELAY=auto (default) relays whenever there is a camera URL.

    false: FFmpeg reads the camera directly - only allowed for a URL without
    credentials, otherwise the relay is used regardless.
    """
    mode = os.getenv("CAMERA_RELAY", "auto").strip().lower()
    url = secrets_store.get("rtsp_source")
    if not url:
        return False
    if mode in ("false", "off", "no", "0"):
        user, pw = secrets_store.url_credentials(url)
        return bool(user or pw)
    return True


def camera_input_url():
    if camera_relay_enabled():
        return f"rtsp://127.0.0.1:{RTSP_PORT}/{CAMERA_PATH}"
    return secrets_store.get("rtsp_source")


def destinations():
    """[(name, upstream_url)] for YouTube and each simulcast target."""
    out = []
    key = secrets_store.get("youtube_key")
    if key:
        out.append(("youtube", secrets_store.youtube_target(os.getenv("YOUTUBE_URL"), key)))
    for i, url in enumerate(secrets_store.split_url_list(secrets_store.get("simulcast_urls")), 1):
        out.append((f"simulcast{i}", url))
    # Last, so turning it on or off never moves the other listeners' ports
    vertical = _vertical_target()
    if vertical:
        out.append(("vertical", vertical))
    return out


def _vertical_target():
    try:
        import vertical_stream
        return vertical_stream.target_url()
    except Exception:
        return ""


def render_relay():
    token = _token()
    dests = []
    skipped = []
    tls_verify = _env_bool("RTMP_TLS_VERIFY", "true")
    for idx, (name, url) in enumerate(destinations()):
        parts = secrets_store.rtmp_split(url)
        if not parts:
            skipped.append(name)
            continue
        scheme, host, port, app, playpath = parts
        dests.append({
            "name": name,
            "listen_port": RELAY_PORT_BASE + idx,
            "token": f"{token}-{idx}",
            "local_app": LOCAL_APP,
            "tls_verify": tls_verify,
            "upstream": {"scheme": scheme, "host": host, "port": port,
                         "app": app, "playpath": playpath},
        })
    _write_private(RELAY_CONF, json.dumps({"destinations": dests}, indent=2) + "\n")
    return dests, skipped


def render_mediamtx():
    local_stream = _env_bool("ENABLE_LOCAL_STREAM", "false")
    admin_user = os.getenv("ADMIN_USER", "cam_admin")
    admin_pass = secrets_store.get("admin_pass", "your_secure_password")
    users = [{
        # Loopback only, no password: the encoders inside this container.
        "user": "any", "pass": "", "ips": ["127.0.0.1", "::1"],
        "permissions": [
            {"action": "read", "path": CAMERA_PATH},
            {"action": "publish", "path": LOCAL_PATH},
            {"action": "read", "path": LOCAL_PATH},
            {"action": "publish", "path": VERTICAL_PATH},
            {"action": "read", "path": VERTICAL_PATH},
        ],
    }]
    if local_stream:
        users.append({"user": admin_user, "pass": admin_pass, "ips": [],
                      "permissions": [{"action": "publish"}, {"action": "read"}]})
    paths = {}
    cam_url = secrets_store.get("rtsp_source")
    if cam_url and camera_relay_enabled():
        paths[CAMERA_PATH] = {
            "source": cam_url,
            "rtspTransport": "tcp",
            # Always connected: an encoder start finds the camera ready (or
            # fails fast with 404 when it is down) instead of waiting on an
            # on-demand pull.
            "sourceOnDemand": False,
        }
    paths["all_others"] = {}
    conf = {
        "logLevel": "warn",
        "logDestinations": ["stdout"],
        "readTimeout": "60s",
        "writeTimeout": "60s",
        "rtsp": True,
        "rtspAddress": f":{RTSP_PORT}" if local_stream else f"127.0.0.1:{RTSP_PORT}",
        "rtmp": False, "hls": False, "webrtc": False, "srt": False,
        # Media-over-QUIC, on by default since MediaMTX 1.16 (:8892/:8893)
        "moq": False,
        # The API would hand out the camera URL (with its password) to any
        # local caller - nothing here uses it.
        "api": False, "metrics": False, "pprof": False, "playback": False,
        "authMethod": "internal",
        "authInternalUsers": users,
        "paths": paths,
    }
    if not local_stream:
        conf["rtspTransports"] = ["tcp"]
    # JSON is valid YAML, and json.dumps escapes every character a password
    # can contain (the old hand-built YAML broke on quotes and backslashes).
    _write_private(MEDIAMTX_CONF, json.dumps(conf, indent=2) + "\n")
    return conf


def render():
    render_mediamtx()
    return render_relay()


def shell_facts():
    """Non-secret facts for start.sh. Every value is shell-quoted."""
    dests, skipped = render()
    cam = secrets_store.get("rtsp_source")
    host, port = secrets_store.rtsp_host_port(cam)
    facts = {
        "RTSP_CONFIGURED": "true" if cam else "false",
        "RTSP_HOST": host or "localhost",
        "RTSP_PORT": str(port),
        "CAMERA_RELAY": "true" if camera_relay_enabled() else "false",
        "CAMERA_INPUT_URL": camera_input_url() if cam else "",
        "LOCAL_OUTPUT_URL": f"rtsp://127.0.0.1:{RTSP_PORT}/{LOCAL_PATH}",
        "ADMIN_PASS_IS_DEFAULT": "true" if secrets_store.get("admin_pass") in
                                 ("", "your_secure_password", "change_me_please") else "false",
        "HAS_YOUTUBE_KEY": "true" if secrets_store.get("youtube_key") else "false",
        "RELAY_DEST_COUNT": str(len(dests)),
        "RELAY_SKIPPED": " ".join(skipped),
        "MEDIAMTX_CONF": MEDIAMTX_CONF,
        "RTMP_RELAY_CONF": RELAY_CONF,
    }
    user, pw = secrets_store.url_credentials(cam)
    if not facts["CAMERA_RELAY"] == "true" and (user or pw):
        facts["CAMERA_INPUT_URL"] = ""  # never hand a credentialed URL to the shell
    # Loopback publish URLs; index 0 is YouTube when a key is set.
    yt = [d for d in dests if d["name"] == "youtube"]
    vert = [d for d in dests if d["name"] == "vertical"]
    sim = [d for d in dests if d["name"] not in ("youtube", "vertical")]

    def local_url(d):
        return f"rtmp://127.0.0.1:{d['listen_port']}/{LOCAL_APP}/{d['token']}"
    facts["RELAY_YOUTUBE_URL"] = local_url(yt[0]) if yt else ""
    facts["RELAY_SIMULCAST_URLS"] = ",".join(local_url(d) for d in sim)
    facts["RELAY_VERTICAL_URL"] = local_url(vert[0]) if vert else ""
    facts["VERTICAL_LOCAL_URL"] = f"rtsp://127.0.0.1:{RTSP_PORT}/{VERTICAL_PATH}"
    return "\n".join(f"{k}={shlex.quote(v)}" for k, v in facts.items()) + "\n"


def main(argv):
    cmd = argv[1] if len(argv) > 1 else "shell"
    if cmd == "render":
        dests, skipped = render()
        print(f"[Relay] Rendered {len(dests)} output destination(s)"
              + (f"; skipped (not rtmp/rtmps): {', '.join(skipped)}" if skipped else ""))
        return 0
    if cmd == "shell":
        sys.stdout.write(shell_facts())
        return 0
    print("usage: relays.py [render | shell]", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
