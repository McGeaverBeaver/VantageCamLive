#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Presence rules - let VantageCam react to who is home, using Home Assistant's
person entities, without an automation on the Home Assistant side.

A rule is a CONDITION (people + optional gate entity + optional date window)
and an ACTION (a scene and/or an audio mode). Rules are STATE-DRIVEN, which is
the opposite of the scheduler's edge-triggered rules, and the difference is
deliberate:

  * While the condition holds the action holds. When it stops holding - the
    last person leaves - VantageCam puts back whatever was on before.
  * A manual take while the rule is engaged SUSPENDS the rule until its
    condition next changes. The operator's choice stands; the rule does not
    fight it. The scheduler, MQTT and the HTTP API all count as manual here.
  * Rules are evaluated in list order and the first true rule wins, so the
    list IS the priority order.

Audio changes restart the encoder (the audio map is fixed at FFmpeg launch),
so a rule that flips audio costs a short RTMP reconnect each time it engages
or releases. Scene changes are seamless. The UI says so.

Rules live in /config/presence_rules.json; the engine's memory of what it did
lives in /config/presence_runtime.json so a restart does not make it forget
what it saved before engaging.
"""

import os
import sys
import json
import time
import datetime

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import scenes  # noqa: E402

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
RULES_JSON = os.path.join(CONFIG_DIR, "presence_rules.json")
RUNTIME_JSON = os.path.join(CONFIG_DIR, "presence_runtime.json")
HA_STATE_JSON = os.path.join(CONFIG_DIR, "ha_state.json")
AUDIO_MODE_FILE = os.path.join(CONFIG_DIR, "audio_mode")
STREAM_MODE_FILE = os.path.join(CONFIG_DIR, "stream_mode")

PEOPLE_MODES = ("any_home", "all_home", "all_away", "ignore")
AUDIO_MODES = ("", "muted", "unmuted", "music")
MAX_RULES = 30

# A person whose tracker is unavailable is neither home nor away; treating
# "unknown" as away would make an all_away rule fire the moment a phone dies.
UNKNOWN_STATES = ("unknown", "unavailable", "", None)


def log(msg):
    print(f"[Presence] {msg}", flush=True)


# ---------------------------------------------------------------- storage

def _atomic_write(path, text):
    tmp = f"{path}.tmp"
    with open(tmp, "w") as f:
        f.write(text)
    os.replace(tmp, path)


def _load_json(path, default):
    try:
        with open(path) as f:
            data = json.load(f)
        return data if isinstance(data, dict) else default
    except (OSError, ValueError):
        return default


def _clean_date(value):
    value = str(value or "").strip()
    try:
        datetime.date.fromisoformat(value)
        return value
    except ValueError:
        return ""


def _clean_entity(value):
    """Entity ids look like domain.object_id - anything else is not one."""
    value = str(value or "").strip().lower()
    if not value or "." not in value or len(value) > 120:
        return ""
    domain, _, obj = value.partition(".")
    ok = lambda s: s and all(c.isalnum() or c == "_" for c in s)
    return value if ok(domain) and ok(obj) else ""


def _clean_rule(rule, index):
    if not isinstance(rule, dict):
        return None
    people = [_clean_entity(p) for p in (rule.get("people") or []) if _clean_entity(p)]
    mode = rule.get("people_mode") if rule.get("people_mode") in PEOPLE_MODES else "any_home"
    scene = str(rule.get("scene") or "").strip().lower()
    audio = rule.get("audio") if rule.get("audio") in AUDIO_MODES else ""
    if not scene and not audio:
        return None                       # a rule with no action does nothing
    return {
        "id": str(rule.get("id") or f"p{index}")[:40],
        "name": str(rule.get("name") or "")[:60].strip() or f"Rule {index + 1}",
        "enabled": bool(rule.get("enabled", True)),
        "people": people[:20],
        "people_mode": mode,
        "gate_entity": _clean_entity(rule.get("gate_entity")),
        "start": _clean_date(rule.get("start")),
        "end": _clean_date(rule.get("end")),
        "yearly": bool(rule.get("yearly", True)),
        "scene": scene,
        "audio": audio,
    }


def load():
    data = _load_json(RULES_JSON, {})
    rules = []
    for i, r in enumerate(data.get("rules") or []):
        c = _clean_rule(r, i)
        if c:
            rules.append(c)
        if len(rules) >= MAX_RULES:
            break
    return {"enabled": bool(data.get("enabled", False)), "rules": rules}


def save(store):
    clean = {
        "enabled": bool(store.get("enabled", False)),
        "rules": [r for r in (_clean_rule(x, i) for i, x in enumerate(store.get("rules") or []))
                  if r][:MAX_RULES],
    }
    _atomic_write(RULES_JSON, json.dumps(clean, indent=2))
    return clean


def load_runtime():
    return _load_json(RUNTIME_JSON, {"engaged": None, "suspended": {}, "last": {}})


def save_runtime(rt):
    _atomic_write(RUNTIME_JSON, json.dumps(rt, indent=2))


# ---------------------------------------------------------------- HA state

def ha_states():
    """entity_id -> state string, from the bridge's cache. {} if none yet."""
    data = _load_json(HA_STATE_JSON, {})
    ents = data.get("entities") or {}
    return {eid: (v.get("state") if isinstance(v, dict) else v) for eid, v in ents.items()}


