#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Public snapshot: one still picture of the camera, refreshed every few
minutes, at an address that needs no login - for webcam maps such as Windy.

It is its own small program on its own port, so the Admin WebUI (and its
port) never has to be reachable from outside:

    GET /snapshot.jpg      the latest picture (HEAD works too)
    anything else          404

There are no other routes, no cookies, no query handling, and nothing that
writes. Off by default; switched on in the WebUI (System > Snapshot link).

The picture is the clean camera view, read through the internal camera relay
(no extra session on the camera), scaled to fit 1920 x 1080. When the camera
cannot be read the last good picture stays; one that is more than a day old
is no longer served.

Files: public_snapshot.json (settings) in the config folder; the picture and
the status file live in memory (/dev/shm), never on the config disk.
CLI:  public_snapshot.py run     the loop start.sh keeps running
      public_snapshot.py once    take one picture now and print the result
"""

import json
import os
import subprocess
import sys
import tempfile
import threading
import time
from email.utils import formatdate
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
SETTINGS_FILE = os.path.join(CONFIG_DIR, "public_snapshot.json")
_SHM = "/dev/shm" if os.path.isdir("/dev/shm") else os.getenv("VANTAGECAM_RUNTIME_DIR", "/tmp/vantagecam")
IMAGE_DIR = os.getenv("PUBLIC_SNAPSHOT_DIR", os.path.join(_SHM, "vantagecam_public"))
IMAGE_FILE = os.path.join(IMAGE_DIR, "snapshot.jpg")
LABEL_FILE = os.path.join(IMAGE_DIR, "label.txt")
STATUS_FILE = os.path.join(IMAGE_DIR, "status.json")   # in memory too: it changes every few seconds
ROUTE = "/snapshot.jpg"
FONT_PATH = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf"

MAX_W, MAX_H = 1920, 1080        # Windy can skip pictures larger than this
MAX_SERVE_AGE = 24 * 3600        # an older picture is not "the latest" any more
RETRY_SECONDS = 60               # after a failed grab
DEFAULTS = {"enabled": False, "interval_minutes": 5, "label": ""}


def port():
    try:
        p = int(os.getenv("PUBLIC_SNAPSHOT_PORT", "9997"))
    except ValueError:
        p = 9997
    return p if 1 <= p <= 65535 else 9997


# ==============================================================================
#  Settings and status
# ==============================================================================

def _read_json(path, default):
    try:
        with open(path, "r", encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def _write_json(path, data):
    directory = os.path.dirname(path) or "."
    os.makedirs(directory, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".ps.", suffix=".tmp", dir=directory)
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


def clean_label(text):
    """Short one-line text for the corner of the picture."""
    text = " ".join(str(text or "").split())
    return "".join(c for c in text if c.isprintable())[:60].strip()


def sanitize(raw):
    raw = raw if isinstance(raw, dict) else {}
    s = {"enabled": bool(raw.get("enabled", DEFAULTS["enabled"]))}
    try:
        minutes = int(float(raw.get("interval_minutes", DEFAULTS["interval_minutes"])))
    except (TypeError, ValueError):
        minutes = DEFAULTS["interval_minutes"]
    s["interval_minutes"] = max(1, min(60, minutes))
    s["label"] = clean_label(raw.get("label", ""))
    return s


def load_settings():
    return sanitize(_read_json(SETTINGS_FILE, {}))


def save_settings(raw):
    s = sanitize(raw)
    _write_json(SETTINGS_FILE, s)
    return s


def write_status(**changes):
    status = _read_json(STATUS_FILE, {})
    if not isinstance(status, dict):
        status = {}
    status.update(changes)
    try:
        _write_json(STATUS_FILE, status)
    except OSError:
        pass
    return status


def image_age(now=None):
    """Seconds since the picture was taken, or None when there is none."""
    try:
        return max(0.0, (time.time() if now is None else now) - os.path.getmtime(IMAGE_FILE))
    except OSError:
        return None


def view(now=None):
    status = _read_json(STATUS_FILE, {})
    age = image_age(now)
    return {"settings": load_settings(), "port": port(), "route": ROUTE,
            "status": {"listening": bool(status.get("listening")) and time.time() - status.get("seen", 0) < 90,
                       "listen_error": status.get("listen_error", ""),
                       "last_ok": status.get("last_ok", 0), "error": status.get("error", ""),
                       "has_image": age is not None and age <= MAX_SERVE_AGE,
                       "width": status.get("width", 0), "height": status.get("height", 0),
                       "bytes": status.get("bytes", 0)}}


# ==============================================================================
#  Taking the picture
# ==============================================================================

def grab_command(source, output, label=""):
    """FFmpeg: one frame from the camera relay, scaled down to fit 1920x1080
    (never up), as a JPEG. Input options mirror the admin page's snapshot."""
    vf = (f"scale=w='min({MAX_W},iw)':h='min({MAX_H},ih)':force_original_aspect_ratio=decrease"
          ":force_divisible_by=2")
    label = clean_label(label)
    if label and os.path.exists(FONT_PATH):
        # The text goes through a file and is drawn as it is (expansion=none),
        # so nothing typed in the WebUI is ever read as a filter option
        with open(LABEL_FILE, "w", encoding="utf-8") as f:
            f.write(label)
        vf += (f",drawtext=fontfile={FONT_PATH}:textfile={LABEL_FILE}:expansion=none:fontcolor=white@0.9"
               ":fontsize=h/40:box=1:boxcolor=black@0.45:boxborderw=8:x=20:y=h-th-20")
    rtsp = ["-rtsp_transport", "tcp", "-buffer_size", "4194304", "-max_delay", "500000",
            "-timeout", "8000000"] if source.lower().startswith(("rtsp://", "rtsps://")) else []
    return ["ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y", *rtsp,
            "-fflags", "+genpts+discardcorrupt", "-err_detect", "ignore_err", "-i", source,
            "-frames:v", "1", "-vf", vf, "-q:v", "3", "-an", "-f", "mjpeg", output]


