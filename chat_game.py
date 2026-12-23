#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Chat quiz game for the Lake Facts & Trivia overlay.

While a quiz card is on stream, viewers answer in the YouTube live chat with
A, B, C or D. When the answer is revealed this module reads the chat once,
scores everyone's LAST answer (so a change of mind counts), posts one message with the result (who got
it, streak shout-outs, the odd friendly jab) and keeps a leaderboard that the
overlay shows every few cards.

YouTube quota is the scarce resource (10,000 units a day, shared with the
broadcast controls and the watchdog), so the game is frugal by design:
  - one liveChatMessages.list per quiz (5 units), continuing from the page
    token of the previous quiz, and none at all while nobody is watching;
  - at most one liveChatMessages.insert per quiz (50 units), and only when
    somebody actually answered;
  - a daily unit budget of its own (settings: chat_quota_daily). When it is
    spent the quiz cards carry on without the chat game until the quota
    resets at midnight Pacific.

Two broadcasts (the 16:9 one and the vertical 9:16 one, see vertical_stream.py)
have two chat rooms. With chat_all_broadcasts on (default) the game reads
every live broadcast on the channel, plus an optional extra broadcast by video
id (chat_extra_video_id); answers from all rooms are scored together (a viewer
in both counts once) and the result is posted in each room somebody answered
in. A room YouTube reports no viewers for is not read. Each extra room costs
one more list per quiz, and one more insert when somebody answered there.

Chat text is untrusted. Only a single answer letter (or the exact choice
text) is ever read from a message; names are cleaned before they are drawn.

Files in /config:
  lake_facts_players.json   the leaderboard
  lake_facts_chat.json      quota used per day, page token, last round
"""

import os
import re
import time
import random
import datetime
import threading

import lake_facts as L

PLAYERS_FILE = os.path.join(L.CONFIG_DIR, "lake_facts_players.json")
CHAT_FILE = os.path.join(L.CONFIG_DIR, "lake_facts_chat.json")
CHAT_LOCK = os.path.join(L.CONFIG_DIR, "lake_facts_chat.lock")

COST_LIST = 5       # liveChatMessages.list
# liveChatMessages.insert. Google's quota table listed 20 in December 2026;
# 50 (the older price) is kept so the budget can only be over-counted, never
# under-counted, until a day's real usage has been compared on the Quotas page.
COST_INSERT = 50
MAX_CHAT_LEN = 200  # YouTube's limit for one chat message
MAX_PLAYERS = 5000
SNAPSHOT_MAX_AGE = 600   # chat id / viewer count may be this stale (saves quota)

POINTS_CORRECT = 10
POINTS_FASTEST = 5
STREAK_BONUS_STEP = 2
STREAK_BONUS_MAX = 10

WIN_MILESTONES = (3, 5, 10, 15, 20, 25, 30, 40, 50, 75, 100)
MISS_MILESTONES = (3, 6, 10)

CORRECT_LINES = [
    "Nailed it: {names}",
    "Spot on: {names}",
    "Correct: {names}",
    "Sharp eyes: {names}",
    "Top marks: {names}",
    "Right on the money: {names}",
    "Lake smarts on show: {names}",
]
NOBODY_LINES = [
    "Nobody got that one. Tricky!",
    "That one stumped the whole dock.",
    "No winners this round. Next one's yours.",
    "The lake keeps its secrets this time.",
]
STREAK_LINES = [
    "{name} is on a {n}-answer streak!",
    "{n} in a row for {name}!",
    "{name} can't miss: {n} straight!",
    "Somebody stop {name}: {n} in a row!",
]
JAB_LINES = [
    "{name}, {n} misses in a row. The fish are starting to worry.",
    "{name}: {n} wrong and still paddling. Respect.",
    "{name}, that's {n} in a row the lake has won. Comeback time!",
    "Hang in there {name}, {n} misses. Even loons miss a dive.",
    "{name} is {n} for 0 lately. We admire the confidence.",
]


# ==============================================================================
#  Time and quota
# ==============================================================================

def pacific_day(now=None):
    """YouTube's quota day (resets at midnight Pacific)."""
    now = now if now is not None else time.time()
    try:
        from zoneinfo import ZoneInfo
        return datetime.datetime.fromtimestamp(now, ZoneInfo("America/Los_Angeles")).date().isoformat()
    except Exception:
        return datetime.datetime.utcfromtimestamp(now - 8 * 3600).date().isoformat()