def ha_cache_age():
    try:
        return time.time() - float(_load_json(HA_STATE_JSON, {}).get("updated") or 0)
    except (TypeError, ValueError):
        return None


# ---------------------------------------------------------------- evaluation

def people_ok(rule, states):
    """(satisfied, detail). Unknown trackers are excluded, not counted as away."""
    mode = rule["people_mode"]
    if mode == "ignore":
        return True, "people not considered"
    if not rule["people"]:
        return False, "no people selected"
    known = {p: states.get(p) for p in rule["people"]
             if states.get(p) not in UNKNOWN_STATES}
    if not known:
        return False, "no tracker is reporting"
    home = [p for p, s in known.items() if s == "home"]
    away = [p for p, s in known.items() if s != "home"]
    n_home, n_known = len(home), len(known)
    if mode == "any_home":
        return n_home > 0, f"{n_home} of {n_known} home"
    if mode == "all_home":
        return n_home == n_known, f"{n_home} of {n_known} home"
    if mode == "all_away":
        return len(away) == n_known, f"{len(away)} of {n_known} away"
    return False, "unknown mode"


def gate_ok(rule, states):
    ent = rule.get("gate_entity")
    if not ent:
        return True, ""
    st = states.get(ent)
    if st in UNKNOWN_STATES:
        return False, f"{ent} is {st or 'missing'}"
    return st == "on", f"{ent} is {st}"


def window_ok(rule, today=None):
    start, end = rule.get("start"), rule.get("end")
    if not start and not end:
        return True, ""
    today = today or datetime.date.today()
    if rule.get("yearly") and start and end:
        s = datetime.date.fromisoformat(start)
        e = datetime.date.fromisoformat(end)
        md = (today.month, today.day)
        sm, em = (s.month, s.day), (e.month, e.day)
        # A season may wrap the year end (Nov -> Mar)
        inside = (sm <= md <= em) if sm <= em else (md >= sm or md <= em)
        return inside, f"{s:%b %d}-{e:%b %d} yearly"
    t = today.isoformat()
    if start and t < start:
        return False, f"starts {start}"
    if end and t > end:
        return False, f"ended {end}"
    return True, f"{start or '...'} to {end or '...'}"


def condition(rule, states, today=None):
    """(true?, human detail) for one rule."""
    p_ok, p_why = people_ok(rule, states)
    g_ok, g_why = gate_ok(rule, states)
    w_ok, w_why = window_ok(rule, today)
    parts = [x for x in (p_why, g_why, w_why) if x]
    return (p_ok and g_ok and w_ok), " · ".join(parts)


# ---------------------------------------------------------------- actions

def current_audio():
    try:
        with open(AUDIO_MODE_FILE) as f:
            v = f.read().strip()
        return v if v in ("muted", "unmuted", "music") else "muted"
    except OSError:
        return "muted"


def set_audio(mode):
    """start.sh polls this file every second and relaunches the encoder on
    change, so writing it is the whole action."""
    if mode not in ("muted", "unmuted", "music"):
        return False
    try:
        _atomic_write(AUDIO_MODE_FILE, mode)
        return True
    except OSError:
        return False


def _record(msg, level="info"):
    log(msg)
    try:
        import events
        events.record("presence", msg, level)
    except Exception:
        pass


def engage(rule, rt):
    before_program = scenes.state()["program"]
    before_audio = current_audio()
    applied = {"program": None, "audio": None}
    what = []
    if rule["scene"]:
        target = scenes.resolve_target(rule["scene"])
        ok, msg, _ = scenes.set_program(target)
        if ok:
            applied["program"] = target
            what.append(msg.rstrip("."))
    if rule["audio"] and rule["audio"] != before_audio:
        if set_audio(rule["audio"]):
            applied["audio"] = rule["audio"]
            what.append(f"audio -> {rule['audio']}")
    rt["engaged"] = {
        "rule": rule["id"], "since": time.time(),
        "saved_program": before_program, "saved_audio": before_audio,
        "applied": applied,
    }
    _record(f"'{rule['name']}' engaged: " + ("; ".join(what) or "nothing to change"),
            "warn" if applied["program"] not in (None, "live") else "info")