def jpeg_size(data):
    """(width, height) of a JPEG, or None when it is not a complete one."""
    if len(data) < 4 or data[:2] != b"\xff\xd8" or data[-2:] != b"\xff\xd9":
        return None
    i = 2
    while i + 9 < len(data):
        if data[i] != 0xFF:
            return None
        marker = data[i + 1]
        if marker in (0xD8, 0x01) or 0xD0 <= marker <= 0xD7:
            i += 2
            continue
        length = int.from_bytes(data[i + 2:i + 4], "big")
        if 0xC0 <= marker <= 0xCF and marker not in (0xC4, 0xC8, 0xCC):
            return int.from_bytes(data[i + 7:i + 9], "big"), int.from_bytes(data[i + 5:i + 7], "big")
        i += 2 + length
    return None


def _safe(message):
    """Camera addresses can hold a password: never let one into a status line."""
    try:
        import redact
        return redact.redact(message)
    except Exception:
        return "the camera picture could not be read"


def capture(settings=None, source=None, run=subprocess.run, now=None):
    """Take one picture. Returns (ok, message). The old picture is replaced
    only by a complete new one."""
    settings = settings or load_settings()
    if source is None:
        try:
            import relays
            source = relays.camera_input_url()
        except Exception:
            source = ""
    if not source:
        write_status(error="no camera is set up")
        return False, "no camera is set up"
    tmp = IMAGE_FILE + ".tmp"
    try:
        os.makedirs(IMAGE_DIR, exist_ok=True)
        proc = run(grab_command(source, tmp, settings["label"]), stdout=subprocess.DEVNULL,
                   stderr=subprocess.PIPE, timeout=30)
        if proc.returncode != 0 and settings["label"] and b"drawtext" in (proc.stderr or b""):
            # An FFmpeg built without the text filter: the picture matters more than the label
            proc = run(grab_command(source, tmp), stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=30)
        err = (proc.stderr or b"").decode("utf-8", "replace").strip()
        message = "" if proc.returncode == 0 else (err.splitlines()[-1] if err else f"ffmpeg exited {proc.returncode}")
    except subprocess.TimeoutExpired:
        message = "the camera did not deliver a picture within 30 seconds"
    except OSError as e:
        message = f"could not run ffmpeg: {e}"
    size = None
    if not message:
        try:
            with open(tmp, "rb") as f:
                data = f.read()
            size = jpeg_size(data)
            if size is None:
                message = "the picture was incomplete"
        except OSError as e:
            message = f"no picture was written: {e}"
    if message:
        message = _safe(message)
        try:
            os.remove(tmp)
        except OSError:
            pass
        write_status(error=message[:200])
        return False, message[:200]
    os.replace(tmp, IMAGE_FILE)
    write_status(error="", last_ok=int(time.time() if now is None else now),
                 width=size[0], height=size[1], bytes=len(data))
    return True, f"{size[0]}x{size[1]}, {len(data) // 1024} KB"


