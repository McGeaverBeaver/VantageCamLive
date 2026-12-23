#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Automatic recovery for the vertical 9:16 broadcast.

The watchdog looks after the main broadcast. This does the same small job for
the vertical one: when YouTube is receiving the vertical stream but no
vertical broadcast is live, press Go Live on the broadcast that is waiting,
or make one when there is none.

Why it is needed: YouTube starts a broadcast by itself only when it sees a
stream begin. After a short interruption (a container update, a reconnect)
the stream is back before YouTube marked it as stopped, so the "begin" never
happens and the new broadcast sits at "ready" for ever - Studio shows
"Preparing stream".

Rules (decide() below, covered by tests/test_vertical_rescue.py):
  - Only when the vertical stream is switched on and YouTube reports its
    stream key as active.
  - The situation must last WAIT_SECONDS first, so YouTube's own auto-start
    gets its chance and a broadcast that is just starting is left alone.
  - At most MAX_ATTEMPTS tries per episode, RETRY_SECONDS apart.
  - Hands off while a sunrise rollover is handing the stream over.
  - The main broadcast is never touched.
  - A broadcast it starts or creates is set to keep running through short
    interruptions (auto-stop off), like the main one, so the next container
    update does not end it. Best effort.

It runs as a thread of the watchdog (start()), reads the YouTube snapshot the
whole app shares, and costs nothing while the vertical broadcast is live.
The WebUI button "Start it now" calls rescue_now().
"""

import json
import os
import tempfile
import threading
import time

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
STATUS_FILE = os.path.join(CONFIG_DIR, "vertical_rescue.json")

WAIT_SECONDS = int(os.getenv("VERTICAL_GO_LIVE_SECONDS", "120") or 120)
RETRY_SECONDS = 300
MAX_ATTEMPTS = 3
TICK_SECONDS = 30
GO_LIVE_LIFECYCLES = ("ready", "created", "testing", "testStarting")
CREATE_ENABLED = os.getenv("WATCHDOG_CREATE_BROADCAST", "true").lower() == "true"

_lock = threading.Lock()          # one rescue at a time (loop and button)


def _read_json(path, default):
    try:
        with open(path, "r", encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def _write_status(**data):
    try:
        fd, tmp = tempfile.mkstemp(prefix=".vr.", suffix=".tmp", dir=CONFIG_DIR)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(data, f)
        os.replace(tmp, STATUS_FILE)
    except OSError:
        pass


def vertical_settings():
    try:
        import vertical_stream
        data = _read_json(vertical_stream.SETTINGS_FILE, {})
        return data if isinstance(data, dict) else {}
    except Exception:
        return {}


def _rollover_busy(now):
    try:
        import broadcast_rollover
        if broadcast_rollover.hold_active(now):
            return True
        return bool(broadcast_rollover.load_state()["streams"]["vertical"]["job"])
    except Exception:
        return False


# ==============================================================================
#  What is wrong, if anything
# ==============================================================================

def assess(snap, enabled=True):
    """(verdict, text). Verdicts:
        off / unknown / no_ingest   nothing to do or nothing can be done
        live / starting             fine, or YouTube is busy starting it
        go_live                     a broadcast is waiting: press Go Live
        create                      YouTube receives the stream, no broadcast exists
        wrong_state                 a broadcast in a state Go Live does not apply to
    """
    if not enabled:
        return "off", "The vertical stream is switched off"
    if not isinstance(snap, dict) or not snap.get("available"):
        return "unknown", "YouTube could not be asked"
    block = snap.get("vertical")
    if not isinstance(block, dict):
        return "unknown", "No vertical stream key is set"
    ingest = block.get("ingest") or {}
    b = block.get("broadcast")
    if b and b.get("lifecycle") == "live":
        return "live", "The vertical broadcast is live"
    if b and b.get("lifecycle") == "liveStarting":
        return "starting", "YouTube is starting the vertical broadcast"
    if not ingest.get("id"):
        return "no_ingest", "The vertical stream key was not found on the channel"
    if ingest.get("stream_status") != "active":
        return "no_ingest", ("YouTube is not receiving the vertical stream "
                             f"(status {ingest.get('stream_status') or 'unknown'})")
    if not b:
        return "create", "YouTube is receiving the vertical stream, but there is no broadcast to show it in"
    if b.get("lifecycle") in GO_LIVE_LIFECYCLES:
        return "go_live", ("YouTube is receiving the vertical stream and a broadcast is ready, "
                           "but YouTube has not started it")
    return "wrong_state", f"The vertical broadcast is {b.get('lifecycle')}"


def new_state():
    return {"since": 0, "attempts": 0, "last_try": 0, "verdict": ""}


def decide(state, verdict, now, busy=False):
    """Should a rescue run now? Updates the episode bookkeeping in state."""
    if verdict not in ("go_live", "create"):
        if verdict in ("live", "off"):
            state.update(since=0, attempts=0, last_try=0)
        state["verdict"] = verdict
        return False
    if not state["since"] or state["verdict"] not in ("go_live", "create"):
        state["since"] = now
    state["verdict"] = verdict
    if busy or now - state["since"] < WAIT_SECONDS:
        return False
    if verdict == "create" and not CREATE_ENABLED:
        return False
    if state["attempts"] >= MAX_ATTEMPTS:
        return False
    return not state["last_try"] or now - state["last_try"] >= RETRY_SECONDS


# ==============================================================================
#  The rescue
# ==============================================================================

def _refused_transition(error):
    text = getattr(error, "message", str(error)).lower()
    return "invalidtransition" in text or "invalid transition" in text


def _wait_for(yt, bid, wanted, sleep, limit=60):
    waited, lifecycle = 0, ""
    while waited < limit:
        sleep(5)
        waited += 5
        b = yt.get_broadcast(bid)
        if b is None:
            return None
        lifecycle = b.get("lifecycle")
        if lifecycle in wanted:
            break
    return lifecycle


RECONNECT_PAUSE = 15


def _press_go_live(yt, broadcast, log, sleep):
    bid, lifecycle = broadcast["id"], broadcast.get("lifecycle")
    if lifecycle in ("ready", "created") and broadcast.get("monitor_stream"):
        log("the broadcast has a preview stage - asking for it first")
        yt.transition(bid, "testing")
        lifecycle = _wait_for(yt, bid, ("testing", "live", "liveStarting"), sleep)
    elif lifecycle == "testStarting":
        lifecycle = _wait_for(yt, bid, ("testing", "live", "liveStarting"), sleep)
    if lifecycle not in ("live", "liveStarting"):
        yt.transition(bid, "live")
    return _wait_for(yt, bid, ("live",), sleep) or "gone"


def go_live(yt, broadcast, log, sleep=time.sleep, reconnect=None):
    """Take a waiting broadcast live. With a monitor stage YouTube wants
    'testing' first. YouTube can refuse Go Live for a key that is already
    sending ("Invalid transition", seen 2026-12-23); it does start a waiting
    broadcast by itself when the key connects, so `reconnect` (a function
    that makes the vertical feed reconnect) is the second way. Returns the
    lifecycle YouTube reports at the end."""
    bid = broadcast["id"]
    try:
        return _press_go_live(yt, broadcast, log, sleep)
    except Exception as e:
        if not _refused_transition(e) or reconnect is None:
            raise
        log(f"Go Live refused ({getattr(e, 'message', e)}) - reconnecting the vertical stream "
            "so YouTube starts the broadcast itself (the main stream is not touched)")
    try:
        yt.set_auto_start(bid, True)
    except Exception as e:
        log(f"auto-start left as it is ({getattr(e, 'message', e)})")
    if not reconnect():
        raise RuntimeError("the vertical stream could not be asked to reconnect")
    sleep(RECONNECT_PAUSE)
    return _wait_for(yt, bid, ("live",), sleep, limit=120) or "gone"


def _reconnect_feed():
    import vertical_stream
    return vertical_stream.request_reconnect(RECONNECT_PAUSE)


def create(yt, snap, log):
    """Make a broadcast for the vertical stream key, modelled on the last
    vertical broadcast (else on the main one), and bind the key to it."""
    block = snap.get("vertical") or {}
    stream_id = (block.get("ingest") or {}).get("id")
    main = snap.get("broadcast") or {}
    template = None
    try:
        for b in yt.list_broadcasts("completed", 15):
            if b.get("bound_stream_id") == stream_id:
                template = b
                break
    except Exception as e:
        log(f"could not read earlier broadcasts ({getattr(e, 'message', e)})")
    source = template or main
    title = source.get("title") or "Live stream"
    if not template:
        try:        # the main title may be a weather-alert title: start from the normal one
            import alert_titles
            title = alert_titles.title_for_new_broadcast(title) or title
        except Exception:
            pass
    privacy = source.get("privacy") or "public"
    if vertical_settings().get("follow_privacy", True) and main.get("privacy"):
        privacy = main["privacy"]
    # auto-start off: Go Live is asked for right after (YouTube refuses that
    # request for a broadcast it is meant to start itself)
    b = yt.insert_broadcast(title, source.get("description") or "", privacy, auto_start=False,
                            auto_stop=False, dvr=source.get("dvr"), latency=source.get("latency"))
    log(f"created broadcast {b['id']} ('{title}', {privacy})")
    b = yt.bind_broadcast(b["id"], stream_id)
    thumb = source.get("thumbnail") or ""
    if thumb and "_live" not in thumb:
        try:
            yt.copy_thumbnail(thumb, b["id"])
        except Exception:
            pass
    return b


def rescue(yt, yt_module, snap, verdict, log, record, sleep=time.sleep, reconnect=None):
    """Create (if needed) and go live. Returns (ok, message)."""
    try:
        if verdict == "create":
            broadcast = create(yt, snap, log)
        else:
            broadcast = (snap.get("vertical") or {}).get("broadcast")
            fresh = yt.get_broadcast(broadcast["id"])
            if fresh is None:
                return False, "the waiting broadcast is gone"
            if fresh.get("lifecycle") == "live":
                yt_module.invalidate_snapshot()
                return True, "the vertical broadcast is already live"
            broadcast = fresh
            try:
                if yt.set_auto_stop(broadcast["id"], False):
                    log("set to keep running through short interruptions (auto-stop off)")
            except Exception as e:
                log(f"auto-stop left as it is ({getattr(e, 'message', e)})")
        title = broadcast.get("title", "")
        log(f"pressing Go Live for '{title}' ({broadcast['id']}, {broadcast.get('lifecycle')})")
        lifecycle = go_live(yt, broadcast, log, sleep, reconnect=reconnect or _reconnect_feed)
    except Exception as e:
        message = getattr(e, "message", f"{type(e).__name__}: {e}")
        record(f"Vertical broadcast could not be started: {message}", "error")
        yt_module.invalidate_snapshot()
        return False, message
    yt_module.invalidate_snapshot()
    if lifecycle == "live":
        record(f"Vertical broadcast '{title}' taken live "
               + ("(created because there was none)" if verdict == "create" else "(YouTube had not started it)"),
               "success")
        try:        # the new vertical broadcast is now the channel's newest: let the main one follow
            import broadcast_rollover
            broadcast_rollover.main_after_vertical("the vertical broadcast was started again", log=print)
        except Exception as e:
            log(f"main rollover not asked for ({type(e).__name__}: {e})")
        return True, f"the vertical broadcast '{title}' is live"
    record(f"Vertical broadcast asked to go live, but YouTube reports it as {lifecycle}", "warn")
    return False, f"YouTube reports the broadcast as {lifecycle}"


# ==============================================================================
#  Loop and button
# ==============================================================================

def _log(message):
    print(f"[Vertical] recovery: {message}", flush=True)


def _record(message, level="info"):
    try:
        import events
        events.record("vertical", message, level)
    except Exception:
        pass


def _snapshot(yt_module, max_age=None):
    return yt_module.snapshot(stream_key=yt_module._secret("youtube_key"), max_age=max_age)


def tick(state, now=None, yt_module=None, log=_log, record=_record, sleep=time.sleep):
    now = time.time() if now is None else now
    enabled = bool(vertical_settings().get("enabled"))
    if not enabled:
        decide(state, "off", now)
        return state
    if yt_module is None:
        import youtube_api as yt_module
    snap = _snapshot(yt_module)
    verdict, text = assess(snap, enabled)
    before = state["verdict"]
    if not decide(state, verdict, now, _rollover_busy(now)):
        if verdict != before and verdict in ("go_live", "create"):
            log(f"{text} - waiting {WAIT_SECONDS}s before stepping in")
        elif verdict == "live" and before in ("go_live", "create"):
            log("the vertical broadcast is live")
        return state
    with _lock:
        snap = _snapshot(yt_module, max_age=0)          # never act on an old picture
        verdict, text = assess(snap, enabled)
        if verdict not in ("go_live", "create"):
            decide(state, verdict, now)
            return state
        state["attempts"] += 1
        state["last_try"] = now
        log(f"{text} - stepping in (attempt {state['attempts']} of {MAX_ATTEMPTS})")
        ok, message = rescue(yt_module.client(), yt_module, snap, verdict, log, record, sleep)
    log(message if ok else f"not started: {message}")
    _write_status(at=int(now), ok=ok, message=message)
    if not ok and state["attempts"] >= MAX_ATTEMPTS:
        log("giving up until the vertical stream is live again or 'Start it now' is pressed")
        record("Vertical broadcast could not be started automatically - press Start it now on the "
               "Broadcasts page, or check YouTube Studio", "error")
    return state


def rescue_now(yt_module=None, log=_log, record=_record, sleep=time.sleep):
    """The WebUI button. Returns (ok, message)."""
    if yt_module is None:
        import youtube_api as yt_module
    if not vertical_settings().get("enabled"):
        return False, "The vertical stream is switched off."
    if not _lock.acquire(blocking=False):
        return False, "It is already being started. Give it a minute."
    try:
        snap = _snapshot(yt_module, max_age=0)
        verdict, text = assess(snap, True)
        if verdict == "live":
            return True, "The vertical broadcast is already live."
        if verdict not in ("go_live", "create"):
            return False, text + "."
        if _rollover_busy(time.time()):
            return False, "A sunrise rollover is running. Try again in a minute."
        ok, message = rescue(yt_module.client(), yt_module, snap, verdict, log, record, sleep)
        _write_status(at=int(time.time()), ok=ok, message=message)
        return ok, message[:1].upper() + message[1:] + "."
    finally:
        _lock.release()


def run(stop=None):
    state = new_state()
    while stop is None or not stop.is_set():
        try:
            tick(state)
        except Exception as e:
            _log(f"{type(e).__name__}: {e}")
        time.sleep(TICK_SECONDS)


def start():
    """Started by the watchdog. A daemon thread: it ends with the watchdog."""
    thread = threading.Thread(target=run, daemon=True, name="vertical-rescue")
    thread.start()
    return thread
