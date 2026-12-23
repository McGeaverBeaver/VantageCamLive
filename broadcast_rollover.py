#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Sunrise broadcast rollover: shortly before local sunrise, hand a YouTube
stream over from its running broadcast to a fresh one.

A broadcast that runs for weeks is one endless video that never shows up as a
new live video. Rolling over gives the channel a new live video (and
subscribers with "All notifications" a new "is live" notification).

REPLAYS / ARCHIVE (decided with Bob, 2026-12-23: not wanted for now).
A rollover does NOT by itself leave a replay of each day. YouTube only
archives streams under 12 hours ("If your stream exceeds 12 hours, it may not
be captured at all", https://support.google.com/youtube/answer/6247592), and
a sunrise-to-sunrise broadcast runs about 24. If replays are ever wanted, the
way is a second daily rollover (for example at sunset) so every broadcast
stays under 12 hours; nothing here does that today.

NOTIFICATIONS. YouTube sends a viewer at most 3 notifications per channel in
24 hours, counting every new live broadcast of both streams
(https://support.google.com/youtube/answer/7389684). Sunrise uses one per
rolled-over stream; the weather-alert rollover (on_alert) is kept to one per
stream per ALERT_MIN_GAP for that reason.

Everything is OFF by default, per stream (main 16:9, vertical 9:16).

How a rollover goes (advance() below, covered by tests/test_broadcast_rollover.py).
The encoder is never touched: YouTube lets one stream key feed several
broadcasts, so the new broadcast is made ready FIRST and the old one is ended
only once the new one is on air.

    create   a new broadcast, modelled on the running one (title, description,
             visibility, DVR, latency, auto start/stop)
    bind     the same stream key to it
    dress    thumbnail, category, tags, embedding (best effort, once)
    live     ask YouTube to take it live
    wait     until YouTube reports it live
    finish   end the old broadcast (its alert title, if any, goes back to the
             normal one first; the new broadcast carries the alert title on)
    settle   check the new broadcast is still live a few seconds later

Until "finish" nothing has changed for viewers, so a failure before that
leaves the old broadcast running as if nothing happened (the unused new one
is deleted). Every step is written to broadcast_rollover_state.json before
the next one starts, so a container restart resumes where it stopped and
never creates a second broadcast.

Protection:
  - One rollover per stream per local day (last_date in the state file).
  - It only starts inside the window [sunrise - minutes, + WINDOW_SECONDS).
  - It is skipped, with the reason logged, when the stream is not live, its
    ingest is not active, or its broadcast is younger than FRESH_SECONDS.
  - Failed YouTube calls are retried with a growing pause, MAX_ATTEMPTS times.
  - While a rollover runs, rollover_hold tells the watchdog not to start a
    recovery; it expires by itself, so a failed rollover is still rescued.

Sunrise is calculated here (NOAA's sunrise equation, about a minute
accurate), so no web service can make a rollover late or missed.

Files (config folder): broadcast_rollover.json (settings),
broadcast_rollover_state.json, broadcast_rollover_request.json (the "Roll
over now" button), rollover_hold.
CLI:  broadcast_rollover.py run      the loop start.sh keeps running
      broadcast_rollover.py status   print the view the WebUI shows
"""

import datetime
import json
import math
import os
import sys
import tempfile
import time

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
SETTINGS_FILE = os.path.join(CONFIG_DIR, "broadcast_rollover.json")
STATE_FILE = os.path.join(CONFIG_DIR, "broadcast_rollover_state.json")
REQUEST_FILE = os.path.join(CONFIG_DIR, "broadcast_rollover_request.json")
HOLD_FILE = os.path.join(CONFIG_DIR, "rollover_hold")

STREAMS = ("main", "vertical")
LABELS = {"main": "Main 16:9", "vertical": "Vertical 9:16"}
ALERT_MIN_GAP = 6 * 3600      # a stream is rolled over for a weather alert at most this often
DEFAULTS = {"main_enabled": False, "vertical_enabled": False, "on_alert": False, "minutes_before": 5,
            "main_last": False}
# YouTube sends a channel's /live address (and the "live" badge on the channel
# page) to the public broadcast that started most recently. So the vertical
# stream is always rolled over first and the main one last, and with
# main_last on, any new vertical broadcast (rollover or automatic recovery)
# is followed by a fresh main broadcast.
START_ORDER = ("vertical", "main")
FOLLOW_MIN_GAP = 30 * 60      # a flapping vertical stream cannot roll the main one over and over
MINUTES_MAX = 120

# Cook's Bay, Innisfil - used only when the weather location is not set
FALLBACK_LAT, FALLBACK_LON = 44.23, -79.53
FALLBACK_TZ = "America/Toronto"

WINDOW_SECONDS = 30 * 60      # a rollover may start this long after its time
FRESH_SECONDS = 2 * 3600      # a broadcast younger than this is not rolled over on schedule
PREFLIGHT_SECONDS = 60        # how often "is it live?" is asked while waiting in the window
JOB_LIMIT_SECONDS = 20 * 60   # a rollover that has not gone live by then is given up
MAX_ATTEMPTS = 6
LIVE_WAIT_SECONDS = 90
RECONNECT_PAUSE = 15          # seconds the vertical feed stays away so YouTube sees it reconnect
SETTLE_SECONDS = 15
HOLD_SECONDS = 300
REQUEST_MAX_AGE = 600
IDLE_TICK, BUSY_TICK = 20, 5
STEPS = ("create", "bind", "dress", "live", "wait", "finish", "settle")
STEP_TEXT = {
    "create": "Creating the new broadcast",
    "bind": "Connecting the stream key to the new broadcast",
    "dress": "Copying thumbnail and details",
    "live": "Taking the new broadcast live",
    "wait": "Waiting for YouTube to report the new broadcast live",
    "finish": "Ending the old broadcast",
    "settle": "Checking the new broadcast after the handover",
}


# ==============================================================================
#  Files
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
    fd, tmp = tempfile.mkstemp(prefix=".ro.", suffix=".tmp", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(data, f, indent=1, ensure_ascii=False)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def sanitize(raw):
    raw = raw if isinstance(raw, dict) else {}
    out = dict(DEFAULTS)
    for key in ("main_enabled", "vertical_enabled", "main_last", "on_alert"):
        out[key] = raw.get(key) is True
    try:
        minutes = int(float(raw.get("minutes_before", DEFAULTS["minutes_before"])))
    except (TypeError, ValueError):
        minutes = DEFAULTS["minutes_before"]
    out["minutes_before"] = max(0, min(MINUTES_MAX, minutes))
    return out


def load_settings():
    return sanitize(_read_json(SETTINGS_FILE, {}))


def save_settings(raw):
    settings = sanitize(raw)
    _write_json(SETTINGS_FILE, settings)
    return settings


def new_stream_state():
    return {"last_date": "", "last_at": 0, "last_status": "", "last_note": "",
            "last_old": "", "last_new": "", "closed_date": "", "waiting": "",
            "checked": 0, "job": None}


def load_state():
    raw = _read_json(STATE_FILE, {})
    streams = raw.get("streams") if isinstance(raw, dict) else None
    state = {"streams": {}}
    for s in STREAMS:
        st = new_stream_state()
        got = streams.get(s) if isinstance(streams, dict) else None
        if isinstance(got, dict):
            for k, v in st.items():
                if k == "job":
                    job = got.get("job")
                    st["job"] = job if isinstance(job, dict) and job.get("step") in STEPS else None
                elif isinstance(v, int):
                    if isinstance(got.get(k), (int, float)) and not isinstance(got.get(k), bool):
                        st[k] = int(got[k])
                elif isinstance(got.get(k), str):
                    st[k] = got[k]
        state["streams"][s] = st
    return state


def save_state(state):
    try:
        _write_json(STATE_FILE, state)
    except OSError:
        pass


# ---- watchdog hold ----------------------------------------------------------

def set_hold(until):
    try:
        _write_json(HOLD_FILE, {"until": int(until)})
    except OSError:
        pass


def clear_hold():
    try:
        os.remove(HOLD_FILE)
    except OSError:
        pass


def hold_active(now=None):
    """True while a rollover is handing over (read by the watchdog). The file
    carries its own end time, so a crashed rollover cannot hold forever."""
    now = time.time() if now is None else now
    data = _read_json(HOLD_FILE, None)
    until = data.get("until") if isinstance(data, dict) else None
    return isinstance(until, (int, float)) and now < until <= now + HOLD_SECONDS + 60


# ---- "Roll over now" ---------------------------------------------------------

def request_now(stream, now=None, reason="manual"):
    if stream not in STREAMS:
        raise ValueError("unknown stream")
    now = time.time() if now is None else now
    data = _read_json(REQUEST_FILE, {})
    data = data if isinstance(data, dict) else {}
    data[stream] = int(now) if reason == "manual" else {"at": int(now), "reason": reason}
    _write_json(REQUEST_FILE, data)


def alert_started(name, now=None, log=None):
    """A new weather alert just went into the titles. With on_alert on, ask
    for a rollover of every stream whose sunrise rollover is switched on, so
    the alert starts a fresh broadcast (a new live video, a new notification).
    At most once per stream per ALERT_MIN_GAP. Returns the streams asked for."""
    now = time.time() if now is None else now
    settings = load_settings()
    if not settings["on_alert"]:
        return []
    state = load_state()
    asked = []
    for stream in START_ORDER:
        if not settings[f"{stream}_enabled"]:
            continue
        st = state["streams"][stream]
        if st["job"]:
            continue
        if st["last_status"] == "ok" and now - st["last_at"] < ALERT_MIN_GAP:
            if log:
                log(f"[Rollover] {LABELS[stream]}: not rolled over for '{name}' "
                    f"(it was rolled over less than {ALERT_MIN_GAP // 3600} hours ago)")
            continue
        request_now(stream, now, reason="alert")
        asked.append(stream)
    if asked and log:
        log(f"[Rollover] new weather alert '{name}': rollover asked for "
            + " and ".join(LABELS[s] for s in asked))
    return asked


def main_after_vertical(reason, now=None, log=None):
    """A new vertical broadcast just went live. With main_last on, ask for a
    main rollover so the main broadcast is the newest again. Returns True
    when it was asked for."""
    now = time.time() if now is None else now
    if not load_settings()["main_last"]:
        return False
    main = load_state()["streams"]["main"]
    if main["job"]:
        return False
    if main["last_status"] == "ok" and now - main["last_at"] < FOLLOW_MIN_GAP:
        if log:
            log("[Rollover] Main 16:9: not rolled over after the new vertical broadcast "
                "(it was rolled over less than 30 minutes ago)")
        return False
    request_now("main", now)
    if log:
        log(f"[Rollover] Main 16:9: rollover asked for so it stays the channel's live link ({reason})")
    return True


def take_request(stream, now):
    """"manual" or "alert" once for a fresh request for this stream, else
    False; the request is removed."""
    data = _read_json(REQUEST_FILE, {})
    if not isinstance(data, dict) or stream not in data:
        return False
    at = data.pop(stream)
    try:
        if data:
            _write_json(REQUEST_FILE, data)
        else:
            os.remove(REQUEST_FILE)
    except OSError:
        pass
    reason = "manual"
    if isinstance(at, dict):
        at, reason = at.get("at"), "alert"
    if isinstance(at, (int, float)) and 0 <= now - at <= REQUEST_MAX_AGE:
        return reason
    return False


# ==============================================================================
#  Sunrise
# ==============================================================================

def location():
    """(lat, lon, timezone name, source). The weather location when it is
    set, else Cook's Bay."""
    try:
        lat, lon = float(os.getenv("WEATHER_LAT", "")), float(os.getenv("WEATHER_LON", ""))
        if not (-90 <= lat <= 90 and -180 <= lon <= 180):
            raise ValueError
        source = "weather location"
    except ValueError:
        lat, lon, source = FALLBACK_LAT, FALLBACK_LON, "Cook's Bay (no weather location set)"
    return lat, lon, os.getenv("WEATHER_TIMEZONE", "") or FALLBACK_TZ, source


def zone(name=None):
    from zoneinfo import ZoneInfo
    for candidate in (name or location()[2], FALLBACK_TZ):
        try:
            return ZoneInfo(candidate)
        except Exception:
            continue
    return datetime.timezone.utc


def _sunrise_epoch(ordinal, lat, lon):
    """Sunrise (epoch seconds) of the solar day whose noon falls on this
    proleptic ordinal date at this longitude; None in polar day or night."""
    n = ordinal - 730120 + 0.0008            # days since 2000-01-01 12:00
    j_star = n - lon / 360.0
    m = math.radians((357.5291 + 0.98560028 * j_star) % 360)
    c = 1.9148 * math.sin(m) + 0.02 * math.sin(2 * m) + 0.0003 * math.sin(3 * m)
    lam = math.radians((math.degrees(m) + c + 180 + 102.9372) % 360)
    transit = 2451545.0 + j_star + 0.0053 * math.sin(m) - 0.0069 * math.sin(2 * lam)
    sin_d = math.sin(lam) * math.sin(math.radians(23.4397))
    cos_d = math.cos(math.asin(sin_d))
    phi = math.radians(lat)
    cos_w = (math.sin(math.radians(-0.833)) - math.sin(phi) * sin_d) / (math.cos(phi) * cos_d)
    if not -1 <= cos_w <= 1:
        return None
    rise = transit - math.degrees(math.acos(cos_w)) / 360.0
    return (rise - 2440587.5) * 86400.0


def sunrise(day, lat=None, lon=None, tz=None):
    """Sunrise on this local date as epoch seconds, or None (polar)."""
    if lat is None or lon is None:
        lat, lon = location()[:2]
    tz = tz or zone()
    for shift in (0, -1, 1):
        at = _sunrise_epoch(day.toordinal() + shift, lat, lon)
        if at is not None and datetime.datetime.fromtimestamp(at, tz).date() == day:
            return at
    return None


def local_day(now, tz=None):
    return datetime.datetime.fromtimestamp(now, tz or zone()).date()


def schedule(settings, now, tz=None):
    """Times for the page and the trigger: today's sunrise and rollover time,
    and the next ones still ahead."""
    tz = tz or zone()
    lat, lon = location()[:2]
    today = local_day(now, tz)
    offset = settings["minutes_before"] * 60
    rise_today = sunrise(today, lat, lon, tz)
    out = {"day": today.isoformat(), "sunrise_today": rise_today,
           "rollover_today": rise_today - offset if rise_today is not None else None,
           "next_sunrise": None, "next_rollover": None}
    for ahead in range(0, 3):
        rise = sunrise(today + datetime.timedelta(days=ahead), lat, lon, tz)
        if rise is None:
            continue
        if out["next_sunrise"] is None and rise > now:
            out["next_sunrise"] = rise
        if out["next_rollover"] is None and rise - offset + WINDOW_SECONDS > now:
            out["next_rollover"] = rise - offset
            out["next_rollover_day"] = (today + datetime.timedelta(days=ahead)).isoformat()
    return out


# ==============================================================================
#  What is on air
# ==============================================================================

def _parse_time(text):
    try:
        return datetime.datetime.fromisoformat(str(text).replace("Z", "+00:00")).timestamp()
    except (TypeError, ValueError):
        return None


def vertical_on():
    try:
        import vertical_stream
        return bool(_read_json(vertical_stream.SETTINGS_FILE, {}).get("enabled"))
    except Exception:
        return False


def preflight(stream, snap, now, scheduled=True):
    """(ok, reason, broadcast, stream_id): can this stream be rolled over now?"""
    if not isinstance(snap, dict) or not snap.get("configured", True):
        return False, "the YouTube connection is not set up", None, None
    if not snap.get("available"):
        return False, f"YouTube could not be reached ({snap.get('note') or 'no answer'})", None, None
    if stream == "vertical":
        if not vertical_on():
            return False, "the vertical stream is switched off", None, None
        block = snap.get("vertical") or {}
        b, ingest = block.get("broadcast"), block.get("ingest") or {}
    else:
        b, ingest = snap.get("broadcast"), snap.get("ingest") or {}
    if not b or b.get("state") != "active" or b.get("lifecycle") != "live":
        return False, "no broadcast is live on this stream", None, None
    if not ingest.get("id"):
        return False, "the stream key was not found on the channel", None, None
    if b.get("bound_stream_id") and b["bound_stream_id"] != ingest["id"]:
        return False, "the live broadcast uses another stream key", None, None
    if ingest.get("stream_status") != "active":
        return False, f"YouTube is not receiving the stream (status {ingest.get('stream_status') or 'unknown'})", None, None
    if scheduled:
        started = _parse_time(b.get("actual_start"))
        if started and now - started < FRESH_SECONDS:
            return False, "fresh", b, ingest["id"]
    return True, "", b, ingest["id"]


# ==============================================================================
#  One rollover, step by step
# ==============================================================================

def new_job(stream, broadcast, stream_id, day, now, manual=False):
    keep = ("id", "title", "description", "privacy", "dvr", "latency", "auto_start",
            "auto_stop", "thumbnail", "watch_url")
    return {"step": "create", "stream": stream, "day": day, "manual": bool(manual), "stream_id": stream_id,
            "old": {k: broadcast.get(k) for k in keep}, "new_id": "", "new_url": "",
            "started": int(now), "attempts": 0, "retry_after": 0, "asked_live": 0,
            "ended_old": 0, "error": "", "notes": []}


def _is_transition_refusal(error):
    text = getattr(error, "message", str(error)).lower()
    return "invalidtransition" in text or "invalid transition" in text


def _reconnect_vertical(job, yt, log, why):
    """Second way to start the new vertical broadcast: switch its auto-start
    on and reconnect the 9:16 feed. Returns False when that cannot be done."""
    try:
        import vertical_stream
        yt.set_auto_start(job["new_id"], True)
        if not vertical_stream.request_reconnect(RECONNECT_PAUSE):
            return False
    except Exception as e:
        log(f"could not reconnect the vertical stream ({getattr(e, 'message', e)})")
        return False
    log(f"Go Live refused ({why}) - reconnecting the vertical stream so YouTube starts "
        "the new broadcast itself (the main stream is not touched)")
    return True


def _dress(job, yt, log):
    """Thumbnail and video details. Never fails the rollover."""
    old, new_id = job["old"], job["new_id"]
    thumb = old.get("thumbnail") or ""
    # "..._live.jpg" is YouTube's own moving preview: copying it would freeze
    # one frame as the picture of the new broadcast
    if thumb and "_live" not in thumb:
        try:
            yt.copy_thumbnail(thumb, new_id)
            job["notes"].append("thumbnail copied")
        except Exception as e:
            log(f"thumbnail not copied ({getattr(e, 'message', e)})")
    try:
        copied = yt.copy_video_details(old["id"], new_id)
        if copied:
            job["notes"].append("copied " + ", ".join(copied))
    except Exception as e:
        log(f"category and tags not copied ({getattr(e, 'message', e)})")


def _hand_over_titles(job, yt, log):
    try:
        import alert_titles
        normal = alert_titles.handover(job["old"]["id"], job["new_id"], yt)
        if normal:
            job["notes"].append("alert title carried over")
            log(f"the old broadcast's title went back to '{normal}'; the new one keeps the alert title")
    except Exception as e:
        log(f"alert title handover skipped ({type(e).__name__}: {e})")


def advance(job, yt, now, log=lambda m: None):
    """Do the next step. Returns None while the rollover is still going,
    ("ok", note) when it is done, ("failed", note) when it is over without
    success. YouTubeError from a step is the caller's to count and retry."""
    step = job["step"]
    old = job["old"]
    if step == "create":
        b = yt.insert_broadcast(old.get("title") or "Live stream", old.get("description") or "",
                                old.get("privacy") or "public",
                                # off: Go Live is asked for below. With it on,
                                # YouTube refuses that request ("Invalid transition")
                                auto_start=False,
                                auto_stop=old.get("auto_stop") is not False,
                                dvr=old.get("dvr"), latency=old.get("latency"))
        job.update(new_id=b["id"], new_url=b.get("watch_url", ""), step="bind")
        log(f"created broadcast {b['id']} ('{b.get('title', '')}', {b.get('privacy')})")
    elif step == "bind":
        yt.bind_broadcast(job["new_id"], job["stream_id"])
        job["step"] = "dress"
        log("stream key connected to the new broadcast")
    elif step == "dress":
        job["step"] = "live"          # first: a crash in here must not repeat it
        _dress(job, yt, log)
    elif step == "live":
        b = yt.get_broadcast(job["new_id"])
        if b is None:
            return "failed", "the new broadcast disappeared before it went live"
        if b.get("lifecycle") in ("live", "liveStarting"):
            job.update(step="wait", asked_live=int(now))
            log(f"YouTube is already starting the new broadcast ({b.get('lifecycle')})")
            return None
        try:
            lifecycle = yt.transition(job["new_id"], "live")
        except Exception as e:
            if not _is_transition_refusal(e) or job.get("reconnected") or job.get("stream") != "vertical":
                raise
            # YouTube refuses Go Live for a second broadcast on a key that is
            # already sending (seen 2026-12-23). It does start a waiting
            # broadcast by itself at the moment the key connects, so the
            # vertical feed reconnects once. Never done for the main stream.
            if not _reconnect_vertical(job, yt, log, getattr(e, "message", e)):
                raise
            job.update(step="wait", asked_live=int(now) + RECONNECT_PAUSE, reconnected=int(now))
            return None
        job.update(step="wait", asked_live=int(now))
        log(f"Go Live accepted (lifecycle {lifecycle})")
    elif step == "wait":
        b = yt.get_broadcast(job["new_id"])
        if b is None:
            return "failed", "the new broadcast disappeared before it went live"
        if b.get("lifecycle") == "live":
            job["step"] = "finish"
            log("the new broadcast is live")
        elif now - job["asked_live"] > LIVE_WAIT_SECONDS:
            job["step"] = "live"
            job["attempts"] += 1
            job["error"] = f"still {b.get('lifecycle')} after {LIVE_WAIT_SECONDS}s"
            log(f"new broadcast {job['error']} - asking again")
    elif step == "finish":
        if job["new_id"] and job["new_id"] != old["id"]:
            _hand_over_titles(job, yt, log)
            yt.transition(old["id"], "complete")
            log(f"old broadcast {old['id']} ended")
        job.update(step="settle", ended_old=int(now))
    elif step == "settle":
        if now - job["ended_old"] < SETTLE_SECONDS:
            return None
        b = yt.get_broadcast(job["new_id"])
        if b is None or b.get("lifecycle") != "live":
            return "failed", ("the new broadcast was no longer live after the old one ended "
                              f"(now {b.get('lifecycle') if b else 'gone'}) - the watchdog takes over")
        note = "New broadcast live, old one ended"
        if job["notes"]:
            note += " (" + ", ".join(job["notes"]) + ")"
        return "ok", note
    return None


def _backoff(attempts):
    return min(300, 20 * 2 ** max(0, attempts - 1))


def _past_point_of_return(job):
    return job["step"] in ("finish", "settle")


def _abandon(job, yt, log):
    """Give up before the old broadcast was touched: remove the unused new one."""
    if not job.get("new_id"):
        return
    try:
        b = yt.get_broadcast(job["new_id"])
        if b and b.get("lifecycle") in ("created", "ready"):
            yt.delete_broadcast(job["new_id"])
            log(f"unused broadcast {job['new_id']} deleted")
        elif b:
            log(f"broadcast {job['new_id']} is {b.get('lifecycle')} - left alone, check it in YouTube Studio")
    except Exception as e:
        log(f"could not remove the unused broadcast {job['new_id']} ({getattr(e, 'message', e)})")


def run_job(stream, st, yt, now, log, record):
    """Advance this stream's job by one step and keep the books. Returns True
    while the job is still going."""
    job = st["job"]
    if now < job.get("retry_after", 0):
        return True
    result = None
    if not _past_point_of_return(job) and now - job["started"] > JOB_LIMIT_SECONDS:
        result = ("failed", f"not live after {JOB_LIMIT_SECONDS // 60} minutes"
                            + (f" ({job['error']})" if job.get("error") else ""))
    else:
        if job["step"] in ("live", "wait", "finish", "settle"):
            set_hold(now + HOLD_SECONDS)
        try:
            result = advance(job, yt, now, lambda m: log(f"[Rollover] {LABELS[stream]}: {m}"))
        except Exception as e:
            message = getattr(e, "message", f"{type(e).__name__}: {e}")
            job["attempts"] += 1
            job["error"] = message
            job["retry_after"] = int(now) + _backoff(job["attempts"])
            log(f"[Rollover] {LABELS[stream]}: {STEP_TEXT[job['step']].lower()} failed "
                f"({message}) - attempt {job['attempts']} of {MAX_ATTEMPTS}")
            if job["attempts"] >= MAX_ATTEMPTS:
                result = ("failed", f"{STEP_TEXT[job['step']].lower()} failed {MAX_ATTEMPTS} times: {message}")
    if result is None:
        return True
    status, note = result
    if status == "failed":
        if _past_point_of_return(job):
            note += ". The old broadcast may still be live: end it in YouTube Studio if it is"
        else:
            _abandon(job, yt, lambda m: log(f"[Rollover] {LABELS[stream]}: {m}"))
            note += ". The running broadcast was left as it is"
    # A day is used up by a success, by a failure after the handover began
    # (the new broadcast exists), and by a scheduled attempt that gave up.
    if status == "ok" or _past_point_of_return(job):
        if not job.get("manual") or status == "ok":
            st["last_date"] = job["day"]
    if not job.get("manual"):
        st["closed_date"] = job["day"]
    st.update(last_at=int(now), last_status=status, last_note=note,
              last_old=job["old"].get("id") or "", last_new=job.get("new_id") or "",
              waiting="", job=None)
    clear_hold()
    log(f"[Rollover] {LABELS[stream]}: {note}")
    record(f"{LABELS[stream]} broadcast rollover: {note}", "success" if status == "ok" else "error")
    return False


# ==============================================================================
#  Loop
# ==============================================================================

def _log(message):
    print(message, flush=True)


def _record(message, level="info"):
    try:
        import events
        events.record("rollover", message, level)
    except Exception:
        pass


def _fresh_snapshot(yt_module):
    return yt_module.snapshot(stream_key=yt_module._secret("youtube_key"), max_age=0)


def tick(now=None, yt_module=None, log=_log, record=_record):
    """One pass. Returns True while a rollover is running (tick again soon)."""
    now = time.time() if now is None else now
    settings = load_settings()
    state = load_state()
    before = json.dumps(state, sort_keys=True)
    if yt_module is None:
        import youtube_api as yt_module
    plan = None
    busy = False
    for stream in START_ORDER:
        st = state["streams"][stream]
        if st["job"]:
            busy = run_job(stream, st, yt_module.client(), now, log, record)
            if not busy:
                yt_module.invalidate_snapshot()
            save_state(state)
            if not busy and stream == "vertical" and st["last_status"] == "ok" and st["last_at"] == int(now):
                main = state["streams"]["main"]
                today = local_day(now).isoformat()
                due_anyway = (settings["main_enabled"] and main["last_date"] != today
                              and main["closed_date"] != today)
                if not due_anyway:
                    main_after_vertical("the vertical stream was rolled over", now, log)
            # one stream at a time: the other one starts on a later pass
            return True
        manual = take_request(stream, now)
        if not manual:
            if not settings[f"{stream}_enabled"]:
                st["waiting"] = ""
                continue
            plan = plan or schedule(settings, now)
            start, day = plan["rollover_today"], plan["day"]
            if start is None or st["last_date"] == day or st["closed_date"] == day:
                continue
            if now < start:
                continue
            if now >= start + WINDOW_SECONDS:
                if st["waiting"]:
                    note = f"Skipped: {st['waiting']}"
                    st.update(last_at=int(now), last_status="skipped", last_note=note,
                              closed_date=day, waiting="")
                    log(f"[Rollover] {LABELS[stream]}: {note}")
                    record(f"{LABELS[stream]} broadcast rollover skipped: {note[9:]}", "warn")
                continue
            if now - st["checked"] < PREFLIGHT_SECONDS:
                continue
        st["checked"] = int(now)
        day = local_day(now).isoformat()
        ok, reason, broadcast, stream_id = preflight(stream, _fresh_snapshot(yt_module), now,
                                                     scheduled=manual != "manual")
        if ok:
            st["job"] = new_job(stream, broadcast, stream_id, day, now, manual)
            st["waiting"] = ""
            why = {"manual": "asked for by hand", "alert": "a new weather alert"}.get(manual, "before sunrise")
            log(f"[Rollover] {LABELS[stream]}: starting ({why}) "
                f"from '{broadcast.get('title', '')}' ({broadcast.get('id')})")
            record(f"{LABELS[stream]} broadcast rollover started", "info")
            save_state(state)
            return True
        if reason == "fresh" and manual == "alert":
            log(f"[Rollover] {LABELS[stream]}: not rolled over for the weather alert "
                "(the running broadcast started less than two hours ago)")
        elif reason == "fresh":
            note = "Skipped: the running broadcast started less than two hours ago"
            st.update(last_at=int(now), last_status="skipped", last_note=note, closed_date=day, waiting="")
            log(f"[Rollover] {LABELS[stream]}: {note}")
        elif manual:
            note = f"Not rolled over: {reason}"
            st.update(last_at=int(now), last_status="failed", last_note=note)
            log(f"[Rollover] {LABELS[stream]}: {note}")
            record(f"{LABELS[stream]} broadcast rollover not started: {reason}", "warn")
        elif st["waiting"] != reason:
            st["waiting"] = reason
            log(f"[Rollover] {LABELS[stream]}: waiting - {reason}")
    if json.dumps(state, sort_keys=True) != before:
        save_state(state)
    return busy


def run():
    _log("[Rollover] sunrise broadcast rollover ready")
    while True:
        busy = False
        try:
            busy = tick()
        except Exception as e:
            _log(f"[Rollover] {type(e).__name__}: {e}")
        time.sleep(BUSY_TICK if busy else IDLE_TICK)


# ==============================================================================
#  View
# ==============================================================================

def _stamp(at, tz, now=None):
    """'Thu Dec 24, 7:44 AM' in the camera's time zone."""
    if not at:
        return ""
    d = datetime.datetime.fromtimestamp(at, tz)
    hour = d.hour % 12 or 12
    return f"{d.strftime('%a %b')} {d.day}, {hour}:{d.minute:02d} {'AM' if d.hour < 12 else 'PM'}"


def view(now=None):
    now = time.time() if now is None else now
    settings = load_settings()
    state = load_state()
    lat, lon, tz_name, source = location()
    tz = zone(tz_name)
    plan = schedule(settings, now, tz)
    streams = {}
    for s in STREAMS:
        st = state["streams"][s]
        job = st["job"]
        nxt = None
        if settings[f"{s}_enabled"]:
            nxt = plan["next_rollover"]
            day = plan.get("next_rollover_day")
            if nxt is not None and day in (st["last_date"], st["closed_date"]):
                # today's is done: the next one is tomorrow's
                tomorrow = datetime.date.fromisoformat(day) + datetime.timedelta(days=1)
                rise = sunrise(tomorrow, lat, lon, tz)
                nxt = rise - settings["minutes_before"] * 60 if rise is not None else None
        streams[s] = {
            "label": LABELS[s], "enabled": settings[f"{s}_enabled"],
            "next": nxt, "next_text": _stamp(nxt, tz),
            "last_at": st["last_at"], "last_text": _stamp(st["last_at"], tz),
            "last_status": st["last_status"], "last_note": st["last_note"],
            "last_date": st["last_date"],
            "last_new": st["last_new"], "waiting": st["waiting"],
            "running": STEP_TEXT[job["step"]] if job else "",
            "error": (job or {}).get("error", ""),
        }
    return {
        "settings": settings, "minutes_max": MINUTES_MAX,
        "location": {"lat": lat, "lon": lon, "timezone": getattr(tz, "key", "UTC"), "source": source},
        "sunrise": plan["next_sunrise"], "sunrise_text": _stamp(plan["next_sunrise"], tz),
        "window_minutes": WINDOW_SECONDS // 60, "order": [LABELS[s] for s in START_ORDER],
        "vertical_on": vertical_on(),
        "streams": streams,
    }


def main(argv):
    command = argv[1] if len(argv) > 1 else "status"
    if command == "run":
        run()
    elif command == "status":
        print(json.dumps(view(), indent=2, ensure_ascii=False))
    else:
        print(__doc__)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