def load_state():
    s = L._read_json(CHAT_FILE, {})
    if not isinstance(s, dict):
        s = {}
    s.setdefault("quota", {})
    return s


def _update_state(fn):
    with L._FileLock(CHAT_LOCK):
        state = load_state()
        result = fn(state)
        L._write_json(CHAT_FILE, state)
        return result


def quota_used(state=None, now=None):
    return (state or load_state())["quota"].get(pacific_day(now), 0)


def quota_left(settings, state=None, now=None):
    return max(0, settings["chat_quota_daily"] - quota_used(state, now))


def spend(units, now=None):
    def fn(state):
        day = pacific_day(now)
        state["quota"][day] = state["quota"].get(day, 0) + units
        for old in sorted(state["quota"])[:-14]:
            del state["quota"][old]
    _update_state(fn)


# ==============================================================================
#  Reading answers
# ==============================================================================

_LETTER_RE = re.compile(r"^[\s(\[]*([A-Da-d])[\s)\].:!,]*$")


def parse_answer(text, choices):
    """Index of the choice a chat message picks, or None.

    Accepted: a lone letter ("b", "B)", "(b)", "B!") or the exact text of a
    choice. Anything longer is ordinary chat and ignored, so "a nice day"
    is never read as answer A.
    """
    text = str(text or "").strip()
    if not text or len(text) > 80:
        return None
    m = _LETTER_RE.match(text)
    if m:
        idx = "ABCD".index(m.group(1).upper())
        return idx if idx < len(choices) else None
    n = L.norm(text)
    if n:
        for i, c in enumerate(choices):
            if n == L.norm(c):
                return i
    return None


def parse_time(value):
    """Epoch seconds from YouTube's RFC 3339 publishedAt, or None."""
    try:
        s = str(value).replace("Z", "+00:00")
        # Python < 3.11 wants exactly 0, 3 or 6 fractional digits
        s = re.sub(r"\.(\d+)", lambda m: "." + (m.group(1) + "000000")[:6], s)
        return datetime.datetime.fromisoformat(s).timestamp()
    except (ValueError, TypeError):
        return None


def clean_name(name):
    """A display name safe to draw and to echo: no control characters, no
    glyphs the overlay font lacks (emoji, CJK), at most 24 characters."""
    out = "".join(ch for ch in str(name or "") if 32 <= ord(ch) < 0x2000 and ch not in "\x7f")
    out = re.sub(r"\s+", " ", out).strip().lstrip("@").strip()
    return out[:24] or "Viewer"


def collect_answers(messages, choices, start, end):
    """[(channel_id, name, choice_index, published)] - each viewer's LAST
    answer inside the window, ordered by when they gave it.

    The last one, not the first: viewers change their mind ("A"... "B"), and
    a late answer to the previous quiz that slips into this window is
    replaced by the answer they actually give to this one."""
    rows = []
    for m in messages:
        sn = (m or {}).get("snippet") or {}
        author = (m or {}).get("authorDetails") or {}
        if sn.get("type") not in (None, "textMessageEvent"):
            continue
        cid = author.get("channelId") or sn.get("authorChannelId")
        when = parse_time(sn.get("publishedAt"))
        if not cid or when is None or not (start <= when <= end):
            continue
        text = sn.get("displayMessage") or (sn.get("textMessageDetails") or {}).get("messageText")
        idx = parse_answer(text, choices)
        if idx is None:
            continue
        rows.append((when, cid, clean_name(author.get("displayName")), idx))
    rows.sort()
    final = {}
    for when, cid, name, idx in rows:
        final[cid] = (when, cid, name, idx)
    return [(cid, name, idx, when) for when, cid, name, idx in sorted(final.values())]


def rooms_answered(messages, answers):
    """The chat rooms the counted answers came from (messages are tagged with
    their room when read)."""
    wanted = {(cid, when) for cid, _name, _idx, when in answers}
    rooms = set()
    for m in messages:
        sn = (m or {}).get("snippet") or {}
        author = (m or {}).get("authorDetails") or {}
        cid = author.get("channelId") or sn.get("authorChannelId")
        if (cid, parse_time(sn.get("publishedAt"))) in wanted:
            room = m.get("_room") or sn.get("liveChatId")
            if room:
                rooms.add(room)
    return rooms


# ==============================================================================
#  Players / leaderboard
# ==============================================================================

