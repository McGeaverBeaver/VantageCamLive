#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Weather-alert titles: while a weather alert is in force, the YouTube
broadcast's title names it; when it ends, the normal title comes back.

    weather.py  --(alerts_state.json)-->  alert_titles.py  --(YouTube API)--> title

Nothing here touches the encoder: it is two small API calls (2 quota units)
per change per broadcast, and none at all while nothing changes.

Rules (decide() below, covered by tests/test_alert_titles.py):
  - The YouTube API is called only when the alert in force changes, and at
    most once every `min_interval` seconds.
  - A failed alert check is "unknown", never "all clear": the title stays.
    It goes back only after CLEAR_CHECKS successful checks in a row with no
    alert.
  - With several alerts, the most severe one is named.
  - What was done is kept in alert_titles_state.json, so a restart in the
    middle of an alert changes nothing.
  - Before every write the live title is compared with the one this program
    set. A different one means somebody edited it by hand: it is left alone
    until the next new alert.

Files (config folder): alert_titles.json (settings), alert_titles_state.json.
CLI:  alert_titles.py run     the loop start.sh keeps running
      alert_titles.py status  print the view the WebUI shows
"""

import json
import os
import re
import sys
import tempfile
import time

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
SETTINGS_FILE = os.path.join(CONFIG_DIR, "alert_titles.json")
STATE_FILE = os.path.join(CONFIG_DIR, "alert_titles_state.json")
ALERTS_FILE = os.path.join(CONFIG_DIR, "alerts_state.json")   # written by weather.py

TITLE_MAX = 100
CLEAR_CHECKS = 2            # successful "no alert" checks before the title goes back
TICK_SECONDS = 30
ERROR_RETRY_SECONDS = 300   # wait after a refused or failed YouTube call
KINDS = ("warning", "watch", "advisory", "statement")
DEFAULT_TEMPLATE = "\U0001F534 LIVE: {alert}! {emoji} {location}"
DEFAULTS = {
    "enabled": False,
    "default_title": "",            # empty: put back the title the broadcast had before
    "vertical_default_title": "",   # empty: the vertical broadcast's title is never touched
    "template": DEFAULT_TEMPLATE,
    "kinds": {k: True for k in KINDS},
    "min_interval": 600,
}

_TYPE_RANK = {"WARNING": 4, "WATCH": 3, "ADVISORY": 2, "STATEMENT": 1}
_COLOR_RANK = {"red": 3, "orange": 2, "yellow": 1, "grey": 0}
_EMOJI = [   # first match wins
    (("TORNADO",), "\U0001F32A\uFE0F"),
    (("THUNDERSTORM", "LIGHTNING"), "\u26C8\uFE0F"),
    (("FREEZING RAIN", "FREEZING DRIZZLE", "ICE STORM", "FLASH FREEZE"), "\U0001F9CA"),
    (("SQUALL", "SNOW", "BLIZZARD", "WINTER"), "\U0001F328\uFE0F"),
    (("RAIN", "FLOOD"), "\U0001F327\uFE0F"),
    (("WIND", "GALE", "HURRICANE", "TROPICAL"), "\U0001F4A8"),
    (("FOG",), "\U0001F32B\uFE0F"),
    (("COLD", "FROST", "FREEZE", "WIND CHILL"), "\U0001F976"),
    (("HEAT", "HUMIDEX"), "\U0001F975"),
    (("AIR QUALITY", "SMOKE"), "\U0001F637"),
]
DEFAULT_EMOJI = "\u26A0\uFE0F"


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
    fd, tmp = tempfile.mkstemp(prefix=".at.", suffix=".tmp", dir=directory)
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


def clean_title(text, limit=TITLE_MAX):
    """One line, no angle brackets (YouTube refuses them), at most `limit` characters."""
    text = " ".join(str(text or "").replace("<", "").replace(">", "").split())
    return text[:limit].rstrip()


def sanitize(raw):
    raw = raw if isinstance(raw, dict) else {}
    s = {"enabled": bool(raw.get("enabled", DEFAULTS["enabled"]))}
    s["default_title"] = clean_title(raw.get("default_title", ""))
    s["vertical_default_title"] = clean_title(raw.get("vertical_default_title", ""))
    template = clean_title(raw.get("template", DEFAULT_TEMPLATE), 200)
    s["template"] = template if "{alert}" in template else DEFAULT_TEMPLATE
    kinds = raw.get("kinds") if isinstance(raw.get("kinds"), dict) else {}
    s["kinds"] = {k: bool(kinds.get(k, True)) for k in KINDS}
    try:
        interval = int(float(raw.get("min_interval", DEFAULTS["min_interval"])))
    except (TypeError, ValueError):
        interval = DEFAULTS["min_interval"]
    s["min_interval"] = max(60, min(3600, interval))
    return s


def load_settings():
    return sanitize(_read_json(SETTINGS_FILE, {}))


def save_settings(raw):
    s = sanitize(raw)
    _write_json(SETTINGS_FILE, s)
    return s


def new_state():
    return {"alert": "", "titles": {}, "hands_off": [], "clear_count": 0, "clear_seen": 0,
            "last_write": 0, "retry_after": 0, "note": "", "error": "",
            "rolled_for": ""}      # the alert a fresh broadcast was already asked for


def load_state():
    raw = _read_json(STATE_FILE, {})
    st = new_state()
    if isinstance(raw, dict):
        for k, v in st.items():
            got = raw.get(k)
            if isinstance(v, int) and not isinstance(v, bool):
                # times are saved as whole seconds, but accept any number
                if isinstance(got, (int, float)) and not isinstance(got, bool):
                    st[k] = int(got)
            elif isinstance(got, type(v)):
                st[k] = got
    st["titles"] = {str(b): e for b, e in st["titles"].items()
                    if isinstance(e, dict) and e.get("set")}
    st["hands_off"] = [str(b) for b in st["hands_off"]]
    return st


def save_state(state):
    try:
        _write_json(STATE_FILE, state)
    except OSError:
        pass


# ==============================================================================
#  The alert in force
# ==============================================================================

_COLOUR_FIRST = re.compile(
    r"^(RED|ORANGE|YELLOW|GREY|GRAY)\s+(WARNING|WATCH|ADVISORY|STATEMENT)\s*[-\u2013:]\s*(.+)$", re.I)
_SMALL_WORDS = {"And", "Or", "Of", "The", "For", "In", "On", "To"}


def clean_name(name):
    """'SNOW SQUALL WARNING' -> 'Snow Squall Warning'; Environment Canada's
    colour-first form 'Yellow Warning - Snowfall' -> 'Snowfall Warning'."""
    name = " ".join(str(name or "").replace("<", "").replace(">", "").split())
    m = _COLOUR_FIRST.match(name)
    if m:
        name = f"{m.group(3)} {m.group(2)}"
    name = re.sub(r"\s+(IN EFFECT|EN VIGUEUR)$", "", name, flags=re.I).strip(" -,:!.")
    words = []
    for i, w in enumerate(name.split()):
        w = w[:1].upper() + w[1:].lower()
        words.append(w.lower() if i and w in _SMALL_WORDS else w)
    return " ".join(words)


def emoji_for(name):
    upper = str(name or "").upper()
    for keys, emoji in _EMOJI:
        if any(k in upper for k in keys):
            return emoji
    return DEFAULT_EMOJI


def pick_alert(alerts, kinds):
    """The alert the title names: the most severe of the kinds switched on
    (warning > watch > advisory > statement, then red > orange > yellow), the
    first listed on a tie. None when there is nothing to name."""
    best, best_rank = None, None
    for a in alerts or []:
        if not isinstance(a, dict):
            continue
        kind = str(a.get("type", "")).upper()
        name = clean_name(a.get("name"))
        if kind not in _TYPE_RANK or not name or not kinds.get(kind.lower(), True):
            continue
        rank = (_TYPE_RANK[kind], _COLOR_RANK.get(str(a.get("color", "")).lower(), 0))
        if best_rank is None or rank > best_rank:
            best, best_rank = {"name": name, "type": kind, "color": a.get("color", "")}, rank
    return best


def location_name():
    return os.getenv("WEATHER_LOCATION", "").strip()


def alert_title(template, name, location=None):
    """The title for an alert, never longer than YouTube allows: when it does
    not fit, the alert's name is shortened, not the end of the title."""
    location = location_name() if location is None else location
    emoji = emoji_for(name)

    def fill(alert):
        text = (template.replace("{alert}", alert).replace("{emoji}", emoji)
                .replace("{location}", location))
        return clean_title(text, 10_000)

    title = fill(name)
    over = len(title) - TITLE_MAX
    if over > 0 and len(name) - over >= 8:
        title = fill(name[:len(name) - over - 1].rstrip() + "\u2026")
    return clean_title(title)


