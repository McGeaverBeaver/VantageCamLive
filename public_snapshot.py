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

A small mark can be put on it: a line of text or one of the sponsor logos,
at any place and size (settings mark, label, logo, mark_x, mark_y,
mark_size). The camera frame is kept without the mark (clean.jpg) and the
mark is drawn on a copy with Pillow, so the settings page can show exactly
what will be shared before anything is saved, and a change of mark needs no
new frame from the camera.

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
CLEAN_FILE = os.path.join(IMAGE_DIR, "clean.jpg")       # the frame without the mark
STATUS_FILE = os.path.join(IMAGE_DIR, "status.json")   # in memory too: it changes every few seconds
ROUTE = "/snapshot.jpg"
FONT_PATH = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf"

MAX_W, MAX_H = 1920, 1080        # Windy can skip pictures larger than this
MAX_SERVE_AGE = 24 * 3600        # an older picture is not "the latest" any more
RETRY_SECONDS = 60               # after a failed grab
MARKS = ("none", "text", "logo")
# Where the mark sits: mark_x / mark_y are its top-left corner as a share of
# the room left over (0 = left / top edge, 1 = right / bottom edge), so it can
# never hang outside the picture; mark_size is its height as a share of the
# picture's height.
SIZE_MIN, SIZE_MAX = 0.02, 0.5
DEFAULTS = {"enabled": False, "interval_minutes": 5, "label": "",
            "mark": "text", "logo": "", "mark_x": 0.01, "mark_y": 0.98, "mark_size": 0.045}
LOGO_EXTS = (".png", ".jpg", ".jpeg", ".webp")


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


def _share(value, default, low=0.0, high=1.0):
    try:
        value = float(value)
    except (TypeError, ValueError):
        return default
    if value != value:               # NaN
        return default
    return round(max(low, min(high, value)), 4)


def clean_logo(value):
    """'slot/MODE/file.png' naming one sponsor logo, or '' - never a path
    that could leave the sponsor folders."""
    parts = str(value or "").split("/")
    if len(parts) != 3:
        return ""
    slot, mode, name = parts
    try:
        import sponsors
        slots, modes = sponsors.SLOTS, sponsors.MODES
    except Exception:
        return ""
    if slot not in slots or mode not in modes:
        return ""
    if name != os.path.basename(name) or name.startswith(".") or "\\" in name or "\x00" in name:
        return ""
    if os.path.splitext(name)[1].lower() not in LOGO_EXTS:
        return ""
    return f"{slot}/{mode}/{name}"


def logo_path(logo):
    """Full path of a chosen sponsor logo, or None when it is not there."""
    logo = clean_logo(logo)
    if not logo:
        return None
    import sponsors
    slot, mode, name = logo.split("/")
    if name not in sponsors.scan(slot, mode):
        return None
    return os.path.join(sponsors.ADS_BASE, slot, mode, name)


def sanitize(raw):
    raw = raw if isinstance(raw, dict) else {}
    s = {"enabled": bool(raw.get("enabled", DEFAULTS["enabled"]))}
    s["mark"] = raw.get("mark") if raw.get("mark") in MARKS else DEFAULTS["mark"]
    s["logo"] = clean_logo(raw.get("logo", ""))
    s["mark_x"] = _share(raw.get("mark_x"), DEFAULTS["mark_x"])
    s["mark_y"] = _share(raw.get("mark_y"), DEFAULTS["mark_y"])
    s["mark_size"] = _share(raw.get("mark_size"), DEFAULTS["mark_size"], SIZE_MIN, SIZE_MAX)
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


def logo_choices():
    """Every sponsor logo that can be the mark: [{"id", "label"}]."""
    try:
        import sponsors
    except Exception:
        return []
    names = {"topleft": "top left", "topright": "top right", "DAY": "day", "NIGHT": "night"}
    out = []
    for slot in sponsors.SLOTS:
        for mode in sponsors.MODES:
            for name in sponsors.scan(slot, mode):
                if os.path.splitext(name)[1].lower() in LOGO_EXTS:
                    out.append({"id": f"{slot}/{mode}/{name}",
                                "label": f"{name} ({names.get(slot, slot)}, {names.get(mode, mode)})"})
    return out