def load_players():
    p = L._read_json(PLAYERS_FILE, {})
    if not isinstance(p, dict):
        p = {}
    p.setdefault("players", {})
    p.setdefault("rounds", 0)
    p.setdefault("since", L.today())
    return p


def _update_players(fn):
    with L._FileLock(CHAT_LOCK):
        data = load_players()
        result = fn(data)
        L._write_json(PLAYERS_FILE, data)
        return result


def _new_player(name):
    return {"name": name, "points": 0, "correct": 0, "wrong": 0, "streak": 0,
            "best_streak": 0, "miss_streak": 0, "last_seen": 0, "hidden": False}


def score_round(answers, correct_index, now=None):
    """Apply one round to the leaderboard. Returns a summary:
    {"winners": [names, fastest first], "wrong": n, "streaks": [(name, n)],
     "jabs": [(name, n)], "answers": n}"""
    now = int(now if now is not None else time.time())

    def fn(data):
        players = data["players"]
        summary = {"winners": [], "wrong": 0, "streaks": [], "jabs": [], "answers": len(answers)}
        first = True
        for cid, name, idx, _when in answers:
            p = players.setdefault(cid, _new_player(name))
            p["name"] = name
            p["last_seen"] = now
            if idx == correct_index:
                p["correct"] += 1
                p["streak"] += 1
                p["miss_streak"] = 0
                p["best_streak"] = max(p["best_streak"], p["streak"])
                bonus = min(STREAK_BONUS_MAX, (p["streak"] - 1) * STREAK_BONUS_STEP)
                p["points"] += POINTS_CORRECT + bonus + (POINTS_FASTEST if first else 0)
                first = False
                if not p.get("hidden"):
                    summary["winners"].append(name)
                    if p["streak"] in WIN_MILESTONES:
                        summary["streaks"].append((name, p["streak"]))
            else:
                p["wrong"] += 1
                p["streak"] = 0
                p["miss_streak"] += 1
                summary["wrong"] += 1
                if p["miss_streak"] in MISS_MILESTONES and not p.get("hidden"):
                    summary["jabs"].append((name, p["miss_streak"]))
        data["rounds"] += 1
        if len(players) > MAX_PLAYERS:
            keep = sorted(players.items(), key=lambda kv: (-kv[1]["points"], -kv[1]["last_seen"]))
            data["players"] = dict(keep[:MAX_PLAYERS])
        return summary
    return _update_players(fn)


def leaderboard(limit=10, data=None):
    data = data or load_players()
    rows = [dict(p, id=cid) for cid, p in data["players"].items()
            if not p.get("hidden") and p.get("points", 0) > 0]
    rows.sort(key=lambda p: (-p["points"], -p["correct"], p["name"].lower()))
    return rows[:limit]


def set_hidden(player_id, hidden=True):
    def fn(data):
        p = data["players"].get(player_id)
        if not p:
            return False
        p["hidden"] = bool(hidden)
        return True
    return _update_players(fn)


def reset_leaderboard():
    def fn(data):
        # hidden players stay hidden across a reset
        data["players"] = {cid: dict(_new_player(p["name"]), hidden=True)
                           for cid, p in data["players"].items() if p.get("hidden")}
        data["rounds"] = 0
        data["since"] = L.today()
    _update_players(fn)


# ==============================================================================
#  The chat message
# ==============================================================================

def _names(names, room):
    """'@A, @B, @C +2 more' that fits in `room` characters."""
    shown = []
    for i, n in enumerate(names):
        rest = len(names) - i - 1
        trial = ", ".join(shown + ["@" + n]) + (f" +{rest} more" if rest else "")
        if len(trial) > room and shown:
            return ", ".join(shown) + f" +{len(names) - len(shown)} more"
        shown.append("@" + n)
    return ", ".join(shown)