def read_alerts(now=None, max_age=None):
    """('ok', alerts, checked_at) or ('unknown', reason, checked_at). A
    missing, old or failed check is unknown - the title is left as it is."""
    now = time.time() if now is None else now
    data = _read_json(ALERTS_FILE, None)
    if not isinstance(data, dict) or "at" not in data:
        return "unknown", "no weather alert check yet (is the weather overlay on?)", 0
    at = data.get("at") or 0
    if max_age is None:
        try:
            interval = float(os.getenv("ALERTS_UPDATE_INTERVAL", "900"))
        except ValueError:
            interval = 900.0
        max_age = max(3600.0, 3 * interval)
    if now - at > max_age:
        return "unknown", "the last weather alert check is too old", at
    if not data.get("ok"):
        return "unknown", "the weather alert feed could not be read", at
    alerts = data.get("alerts") if isinstance(data.get("alerts"), list) else []
    return "ok", alerts, at


# ==============================================================================
#  Decision
# ==============================================================================

def targets_from_snapshot(snap, settings):
    """[(role, broadcast id)] this program may retitle right now. The vertical
    broadcast only when it has its own default title."""
    out = []
    if not isinstance(snap, dict) or not snap.get("available"):
        return out
    main = snap.get("broadcast") or {}
    if main.get("id"):
        out.append(("primary", str(main["id"])))
    if settings["vertical_default_title"]:
        vert = ((snap.get("vertical") or {}).get("broadcast")) or {}
        if vert.get("id") and vert["id"] != main.get("id"):
            out.append(("vertical", str(vert["id"])))
    return out


