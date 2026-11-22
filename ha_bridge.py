#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Home Assistant connector.

Reads: subscribes to Home Assistant's websocket for state_changed events, so
VantageCam knows who is home the moment HA does, and keeps a small cache of
the entities that matter (people, trackers, helpers, binary sensors) in
/config/ha_state.json for the presence rules and the WebUI to read. If the
websockets library is missing the connector degrades to polling the REST API
every few seconds - slower, but presence changes are slow too.

Writes: fires vantagecam_<type> events into Home Assistant's event bus for
everything the event timeline records (camera down, encoder failure, program
changes, ...). Automations trigger on `event_type: vantagecam_camera_down`,
no MQTT required. Nothing is replayed on start - only events that happen
while the connector is running are forwarded.

Setup on the Home Assistant side is one thing: a long-lived access token from
your profile page. The connector is entirely optional; with HA_URL unset it
never starts, and no failure here can touch the stream.
"""

import os
import sys
import json
import time
import queue
import socket
import threading
import urllib.request
import urllib.error
import ssl

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import presence_rules  # noqa: E402

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
STATE_JSON = os.path.join(CONFIG_DIR, "ha_state.json")
STATUS_JSON = os.path.join(CONFIG_DIR, "ha_status.json")
EVENTS_FILE = os.path.join(CONFIG_DIR, "events.jsonl")

HA_URL = os.getenv("HA_URL", "").strip().rstrip("/")
import secrets_store  # noqa: E402
HA_TOKEN = secrets_store.get("ha_token").strip()
HA_VERIFY_TLS = os.getenv("HA_VERIFY_TLS", "true").lower() != "false"
HA_EVENTS = os.getenv("HA_EVENTS", "true").lower() != "false"
HA_EVENT_PREFIX = (os.getenv("HA_EVENT_PREFIX", "vantagecam").strip() or "vantagecam")
# Domains worth caching. Everything else in a typical HA is thousands of
# sensors nobody would ever write a presence rule against.
HA_DOMAINS = tuple(d.strip() for d in os.getenv(
    "HA_DOMAINS",
    "person,device_tracker,zone,input_boolean,binary_sensor,calendar,schedule,switch,input_select"
).split(",") if d.strip())

TICK_SECONDS = 30            # presence re-evaluation even with no HA traffic
REST_POLL_SECONDS = 10       # fallback cadence without websockets
EVENT_POLL_SECONDS = 2       # how often new timeline events are forwarded
REQUEST_TIMEOUT = 10


def log(msg):
    import redact
    print(redact.redact(f"[HA] {msg}"), flush=True)


def configured():
    return bool(HA_URL and HA_TOKEN)


# ---------------------------------------------------------------- files

def _atomic_write(path, text):
    tmp = f"{path}.tmp"
    with open(tmp, "w") as f:
        f.write(text)
    os.replace(tmp, path)


class Cache:
    """Entity cache + status, written atomically and debounced."""

    def __init__(self):
        self.lock = threading.Lock()
        self.entities = {}
        self.dirty = False
        self.status = {"configured": configured(), "connected": False, "mode": None,
                       "ha_version": None, "error": "", "last_event": None,
                       "entity_count": 0, "events_sent": 0, "since": None}

    @staticmethod
    def _wanted(entity_id):
        return entity_id.split(".", 1)[0] in HA_DOMAINS

    def load_all(self, states):
        with self.lock:
            self.entities = {}
            for s in states or []:
                eid = s.get("entity_id", "")
                if self._wanted(eid):
                    self.entities[eid] = self._slim(s)
            self.status["entity_count"] = len(self.entities)
            self.dirty = True

    def update(self, new_state):
        if not new_state:
            return False
        eid = new_state.get("entity_id", "")
        if not self._wanted(eid):
            return False
        with self.lock:
            self.entities[eid] = self._slim(new_state)
            self.status["entity_count"] = len(self.entities)
            self.status["last_event"] = time.time()
            self.dirty = True
        return True

    @staticmethod
    def _slim(s):
        attrs = s.get("attributes") or {}
        return {"state": s.get("state"),
                "name": attrs.get("friendly_name") or s.get("entity_id"),
                "changed": s.get("last_changed")}

    def set_status(self, **kv):
        with self.lock:
            self.status.update(kv)
            self.dirty = True

    def flush(self, force=False):
        with self.lock:
            if not self.dirty and not force:
                return
            ents = dict(self.entities)
            st = dict(self.status)
            self.dirty = False
        try:
            _atomic_write(STATE_JSON, json.dumps({"updated": time.time(), "entities": ents}))
            _atomic_write(STATUS_JSON, json.dumps(st))
        except OSError as e:
            log(f"cannot write cache: {e}")


cache = Cache()


# ---------------------------------------------------------------- REST

def _ssl_ctx():
    if HA_URL.startswith("https") and not HA_VERIFY_TLS:
        ctx = ssl.create_default_context()
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
        return ctx
    return None


def rest(path, data=None, method=None):
    """One authenticated call to HA's REST API. Raises on failure."""
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(
        f"{HA_URL}{path}", data=body,
        method=method or ("POST" if body is not None else "GET"),
        headers={"Authorization": f"Bearer {HA_TOKEN}",
                 "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=REQUEST_TIMEOUT, context=_ssl_ctx()) as r:
        raw = r.read()
    return json.loads(raw) if raw else {}


def test_connection():
    """(ok, message, version) - used by the WebUI's Test button too."""
    if not configured():
        return False, "HA_URL and HA_TOKEN are not both set", None
    try:
        info = rest("/api/")
        cfg = rest("/api/config")
        return True, info.get("message", "API running."), cfg.get("version")
    except urllib.error.HTTPError as e:
        if e.code == 401:
            return False, "Home Assistant rejected the token (401). Create a new long-lived token.", None
        return False, f"Home Assistant answered HTTP {e.code}", None
    except (urllib.error.URLError, socket.error, ValueError) as e:
        return False, f"cannot reach {HA_URL}: {getattr(e, 'reason', e)}", None


# ---------------------------------------------------------------- events out

def _tick_safely(reason):
    try:
        presence_rules.tick()
    except Exception as e:                      # rules must never kill the link
        log(f"presence tick failed ({reason}): {e}")


class EventForwarder(threading.Thread):
    """Tails events.jsonl and fires each new entry into HA's event bus."""

    def __init__(self):
        super().__init__(daemon=True, name="ha-events")
        self.last_ts = time.time()          # do not replay history on start
        self.seen = set()

    def run(self):
        while True:
            try:
                self.forward_new()
            except Exception as e:
                log(f"event forward error: {e}")
            time.sleep(EVENT_POLL_SECONDS)

    def forward_new(self):
        if not HA_EVENTS or not cache.status.get("connected"):
            return
        try:
            import events
            recent = events.read(50, since=int(self.last_ts))
        except Exception:
            return
        for ev in reversed(recent):             # oldest first
            key = (ev.get("ts"), ev.get("type"), ev.get("msg"))
            if key in self.seen:
                continue
            etype = str(ev.get("type") or "event")
            payload = {"type": etype, "level": ev.get("level"), "message": ev.get("msg"),
                       "ts": ev.get("ts")}
            try:
                rest(f"/api/events/{HA_EVENT_PREFIX}_{etype}", payload)
                rest(f"/api/events/{HA_EVENT_PREFIX}_event", payload)
                cache.set_status(events_sent=cache.status.get("events_sent", 0) + 1)
                cache.flush()               # the counter is shown in the WebUI
            except Exception as e:
                log(f"could not fire {HA_EVENT_PREFIX}_{etype}: {e}")
                return                          # try again next pass
            self.seen.add(key)
            self.last_ts = max(self.last_ts, float(ev.get("ts") or 0))
        if len(self.seen) > 500:
            self.seen = set(list(self.seen)[-200:])


# ---------------------------------------------------------------- websocket

async def websocket_session():
    import websockets
    ws_url = HA_URL.replace("https://", "wss://", 1).replace("http://", "ws://", 1) + "/api/websocket"
    kwargs = {"ping_interval": 20, "ping_timeout": 20, "max_size": 16 * 1024 * 1024}
    if ws_url.startswith("wss") and not HA_VERIFY_TLS:
        kwargs["ssl"] = _ssl_ctx()
    async with websockets.connect(ws_url, **kwargs) as ws:
        hello = json.loads(await ws.recv())
        if hello.get("type") != "auth_required":
            raise RuntimeError(f"unexpected greeting: {hello.get('type')}")
        await ws.send(json.dumps({"type": "auth", "access_token": HA_TOKEN}))
        reply = json.loads(await ws.recv())
        if reply.get("type") != "auth_ok":
            raise PermissionError("Home Assistant rejected the token - create a new long-lived token")
        cache.set_status(connected=True, mode="websocket", error="",
                         ha_version=reply.get("ha_version"), since=time.time())
        log(f"connected to {HA_URL} (HA {reply.get('ha_version')}), websocket")

        await ws.send(json.dumps({"id": 1, "type": "get_states"}))
        await ws.send(json.dumps({"id": 2, "type": "subscribe_events",
                                  "event_type": "state_changed"}))
        import asyncio
        last_tick = time.time()
        while True:
            try:
                raw = await asyncio.wait_for(ws.recv(), timeout=TICK_SECONDS)
            except asyncio.TimeoutError:
                raw = None
            if raw is not None:
                msg = json.loads(raw)
                if msg.get("id") == 1 and msg.get("type") == "result":
                    cache.load_all(msg.get("result") or [])
                    cache.flush()
                    log(f"cached {cache.status['entity_count']} entities")
                    _tick_safely("initial states")
                elif msg.get("type") == "event":
                    data = (msg.get("event") or {}).get("data") or {}
                    if cache.update(data.get("new_state")):
                        cache.flush()
                        _tick_safely("state change")
                elif msg.get("type") == "result" and not msg.get("success", True):
                    log(f"HA refused request {msg.get('id')}: {msg.get('error')}")
            if time.time() - last_tick >= TICK_SECONDS:
                last_tick = time.time()
                _tick_safely("periodic")
                cache.flush()


def run_websocket_forever():
    import asyncio
    delay = 2
    while True:
        try:
            asyncio.run(websocket_session())
            delay = 2
        except PermissionError as e:
            cache.set_status(connected=False, error=str(e)); cache.flush(force=True)
            log(f"{e} - retrying in 60s")
            time.sleep(60)
            continue
        except Exception as e:
            cache.set_status(connected=False, error=str(e)[:200]); cache.flush(force=True)
            log(f"websocket lost ({str(e)[:120]}) - reconnecting in {delay}s")
        time.sleep(delay)
        delay = min(delay * 2, 60)


# ---------------------------------------------------------------- REST fallback

def run_rest_forever():
    log("websockets library unavailable - polling the REST API instead "
        f"(every {REST_POLL_SECONDS}s)")
    delay = REST_POLL_SECONDS
    while True:
        try:
            states = rest("/api/states")
            first = not cache.status.get("connected")
            cache.load_all(states)
            if first:
                cfg = {}
                try:
                    cfg = rest("/api/config")
                except Exception:
                    pass
                cache.set_status(connected=True, mode="rest", error="",
                                 ha_version=cfg.get("version"), since=time.time())
                log(f"connected to {HA_URL} (HA {cfg.get('version')}), REST polling")
            cache.set_status(last_event=time.time())
            cache.flush()
            _tick_safely("rest poll")
            delay = REST_POLL_SECONDS
        except Exception as e:
            cache.set_status(connected=False, error=str(e)[:200]); cache.flush(force=True)
            log(f"REST poll failed ({str(e)[:120]}) - retrying in {delay}s")
            delay = min(delay * 2, 120)
        time.sleep(delay)


# ---------------------------------------------------------------- main

def main():
    if not configured():
        log("HA_URL / HA_TOKEN not set - connector disabled")
        cache.flush(force=True)
        return 0
    if "help" in sys.argv[1:] or "test" in sys.argv[1:]:
        ok, msg, ver = test_connection()
        print(("OK: " if ok else "FAIL: ") + msg + (f" (HA {ver})" if ver else ""))
        return 0 if ok else 1
    cache.flush(force=True)
    if HA_EVENTS:
        EventForwarder().start()
    try:
        import websockets  # noqa: F401
        run_websocket_forever()
    except ImportError:
        run_rest_forever()
    return 0


if __name__ == "__main__":
    sys.exit(main())