def compose_message(item, summary, settings, rng=random):
    """One chat line (<= 200 chars) for a finished round, or '' for none."""
    if not summary["answers"]:
        return ""
    answer = f"{'ABCD'[item['answer']]}. {item['choices'][item['answer']]}"
    head = f"✅ Answer: {answer}"
    if summary["winners"]:
        line = rng.choice(CORRECT_LINES)
        room = MAX_CHAT_LEN - len(head) - len(line) - 2
        body = line.format(names=_names(summary["winners"], max(20, room)))
    else:
        body = rng.choice(NOBODY_LINES)
    msg = f"{head} — {body}"
    extras = []
    if summary["streaks"]:
        name, n = max(summary["streaks"], key=lambda s: s[1])
        extras.append("🔥 " + rng.choice(STREAK_LINES).format(name="@" + name, n=n))
    if settings.get("chat_jabs", True) and summary["jabs"]:
        name, n = rng.choice(summary["jabs"])
        extras.append("😅 " + rng.choice(JAB_LINES).format(name="@" + name, n=n))
    for extra in extras:
        if len(msg) + 1 + len(extra) <= MAX_CHAT_LEN:
            msg += " " + extra
    return msg[:MAX_CHAT_LEN]


# ==============================================================================
#  One round, end to end
# ==============================================================================

def _youtube():
    import youtube_api
    return youtube_api


EXTRA_LOOKUP_MAX_AGE = 600   # how long a looked-up extra broadcast's chat id is reused


def _extra_room(settings, yt_module, now=None):
    """(live_chat_id, viewers) of the broadcast in chat_extra_video_id, or
    (None, None). The lookup (1 unit) is cached for EXTRA_LOOKUP_MAX_AGE."""
    vid = settings.get("chat_extra_video_id") or ""
    if not vid:
        return None, None
    now = now if now is not None else time.time()
    cached = load_state().get("extra_room") or {}
    if cached.get("video_id") == vid and now - cached.get("at", 0) < EXTRA_LOOKUP_MAX_AGE:
        return cached.get("chat_id"), cached.get("viewers")
    chat_id = viewers = None
    try:
        yt = yt_module.client()
        b = yt.get_broadcast(vid)
        if b and b.get("state") == "active" and b.get("live_chat_id"):
            chat_id = b["live_chat_id"]
            try:
                viewers = yt.get_viewers(vid)
            except Exception:
                viewers = None
        spend(2, now)
    except Exception:
        chat_id = None
    _update_state(lambda st: st.update(extra_room={"video_id": vid, "at": now,
                                                   "chat_id": chat_id, "viewers": viewers}))
    return chat_id, viewers


def chat_targets(settings, yt_module=None, now=None):
    """([live_chat_id, ...], viewers, reason). The list is empty when the game
    cannot run right now; reason says why. The main broadcast's room is first;
    viewers is the total over the rooms (None when YouTube reports none)."""
    yt_module = yt_module or _youtube()
    snap = yt_module.snapshot(max_age=SNAPSHOT_MAX_AGE)
    if not snap.get("configured"):
        return [], None, "YouTube API is not set up (client id, secret and refresh token)"
    b = snap.get("broadcast")
    rooms = []   # (chat_id, viewers)
    reason = ""
    if not snap.get("available") or not b:
        reason = snap.get("note") or "no live broadcast"
    elif b.get("state") != "active":
        reason = "the broadcast is not live"
    elif not b.get("live_chat_id"):
        reason = "this broadcast has no live chat"
    else:
        rooms.append((b["live_chat_id"], b.get("viewers")))
    if snap.get("available") and settings.get("chat_all_broadcasts", True):
        for lb in snap.get("live_broadcasts") or []:
            if lb.get("live_chat_id"):
                rooms.append((lb["live_chat_id"], lb.get("viewers")))
    if snap.get("available"):
        extra = _extra_room(settings, yt_module, now)
        if extra[0]:
            rooms.append(extra)
    seen, ids, counts = set(), [], []
    for cid, viewers in rooms:
        if cid in seen:
            continue
        seen.add(cid)
        ids.append(cid)
        counts.append(viewers)
    # A room nobody is watching (often the vertical one) is not worth a read
    # on every quiz: skip it while another room has (or may have) viewers
    if any(v != 0 for v in counts):
        kept = [(c, v) for c, v in zip(ids, counts) if v != 0]
        ids, counts = [c for c, _ in kept], [v for _, v in kept]
    if not ids:
        return [], None, reason or "no live broadcast"
    known = [v for v in counts if isinstance(v, int)]
    total = sum(known) if len(known) == len(counts) else (sum(known) or None)
    return ids, total, ""


def chat_target(settings, yt_module=None):
    """(live_chat_id, viewers, reason) of the main room only (compatibility)."""
    ids, viewers, reason = chat_targets(settings, yt_module)
    return (ids[0] if ids else None), viewers, reason