def _default_for(role, settings, entry=None):
    configured = settings["vertical_default_title"] if role == "vertical" else settings["default_title"]
    if any(mark in configured for mark in ("{alert}", "{emoji}", "{location}")):
        # The alert pattern was typed into the normal-title box: never put
        # that on YouTube as it is - go back to the title from before the alert
        return (entry or {}).get("original", "")
    return configured or (entry or {}).get("original", "")


def decide(settings, state, reading, targets, now):
    """What to write. Returns (actions, state): actions is a list of
    {"id", "role", "title", "expect", "kind": "alert"|"restore"}; state is
    updated for the bookkeeping that needs no API call. Pure - apply() does
    the calls."""
    kind, payload, at = reading
    wanted = None            # None: leave everything as it is
    if not settings["enabled"]:
        wanted = ""
        state["note"] = "Off"
    elif kind != "ok":
        state["note"] = f"Waiting: {payload}"
    else:
        alert = pick_alert(payload, settings["kinds"])
        if alert:
            wanted = alert["name"]
            state["clear_count"] = 0
            state["note"] = f"{alert['name']} in force"
        else:
            if at != state.get("clear_seen"):
                state["clear_seen"] = at
                state["clear_count"] = min(CLEAR_CHECKS, state.get("clear_count", 0) + 1)
            if state["clear_count"] >= CLEAR_CHECKS or not state["titles"]:
                wanted = ""
                state["note"] = "No alert in force"
            else:
                state["note"] = "The alert has gone from the feed - waiting for one more check before the title goes back"
    if wanted is None:
        return [], state

    actions = []
    live_ids = {bid for _role, bid in targets}
    if wanted:
        for role, bid in targets:
            title = alert_title(settings["template"], wanted)
            entry = state["titles"].get(bid)
            if entry and entry.get("set") == title:
                continue
            if bid in state["hands_off"] and state.get("alert") == wanted:
                continue
            expect = None
            if entry:
                expect = [t for t in (entry.get("set"), entry.get("original"),
                                      _default_for(role, settings, entry)) if t]
            actions.append({"id": bid, "role": role, "title": title, "expect": expect, "kind": "alert"})
        if state.get("alert") != wanted:
            # A different alert is a fresh start for a title that was edited by hand
            state["hands_off"] = []
            state["alert"] = wanted
    else:
        for bid, entry in list(state["titles"].items()):
            role = entry.get("role", "primary")
            title = _default_for(role, settings, entry)
            if not title:
                state["titles"].pop(bid, None)
                continue
            actions.append({"id": bid, "role": role, "title": title,
                            "expect": [entry["set"]], "kind": "restore",
                            # no longer the channel's broadcast (it ended): one try only
                            "stale": bid not in live_ids})
        if not actions:
            state["alert"] = ""
            state["hands_off"] = []

    if actions:
        if now < state.get("retry_after", 0):
            return [], state
        wait = settings["min_interval"] - (now - state.get("last_write", 0))
        if state.get("last_write") and wait > 0:
            state["note"] += " - waiting a few minutes before the next title change"
            return [], state
    return actions, state