# ==============================================================================
#  The public listener
# ==============================================================================

class Handler(BaseHTTPRequestHandler):
    server_version = "snapshot"
    sys_version = ""
    protocol_version = "HTTP/1.1"
    timeout = 15                     # a client that stalls is dropped

    def log_message(self, *_args):   # no access log: nothing here is worth keeping
        pass

    def _plain(self, status, text):
        body = text.encode()
        self.send_response(status)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Connection", "close")
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)
        self.close_connection = True

    def _serve(self):
        if self.path.split("?", 1)[0] != ROUTE:
            return self._plain(404, "Not found\n")
        try:
            with open(IMAGE_FILE, "rb") as f:
                data = f.read()
            taken = os.path.getmtime(IMAGE_FILE)
        except OSError:
            return self._plain(503, "No picture yet\n")
        if time.time() - taken > MAX_SERVE_AGE:
            return self._plain(503, "No recent picture\n")
        self.send_response(200)
        self.send_header("Content-Type", "image/jpeg")
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Last-Modified", formatdate(taken, usegmt=True))
        self.send_header("Cache-Control", "public, max-age=60")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Access-Control-Allow-Origin", "*")
        self.send_header("Connection", "close")
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)
        self.close_connection = True

    do_GET = _serve
    do_HEAD = _serve


class Server(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True
    request_queue_size = 16


def start_server(listen_port=None):
    server = Server(("0.0.0.0", port() if listen_port is None else listen_port), Handler)
    threading.Thread(target=server.serve_forever, daemon=True, name="public-snapshot").start()
    return server


def run():
    print("[Snapshot] public snapshot ready (off until switched on in the WebUI)", flush=True)
    server, next_grab, last_enabled = None, 0.0, None
    while True:
        settings = load_settings()
        now = time.time()
        if settings["enabled"] and server is None:
            try:
                server = start_server()
                print(f"[Snapshot] serving {ROUTE} on port {port()}, a new picture every "
                      f"{settings['interval_minutes']} min", flush=True)
                write_status(listening=True, listen_error="", seen=int(now))
                next_grab = 0.0
            except OSError as e:
                if last_enabled is not True:
                    print(f"[Snapshot] could not open port {port()}: {e}", flush=True)
                write_status(listening=False, listen_error=f"port {port()} could not be opened: {e.strerror or e}")
        elif not settings["enabled"] and server is not None:
            server.shutdown()
            server.server_close()
            server = None
            try:
                os.remove(IMAGE_FILE)
            except OSError:
                pass
            print("[Snapshot] switched off - the port is closed", flush=True)
            write_status(listening=False, seen=int(now))
        last_enabled = settings["enabled"]
        if server is not None:
            if now >= next_grab:
                ok, message = capture(settings)
                if not ok:
                    print(f"[Snapshot] no new picture ({message}) - keeping the last one", flush=True)
                next_grab = time.time() + (settings["interval_minutes"] * 60 if ok else RETRY_SECONDS)
            write_status(listening=True, seen=int(time.time()))
        time.sleep(10)


def main(argv):
    cmd = argv[1] if len(argv) > 1 else ""
    if cmd == "run":
        run()
    elif cmd == "once":
        ok, message = capture()
        print(("ok: " if ok else "failed: ") + message)
        return 0 if ok else 1
    else:
        print("usage: public_snapshot.py run|once", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