def ready(settings, now=None, yt_module=None):
    """([chat_id, ...] or None, reason) - decided when a quiz card goes up."""
    if not settings.get("chat_enabled"):
        return None, "off"
    if quota_left(settings, now=now) < COST_LIST:
        return None, "today's YouTube quota budget for the chat game is used up"
    chat_ids, viewers, reason = chat_targets(settings, yt_module, now)
    if not chat_ids:
        return None, reason
    if viewers == 0:
        return None, "nobody is watching right now"
    return chat_ids, ""


def _as_rooms(chat_id):
    if isinstance(chat_id, (list, tuple)):
        return [c for c in chat_id if c]
    return [chat_id] if chat_id else []


def fetch_messages(chat_id, yt, now=None):
    """Everything since the previous round in one room (one API call, two if
    the saved page token has expired)."""
    state = load_state()
    token = (state.get("page_tokens") or {}).get(chat_id)
    if token is None and state.get("chat_id") == chat_id:
        token = state.get("page_token")     # state written by older versions
    try:
        result = yt.list_chat_messages(chat_id, page_token=token)
        spend(COST_LIST, now)
    except Exception:
        if not token:
            raise
        spend(COST_LIST, now)
        result = yt.list_chat_messages(chat_id, page_token=None)
        spend(COST_LIST, now)

    def fn(s):
        s["chat_id"] = chat_id
        s["page_token"] = result.get("nextPageToken")
        tokens = s.get("page_tokens") if isinstance(s.get("page_tokens"), dict) else {}
        tokens[chat_id] = result.get("nextPageToken")
        # keep only a few rooms (old broadcasts' chats are dead)
        s["page_tokens"] = dict(list(tokens.items())[-4:])
    _update_state(fn)
    return result.get("items") or []


# Auto stream delay, by the broadcast's latency setting on YouTube: how far
# behind the encoder a typical viewer is (YouTube's buffer plus our own relay).
AUTO_DELAY = {"normal": 30, "low": 14, "ultraLow": 7}
POST_MARGIN = 2      # post the result this long after the answer reaches viewers
# Viewers are not all equally far behind: a phone on mobile data or a paused
# and resumed player can trail the estimate by many seconds. Answers keep
# counting this long past the estimated delay, so an on-time answer from a
# slow viewer is not pushed into the next quiz.
LATE_GRACE = 12
KEEP_MESSAGES = 900  # seconds of chat kept in memory between rounds


def stream_delay(settings, yt_module=None):
    """(seconds, source) - how long after the encoder viewers see a frame."""
    if not settings.get("chat_delay_auto", True):
        return settings["chat_delay_seconds"], "manual"
    try:
        snap = (yt_module or _youtube()).snapshot(max_age=SNAPSHOT_MAX_AGE)
        latency = ((snap.get("broadcast") or {}).get("latency")) or ""
    except Exception:
        latency = ""
    if latency in AUTO_DELAY:
        return AUTO_DELAY[latency], f"auto: YouTube latency is set to {latency}"
    return AUTO_DELAY["normal"], "auto: latency setting unknown, assuming normal"


_round_lock = threading.Lock()
_recent = []            # chat messages from the last KEEP_MESSAGES seconds
_seen_ids = set()
_last_closed = [0.0]    # end of the previous round's answer window


def _remember(messages, now):
    """Rounds are scored a stream delay after their card, so the read for one
    quiz can already hold early answers to the next: keep recent chat."""
    for m in messages:
        mid = (m or {}).get("id")
        if mid:
            if mid in _seen_ids:
                continue
            _seen_ids.add(mid)
        _recent.append(m)
    cutoff = now - KEEP_MESSAGES
    keep = [m for m in _recent
            if (parse_time(((m or {}).get("snippet") or {}).get("publishedAt")) or 0) >= cutoff]
    _recent[:] = keep
    if len(_seen_ids) > 20000:
        _seen_ids.clear()
        _seen_ids.update(m.get("id") for m in keep if m.get("id"))


def play_round(item, chat_id, shown_at, closed_at, settings, yt=None, now=None, rng=random):
    """Read the chat(s), score, post. Never raises; returns the round record.
    chat_id is one live chat id or a list of them (16:9 + vertical rooms).
    Call it when the answer has reached viewers (reveal + stream delay)."""
    with _round_lock:
        return _play_round(item, chat_id, shown_at, closed_at, settings, yt, now, rng)