def apply(actions, state, yt, now, log=None, record=None):
    """Carry the actions out. A YouTube failure stops the round; it is tried
    again after ERROR_RETRY_SECONDS."""
    log = log or (lambda _m: None)
    record = record or (lambda _m, _level="info": None)
    wrote = False
    for a in actions:
        bid, role = a["id"], a["role"]
        label = "vertical broadcast" if role == "vertical" else "broadcast"
        try:
            result = yt.set_title(bid, a["title"], expect=a["expect"])
        except Exception as e:
            message = str(getattr(e, "message", e))[:200]
            if a.get("stale"):
                # YouTube will not retitle an ended broadcast: forget it
                state["titles"].pop(bid, None)
                log(f"[Titles] an ended broadcast kept its alert title ({message})")
                continue
            state["error"] = message
            state["retry_after"] = now + ERROR_RETRY_SECONDS
            log(f"[Titles] YouTube refused the title change ({message}) - trying again in "
                f"{ERROR_RETRY_SECONDS // 60} min")
            break
        state["error"] = ""
        current = result.get("current")
        if current is None:                      # the broadcast is gone
            state["titles"].pop(bid, None)
            continue
        ours = result.get("changed") or current == a["title"]
        if a["kind"] == "alert":
            if ours:
                entry = state["titles"].get(bid) or {"original": result.get("previous") or "", "role": role}
                entry.update(set=a["title"], role=role)
                state["titles"][bid] = entry
                if result.get("changed"):
                    wrote = True
                    log(f"[Titles] {label} title set to: {a['title']}")
                    record(f"Weather alert: the {label} title is now '{a['title']}'")
            else:
                if bid not in state["hands_off"]:
                    state["hands_off"].append(bid)
                log(f"[Titles] the {label} title was changed by hand ('{current}') - leaving it alone "
                    "until the next new alert")
                record(f"The {label} title was changed by hand during a weather alert - left as it is", "warn")
        else:
            state["titles"].pop(bid, None)
            if result.get("changed"):
                wrote = True
                log(f"[Titles] alert over - {label} title back to: {a['title']}")
                record(f"Weather alert over: the {label} title is back to '{a['title']}'")
            elif not ours:
                log(f"[Titles] alert over - the {label} title was changed by hand ('{current}'), left as it is")
    if wrote:
        state["last_write"] = now
    if not state["titles"] and actions and actions[0]["kind"] == "restore" and not state["error"]:
        state["alert"] = ""
        state["hands_off"] = []
    return state


def title_for_new_broadcast(template_title):
    """The watchdog models a new broadcast on the previous one. During an
    alert that title is the alert title, which would then stay for good:
    hand back the normal title instead. None = use the template's title."""
    try:
        settings = load_settings()
        state = load_state()
        ours = {e.get("set"): e for e in state["titles"].values()}
        if template_title not in ours:
            return None
        entry = ours[template_title]
        return _default_for(entry.get("role", "primary"), settings, entry) or None
    except Exception:
        return None