def mark_preview(raw):
    """What the settings page needs to show a mark that is not saved yet:
    the mark as a PNG (base64) and its size next to the frame's size."""
    import base64
    import io
    settings = sanitize(raw)
    base = (MAX_W, MAX_H)
    try:
        with open(CLEAN_FILE, "rb") as f:
            base = jpeg_size(f.read()) or base
    except OSError:
        pass
    mark = render_mark(settings, base[0], base[1])
    out = {"settings": settings, "base_w": base[0], "base_h": base[1], "w": 0, "h": 0, "png": "", "note": ""}
    if mark is None:
        if settings["mark"] == "logo":
            out["note"] = "Choose a logo" if not settings["logo"] else "That logo is no longer there"
        elif settings["mark"] == "text" and not settings["label"]:
            out["note"] = "Type the text to show"
        return out
    buf = io.BytesIO()
    mark.save(buf, "PNG")
    out.update(w=mark.width, h=mark.height, png=base64.b64encode(buf.getvalue()).decode())
    return out


def view(now=None):
    status = _read_json(STATUS_FILE, {})
    age = image_age(now)
    return {"settings": load_settings(), "port": port(), "route": ROUTE, "logos": logo_choices(),
            "size_min": SIZE_MIN, "size_max": SIZE_MAX,
            "status": {"listening": bool(status.get("listening")) and time.time() - status.get("seen", 0) < 90,
                       "listen_error": status.get("listen_error", ""),
                       "last_ok": status.get("last_ok", 0), "error": status.get("error", ""),
                       "has_image": age is not None and age <= MAX_SERVE_AGE,
                       "drawn": status.get("drawn", 0),
                       "width": status.get("width", 0), "height": status.get("height", 0),
                       "bytes": status.get("bytes", 0)}}


# ==============================================================================
#  Taking the picture
# ==============================================================================

def grab_command(source, output):
    """FFmpeg: one frame from the camera relay, scaled down to fit 1920x1080
    (never up), as a JPEG. Input options mirror the admin page's snapshot."""
    vf = (f"scale=w='min({MAX_W},iw)':h='min({MAX_H},ih)':force_original_aspect_ratio=decrease"
          ":force_divisible_by=2")
    rtsp = ["-rtsp_transport", "tcp", "-buffer_size", "4194304", "-max_delay", "500000",
            "-timeout", "8000000"] if source.lower().startswith(("rtsp://", "rtsps://")) else []
    return ["ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y", *rtsp,
            "-fflags", "+genpts+discardcorrupt", "-err_detect", "ignore_err", "-i", source,
            "-frames:v", "1", "-vf", vf, "-q:v", "3", "-an", "-f", "mjpeg", output]


# ==============================================================================
#  The mark (text or sponsor logo) - drawn with Pillow
# ==============================================================================