def _play_round(item, chat_id, shown_at, closed_at, settings, yt, now, rng):
    rooms = _as_rooms(chat_id)
    record = {"at": int(now if now is not None else time.time()), "question": item["question"],
              "answers": 0, "correct": 0, "posted": False, "message": "", "error": "",
              "rooms": len(rooms), "posted_rooms": 0}
    try:
        yt = yt or _youtube().client()
        errors = []
        for i, room in enumerate(rooms):
            if i and quota_left(settings, now=now) < COST_LIST:
                errors.append("quota budget used up before every chat was read")
                break
            try:
                msgs = fetch_messages(room, yt, now)
                for m in msgs:
                    if isinstance(m, dict):
                        m.setdefault("_room", room)
                _remember(msgs, closed_at)
                # the same read answers "!links" - no extra quota for listening
                _links_safely(msgs, room, settings, yt, now)
            except Exception as e:
                # the main room failing is fatal for the round, an extra one not
                if i == 0:
                    raise
                errors.append(f"second chat: {getattr(e, 'message', e)}")
        # never count one message for two quizzes
        start = max(shown_at, _last_closed[0])
        _last_closed[0] = closed_at
        answers = collect_answers(_recent, item["choices"], start, closed_at)
        summary = score_round(answers, item["answer"], now)
        record.update(answers=summary["answers"], correct=len(summary["winners"]),
                      # for troubleshooting in the WebUI: who was counted as what
                      picks=[{"name": name, "pick": "ABCD"[idx], "right": idx == item["answer"],
                              "after": round(when - shown_at, 1)}
                             for _cid, name, idx, when in answers[:25]],
                      window=round(closed_at - start, 1))
        if settings.get("chat_replies", True):
            text = compose_message(item, summary, settings, rng)
            # Post only in the chats where somebody answered (50 units each)
            played = rooms_answered(_recent, answers)
            post_to = [r for r in rooms if r in played] or rooms
            for i, room in enumerate(post_to if text else []):
                if quota_left(settings, now=now) < COST_INSERT:
                    errors.append("result not posted" + (" in every chat" if i else "")
                                  + ": quota budget for today is used up")
                    break
                try:
                    yt.send_chat_message(room, text)
                except Exception as e:
                    if i == 0:
                        raise
                    errors.append(f"second chat: {getattr(e, 'message', e)}")
                    continue
                spend(COST_INSERT, now)
                record["posted_rooms"] += 1
                record.update(posted=True, message=text)
        record["error"] = "; ".join(str(e) for e in errors)[:300]
    except Exception as e:
        record["error"] = str(getattr(e, "message", e))[:300]
        # a dead chat id (broadcast ended) is looked up afresh next round
        try:
            _youtube().invalidate_snapshot()
        except Exception:
            pass
    _update_state(lambda s: s.update(last_round=record))
    return record


# ==============================================================================
#  Chat command: !links
# ==============================================================================
#
# A viewer types the command and the bot answers with one line of links.
#
# Listening costs quota: every look at a chat is 5 units, and YouTube's chat
# stream (liveChatMessages.streamList) closes after about ten seconds and
# costs the same again each time, so "always listening" would use several
# times the 10,000 units a day. So:
#   - the read the quiz already makes is checked for the command (free);
#   - optionally the chat is also read every `links_poll_seconds`;
#   - optionally the line is posted by itself every `links_auto_minutes`.
# A reply is booked as COST_INSERT units; per chat room there is a cooldown,
# and a daily cap.

LINKS_RECENT = 300        # a request older than this is not answered any more
_cmd = {"polled": 0.0, "auto": 0.0}


def is_command(text, command):
    text = " ".join(str(text or "").lower().split())
    command = str(command or "").strip().lower()
    return bool(command) and (text == command or text.startswith(command + " "))


def links_requested(messages, command, since):
    """Did somebody type the command (a normal chat message) since `since`?"""
    for m in messages:
        sn = (m or {}).get("snippet") or {}
        if sn.get("type") not in (None, "textMessageEvent"):
            continue
        when = parse_time(sn.get("publishedAt"))
        if when is None or when < since:
            continue
        text = sn.get("displayMessage") or (sn.get("textMessageDetails") or {}).get("messageText")
        if is_command(text, command):
            return True
    return False


def links_ready(settings):
    return bool(settings.get("links_enabled") and settings.get("links_text") and settings.get("links_command"))