def release(rt, why):
    eng = rt.get("engaged") or {}
    applied = eng.get("applied") or {}
    what = []
    st = scenes.state()
    # Only put back what we changed AND nobody touched since. If the program
    # moved on, the operator (or the scheduler) chose it - leave it alone.
    if applied.get("program") and st["program"] == applied["program"]:
        ok, msg, _ = scenes.set_program(eng.get("saved_program") or "live")
        if ok:
            what.append(msg.rstrip("."))
    if applied.get("audio") and current_audio() == applied["audio"]:
        saved = eng.get("saved_audio") or "muted"
        if saved != applied["audio"] and set_audio(saved):
            what.append(f"audio -> {saved}")
    rt["engaged"] = None
    _record(f"released ({why}): " + ("; ".join(what) or "nothing to restore"))


def tick(now=None):
    """One evaluation. Safe to call often; only acts on transitions."""
    store = load()
    rt = load_runtime()
    rt.setdefault("suspended", {})
    rt.setdefault("last", {})
    if not store["enabled"]:
        if rt.get("engaged"):
            release(rt, "presence rules switched off")
            save_runtime(rt)
        return None

    states = ha_states()
    today = (now or datetime.datetime.now()).date()
    rules = {r["id"]: r for r in store["rules"] if r["enabled"]}
    truth = {rid: condition(r, states, today)[0] for rid, r in rules.items()}

    # A suspension ends when that rule's condition changes value.
    for rid, was in list(rt["last"].items()):
        if rid in truth and truth[rid] != was:
            rt["suspended"].pop(rid, None)
    rt["last"] = truth

    eng = rt.get("engaged")
    if eng:
        rid = eng.get("rule")
        rule = rules.get(rid)
        if not rule or not truth.get(rid):
            release(rt, "condition no longer true" if rule else "rule removed")
            eng = None
        else:
            # Still true. Did someone take something else meanwhile?
            applied = eng.get("applied") or {}
            st = scenes.state()
            moved = (applied.get("program") and st["program"] != applied["program"]) or \
                    (applied.get("audio") and current_audio() != applied["audio"])
            if moved:
                rt["suspended"][rid] = time.time()
                rt["engaged"] = None
                _record(f"'{rule['name']}' stood down - something else was taken to air; "
                        f"it resumes when its condition next changes")
                eng = None

    if not rt.get("engaged"):
        # First true, un-suspended rule in list order wins
        for r in store["rules"]:
            if not r["enabled"] or not truth.get(r["id"]):
                continue
            if r["id"] in rt["suspended"]:
                continue
            engage(r, rt)
            break

    save_runtime(rt)
    return rt.get("engaged")


# ---------------------------------------------------------------- status

def status(now=None):
    store = load()
    rt = load_runtime()
    states = ha_states()
    today = (now or datetime.datetime.now()).date()
    eng = rt.get("engaged") or {}
    rows = []
    for r in store["rules"]:
        ok, why = condition(r, states, today)
        target = scenes.resolve_target(r["scene"]) if r["scene"] else ""
        rows.append({
            **r,
            "condition_true": ok,
            "detail": why,
            "engaged": eng.get("rule") == r["id"],
            "suspended": r["id"] in (rt.get("suspended") or {}),
            "scene_name": ("Camera" if target == "live"
                           else scenes.list_scenes().get(target, {}).get("name", r["scene"])),
            "scene_valid": (not r["scene"]) or target == "live" or target in scenes.list_scenes(),
            "people_states": {p: states.get(p) for p in r["people"]},
        })
    age = ha_cache_age()
    return {
        "enabled": store["enabled"],
        "rules": rows,
        "engaged": eng or None,
        "ha_cache_age": None if age is None else round(age),
        "ha_cache_present": bool(states),
    }


if __name__ == "__main__":
    cmd = sys.argv[1] if len(sys.argv) > 1 else "status"
    if cmd == "tick":
        print(json.dumps(tick(), indent=2))
    elif cmd == "status":
        print(json.dumps(status(), indent=2))
    else:
        sys.exit(f"usage: {sys.argv[0]} [tick|status]")