def render_mark(settings, base_w, base_h):
    """The mark as a transparent picture sized for a base_w x base_h frame,
    or None when there is nothing to draw (no mark chosen, empty text, logo
    gone, Pillow missing)."""
    kind = settings.get("mark")
    if kind not in ("text", "logo") or base_w < 16 or base_h < 16:
        return None
    try:
        from PIL import Image, ImageDraw, ImageFont
    except ImportError:
        return None
    height = max(8, int(round(base_h * settings["mark_size"])))
    if kind == "logo":
        path = logo_path(settings.get("logo"))
        if not path:
            return None
        try:
            with Image.open(path) as im:
                im.load()
                logo = im.convert("RGBA")
        except Exception:
            return None
        width = max(1, int(round(logo.width * height / logo.height)))
        if width > base_w:           # a very wide logo: fit the width instead
            width, height = base_w, max(1, int(round(logo.height * base_w / logo.width)))
        return logo.resize((width, height), Image.LANCZOS)
    text = clean_label(settings.get("label"))
    if not text:
        return None
    pad = max(2, height // 5)
    size = max(6, height - 2 * pad)
    try:
        font = ImageFont.truetype(FONT_PATH, size)
    except OSError:
        try:
            font = ImageFont.load_default(size)
        except Exception:
            return None
    left, _top, right, _bottom = font.getbbox(text, anchor="lm")
    width = int(right - left) + 2 * pad
    mark = Image.new("RGBA", (width, height), (0, 0, 0, 115))
    ImageDraw.Draw(mark).text((pad - left, height / 2), text, font=font, anchor="lm",
                              fill=(255, 255, 255, 230))
    if width > base_w:               # text wider than the picture: shrink the whole mark
        mark = mark.resize((base_w, max(1, int(round(height * base_w / width)))), Image.LANCZOS)
    return mark


def mark_box(settings, base_w, base_h, mark_w, mark_h):
    """(x, y) in pixels of the mark's top-left corner."""
    return (int(round((base_w - mark_w) * settings["mark_x"])),
            int(round((base_h - mark_h) * settings["mark_y"])))


def compose(settings, clean_bytes):
    """JPEG bytes of the frame with the mark on it. The frame itself comes
    back unchanged when there is no mark to draw."""
    try:
        import io
        from PIL import Image
        with Image.open(io.BytesIO(clean_bytes)) as im:
            base = im.convert("RGB")
        mark = render_mark(settings, base.width, base.height)
        if mark is None:
            return clean_bytes
        base.paste(mark, mark_box(settings, base.width, base.height, mark.width, mark.height), mark)
        out = io.BytesIO()
        base.save(out, "JPEG", quality=90)
        return out.getvalue()
    except Exception:
        return clean_bytes           # the picture matters more than the mark


def _write_bytes(path, data):
    tmp = f"{path}.{os.getpid()}.part"
    with open(tmp, "wb") as f:
        f.write(data)
    os.replace(tmp, path)


def publish(settings=None, now=None, taken=None):
    """Draw the mark on the kept camera frame and make that the shared
    picture. Called after every new frame and when the mark is changed.
    Returns (width, height, bytes) or None when there is no frame."""
    settings = settings or load_settings()
    try:
        with open(CLEAN_FILE, "rb") as f:
            clean = f.read()
        taken = os.path.getmtime(CLEAN_FILE) if taken is None else taken
    except OSError:
        return None
    data = compose(settings, clean)
    size = jpeg_size(data) or jpeg_size(clean)
    if size is None:
        return None
    _write_bytes(IMAGE_FILE, data)
    os.utime(IMAGE_FILE, (taken, taken))      # its age is the camera frame's age
    write_status(width=size[0], height=size[1], bytes=len(data), drawn=int(time.time()))
    return size[0], size[1], len(data)


def preview_frame(max_age=900):
    """The camera frame without the mark, for the settings page: the kept
    one, or a new one when there is none or it is old. None when the camera
    gives nothing."""
    try:
        if time.time() - os.path.getmtime(CLEAN_FILE) <= max_age:
            with open(CLEAN_FILE, "rb") as f:
                return f.read()
    except OSError:
        pass
    ok, _message = capture(publish_it=load_settings()["enabled"])
    if not ok:
        return None
    try:
        with open(CLEAN_FILE, "rb") as f:
            return f.read()
    except OSError:
        return None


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


def capture(settings=None, source=None, run=subprocess.run, now=None, publish_it=True):
    """Take one picture. Returns (ok, message). The old picture is replaced
    only by a complete new one. publish_it=False keeps the frame for the
    settings page without sharing it (the feature is off)."""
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
    tmp = f"{CLEAN_FILE}.{os.getpid()}.tmp"
    try:
        os.makedirs(IMAGE_DIR, exist_ok=True)
        proc = run(grab_command(source, tmp), stdout=subprocess.DEVNULL,
                   stderr=subprocess.PIPE, timeout=30)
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
    os.replace(tmp, CLEAN_FILE)
    if not publish_it:
        return True, f"{size[0]}x{size[1]}"
    write_status(error="", last_ok=int(time.time() if now is None else now))
    done = publish(settings) or (size[0], size[1], len(data))
    return True, f"{done[0]}x{done[1]}, {done[2] // 1024} KB"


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
            for leftover in (IMAGE_FILE, CLEAN_FILE):
                try:
                    os.remove(leftover)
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