def post_links(room, settings, yt, now=None, min_gap=None):
    """Post the links line in one room unless the cooldown, the daily cap or
    the quota budget says no. Returns 'posted' or why not."""
    now = time.time() if now is None else now
    state = load_state()
    links = state.get("links") if isinstance(state.get("links"), dict) else {}
    last = (links.get("last") or {}).get(room, 0)
    gap = settings["links_cooldown"] if min_gap is None else max(min_gap, settings["links_cooldown"])
    if now - last < gap:
        return "cooldown"
    day = pacific_day(now)
    if (links.get("count") or {}).get(day, 0) >= settings["links_daily_max"]:
        return "daily limit reached"
    if quota_left(settings, state, now) < COST_INSERT:
        return "quota budget used up"
    yt = yt or _youtube().client()
    yt.send_chat_message(room, settings["links_text"][:MAX_CHAT_LEN])
    spend(COST_INSERT, now)

    def fn(s):
        ln = s.get("links") if isinstance(s.get("links"), dict) else {}
        lasts = ln.get("last") if isinstance(ln.get("last"), dict) else {}
        lasts[room] = int(now)
        ln["last"] = dict(list(lasts.items())[-6:])
        counts = ln.get("count") if isinstance(ln.get("count"), dict) else {}
        counts = {day: counts.get(day, 0) + 1}        # only today's count is needed
        ln["count"] = counts
        ln["last_posted"] = int(now)
        s["links"] = ln
    _update_state(fn)
    return "posted"


def answer_links(messages, room, settings, yt=None, now=None):
    """Answer the command if it is in these messages. Returns '' when nobody asked."""
    now = time.time() if now is None else now
    if not links_ready(settings) or not links_requested(messages, settings["links_command"], now - LINKS_RECENT):
        return ""
    return post_links(room, settings, yt, now)


def _links_safely(messages, room, settings, yt, now):
    """The links reply must never break a quiz round."""
    try:
        return answer_links(messages, room, settings, yt, now)
    except Exception as e:
        _update_state(lambda s: s.update(links_error=str(getattr(e, "message", e))[:200]))
        return "error"


def commands_tick(settings, now=None, yt=None, yt_module=None):
    """Called every few seconds by the overlay daemon: the optional extra
    chat reads and the optional timed post. Does nothing (and costs nothing)
    unless one of them is switched on."""
    now = time.time() if now is None else now
    if not links_ready(settings):
        return []
    poll, auto = settings["links_poll_seconds"], settings["links_auto_minutes"]
    due_poll = bool(poll) and now - _cmd["polled"] >= poll
    due_auto = bool(auto) and now - _cmd["auto"] >= 60
    if not (due_poll or due_auto):
        return []
    if due_poll:
        _cmd["polled"] = now
    if due_auto:
        _cmd["auto"] = now
    rooms, viewers, _reason = chat_targets(settings, yt_module, now)
    if not rooms:
        return []
    done = []
    with _round_lock:
        yt = yt or (yt_module or _youtube()).client()
        for room in rooms:
            try:
                if due_poll and quota_left(settings, now=now) >= COST_LIST + COST_INSERT:
                    msgs = fetch_messages(room, yt, now)
                    for m in msgs:
                        if isinstance(m, dict):
                            m.setdefault("_room", room)
                    _remember(msgs, now)          # quiz answers in this read still count
                    done.append(answer_links(msgs, room, settings, yt, now))
                if due_auto and viewers != 0:     # nobody watching: save the quota
                    done.append(post_links(room, settings, yt, now, min_gap=auto * 60))
            except Exception as e:
                _update_state(lambda s: s.update(links_error=str(getattr(e, "message", e))[:200]))
                done.append("error")
    return [d for d in done if d]


def links_view(settings, state=None, now=None):
    state = state or load_state()
    links = state.get("links") if isinstance(state.get("links"), dict) else {}
    return {"posted_today": (links.get("count") or {}).get(pacific_day(now), 0),
            "daily_max": settings.get("links_daily_max", 0),
            "last_posted": links.get("last_posted", 0),
            "error": state.get("links_error", ""),
            "length": len(settings.get("links_text", "")), "max_length": MAX_CHAT_LEN}


# ==============================================================================
#  Leaderboard card
# ==============================================================================

def board_title(settings):
    lake = settings.get("title") or settings.get("lake_name") or "Lake"
    return settings.get("leaderboard_title") or f"{lake} Trivia Leaderboard"