def handover(old_id, new_id, yt=None):
    """A broadcast rollover replaced old_id by new_id (which was created with
    the same title). If that title is an alert title this program set, the
    new broadcast takes over the bookkeeping, so it goes back to the normal
    title when the alert ends, and the old broadcast gets its normal title
    back now (it would otherwise keep the alert title for good).
    Returns the normal title, or None when there was nothing to hand over."""
    old_id, new_id = str(old_id), str(new_id)
    state = load_state()
    entry = state["titles"].get(old_id)
    if not entry or old_id == new_id:
        return None
    normal = _default_for(entry.get("role", "primary"), load_settings(), entry)
    if yt is not None and normal:
        try:
            yt.set_title(old_id, normal, expect=[entry["set"]])
        except Exception:
            pass                      # the old broadcast ends either way
    state = load_state()              # the title loop may have saved meanwhile
    entry = state["titles"].pop(old_id, entry)
    state["titles"][new_id] = entry
    state["hands_off"] = [new_id if b == old_id else b for b in state["hands_off"]]
    save_state(state)
    return normal or None


# ==============================================================================
#  Loop and view
# ==============================================================================

def _log(message):
    print(message, flush=True)


def _record(message, level="info"):
    try:
        import events
        events.record("titles", message, level)
    except Exception:
        pass


def tick(now=None, yt_module=None):
    now = time.time() if now is None else now
    settings = load_settings()
    state = load_state()
    if not settings["enabled"] and not state["titles"]:
        if state["note"] != "Off":
            state.update(note="Off", alert="", hands_off=[], error="")
            save_state(state)
        return state
    if yt_module is None:
        import youtube_api as yt_module
    reading = read_alerts(now)
    # The snapshot is the cache every part of the app shares; it is refreshed
    # here only while there is something to do, so an idle day costs nothing.
    busy = bool(state["titles"]) or (reading[0] == "ok" and pick_alert(reading[1], settings["kinds"]))
    snap = yt_module._read_snapshot() or {}
    if busy and (not snap.get("available") or now - snap.get("at", 0) > 600):
        snap = yt_module.snapshot(stream_key=yt_module._secret("youtube_key"), max_age=600)
    if busy and not snap.get("configured", True):
        state["note"] = "The YouTube connection is not set up"
        save_state(state)
        return state
    before = json.dumps(state, sort_keys=True)
    actions, state = decide(settings, state, reading, targets_from_snapshot(snap, settings), now)
    if actions:
        state = apply(actions, state, yt_module.client(), now, _log, _record)
        yt_module.invalidate_snapshot()
    _roll_over_for_new_alert(state, now)
    if json.dumps(state, sort_keys=True) != before:
        save_state(state)
    return state


def _roll_over_for_new_alert(state, now):
    """Once per alert, when its title is on a broadcast: tell the rollover
    (it does nothing unless "fresh broadcast for a new alert" is on)."""
    alert = state.get("alert") or ""
    if not alert:
        state["rolled_for"] = ""
        return
    if state.get("rolled_for") == alert or not state.get("titles"):
        return
    state["rolled_for"] = alert
    try:
        import broadcast_rollover
        broadcast_rollover.alert_started(alert, now, _log)
    except Exception as e:
        _log(f"[Titles] rollover for the new alert not asked for ({type(e).__name__}: {e})")


def run():
    _log("[Titles] weather-alert titles ready")
    while True:
        try:
            tick()
        except Exception as e:
            _log(f"[Titles] {type(e).__name__}: {e}")
        time.sleep(TICK_SECONDS)


def view(now=None):
    settings = load_settings()
    state = load_state()
    kind, payload, at = read_alerts(now)
    alert = pick_alert(payload, settings["kinds"]) if kind == "ok" else None
    return {
        "settings": settings,
        "default_template": DEFAULT_TEMPLATE,
        "location": location_name(),
        "example": alert_title(settings["template"], "Snow Squall Warning"),
        "status": {
            "note": state["note"], "error": state["error"], "alert": state["alert"],
            "titles": [{"id": b, "role": e.get("role", "primary"), "title": e.get("set", "")}
                       for b, e in state["titles"].items()],
            "hands_off": bool(state["hands_off"]),
            "last_write": state["last_write"],
        },
        "feed": {"ok": kind == "ok", "checked": at, "note": "" if kind == "ok" else payload,
                 "alerts": [clean_name(a.get("name")) for a in payload if isinstance(a, dict)] if kind == "ok" else [],
                 "named": alert["name"] if alert else ""},
    }


def main(argv):
    cmd = argv[1] if len(argv) > 1 else ""
    if cmd == "run":
        run()
    elif cmd == "status":
        print(json.dumps(view(), indent=1, ensure_ascii=False))
    else:
        print("usage: alert_titles.py run|status", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