def render_leaderboard(rows, width, height, settings):
    """RGBA leaderboard card at exactly width x height."""
    from PIL import Image, ImageDraw
    width, height = max(64, int(width)), max(48, int(height))
    img = Image.new("RGBA", (width, height), (0, 0, 0, 0))
    draw = ImageDraw.Draw(img)
    short = min(width, height)
    pad = max(8, int(short * 0.07))
    radius = max(6, int(short * 0.08))
    alpha = int(255 * settings.get("opacity", 78) / 100)
    gold = L.ACCENTS["quiz"]
    draw.rounded_rectangle([0, 0, width - 1, height - 1], radius=radius, fill=(8, 18, 32, alpha))
    bar = max(4, int(short * 0.025))
    draw.rounded_rectangle([0, 0, bar * 2, height - 1], radius=radius, fill=gold + (255,))
    draw.rectangle([bar, 0, bar * 2, height - 1], fill=(8, 18, 32, alpha))
    x0 = bar * 2 + pad
    inner_w = width - x0 - pad
    title = board_title(settings).upper()
    longest = max((p["name"] for p in rows), key=len, default="")
    rows = rows[:max(1, settings.get("leaderboard_size", 5))]

    def layout(size):
        tfont = L._font(max(8, int(size * 0.7)), True)
        rfont = L._font(size, True)
        th, rh = int(size * 0.7 * 1.5), int(size * 1.3)
        total = th + rh * len(rows)
        # names shrink the text rather than being cut off, down to a floor
        name_room = inner_w - draw.textlength("0. 0,000 pts", font=rfont) - size
        names_fit = size <= short * 0.07 or draw.textlength(longest, font=rfont) <= name_room
        fits = (total <= height - pad * 2 and names_fit
                and draw.textlength(title, font=tfont) <= inner_w)
        return fits, tfont, rfont, th, rh

    lo, hi, best = 6, max(7, int(short * 0.16) + 4), None
    while lo <= hi:
        mid = (lo + hi) // 2
        got = layout(mid)
        if got[0]:
            best, lo = got, mid + 1
        else:
            hi = mid - 1
    _, tfont, rfont, th, rh = best or layout(6)
    y = pad
    draw.text((x0, y), title, font=tfont, fill=gold + (255,))
    y += th
    medal = [(255, 210, 70), (200, 208, 220), (215, 150, 95)]
    for i, p in enumerate(rows):
        pts = f"{p['points']:,} pts"
        pw = draw.textlength(pts, font=rfont)
        rank = f"{i + 1}."
        rw = draw.textlength("0. ", font=rfont)
        name = p["name"]
        room = inner_w - rw - pw - rfont.size
        while draw.textlength(name, font=rfont) > room and len(name) > 2:
            name = name[:-2] + "…"
        color = medal[i] if i < 3 else (220, 228, 238)
        draw.text((x0, y), rank, font=rfont, fill=color + (255,))
        draw.text((x0 + rw, y), name, font=rfont, fill=(255, 255, 255, 255))
        draw.text((x0 + inner_w - pw, y), pts, font=rfont, fill=color + (255,))
        y += rh
    return img


# ==============================================================================
#  WebUI view
# ==============================================================================

def _safe_delay(settings):
    try:
        seconds, source = stream_delay(settings)
        return {"seconds": seconds, "source": source}
    except Exception:
        return {"seconds": settings["chat_delay_seconds"], "source": "manual"}


def view(settings):
    state = load_state()
    data = load_players()
    try:
        chat_ids, viewers, reason = ([], None, "off") if not settings.get("chat_enabled") \
            else chat_targets(settings)
    except Exception as e:
        chat_ids, viewers, reason = [], None, str(e)
    players = [dict(p, id=cid) for cid, p in data["players"].items()]
    players.sort(key=lambda p: (-p["points"], p["name"].lower()))
    return {
        "connected": bool(chat_ids), "rooms": len(chat_ids), "reason": reason, "viewers": viewers,
        "quota_used": quota_used(state), "quota_budget": settings["chat_quota_daily"],
        "delay": _safe_delay(settings),
        "last_round": state.get("last_round"),
        "links": links_view(settings, state),
        "title": board_title(settings),
        "rounds": data["rounds"], "since": data["since"],
        "player_count": len(players),
        "players": players[:100],
    }
