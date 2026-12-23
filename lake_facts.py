#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Lake Facts & Trivia overlay.

Writes verified facts and quiz questions about the lake the camera looks at,
using Google's Gemini API with Google Search grounding, and renders them as an
overlay card that sits in its own movable, resizable box on the stream (the
"facts" slot in overlay_layout.py).

Accuracy guard, in order:
  1. Every batch is written with Google Search grounding switched on, under a
     system prompt that forbids guessing and makes the model label legends as
     legends.
  2. A second grounded call fact-checks every item on its own and anything not
     confirmed "true" is dropped (settings: verify). With that off, an item is
     only kept when Google returned a search source that supports its text.
  3. Items the operator deletes in the WebUI never come back (their text is
     remembered and new batches are de-duplicated against it).

Cost guard: every call is metered from the token counts Google returns
(usageMetadata) plus search queries, priced from MODELS (or the operator's own
prices). Before each call the worst case for that call is checked against the
daily and lifetime caps; when a cap is reached no more calls are made and the
overlay keeps rotating the facts it already has, so it never goes blank.

Files in /config (VANTAGECAM_CONFIG_DIR):
  lake_facts.json        settings (WebUI)
  lake_facts_bank.json   the facts and quizzes
  lake_facts_usage.json  tokens, searches and cost per day / month / total
  lake_facts_status.json what the overlay daemon is doing (WebUI)
  facts_overlay.png      the card ffmpeg reads through facts_list.txt

CLI:
  lake_facts.py run              overlay daemon (start.sh keeps it running)
  lake_facts.py init             blank card + playlist (start.sh, at boot)
  lake_facts.py generate         one batch now (respects the caps)
  lake_facts.py render OUT W H   render a sample card (testing)
"""

import os
import re
import sys
import json
import time
import random
import hashlib
import datetime
import tempfile
import threading
import urllib.error
import urllib.request

try:
    import fcntl
except ImportError:          # not on Linux - locks become no-ops
    fcntl = None

CONFIG_DIR = os.getenv("VANTAGECAM_CONFIG_DIR", "/config")
SETTINGS_FILE = os.path.join(CONFIG_DIR, "lake_facts.json")
BANK_FILE = os.path.join(CONFIG_DIR, "lake_facts_bank.json")
USAGE_FILE = os.path.join(CONFIG_DIR, "lake_facts_usage.json")
STATUS_FILE = os.path.join(CONFIG_DIR, "lake_facts_status.json")
LAST_CALL_FILE = os.path.join(CONFIG_DIR, "lake_facts_last_call.json")
OUTPUT_PNG = os.path.join(CONFIG_DIR, "facts_overlay.png")
PLAYLIST = os.path.join(CONFIG_DIR, "facts_list.txt")
NEXT_FLAG = os.path.join(CONFIG_DIR, "facts_next.flag")
GEN_LOCK = os.path.join(CONFIG_DIR, "lake_facts_gen.lock")
DATA_LOCK = os.path.join(CONFIG_DIR, "lake_facts_data.lock")

API_BASE = os.getenv("GEMINI_API_BASE", "https://generativelanguage.googleapis.com/v1beta")
# Thinking tokens count against this limit on Gemini 2.5/3, so leave room
MAX_OUTPUT_TOKENS = 16384
# Generous worst-case guesses used only for the pre-call budget check
EST_TOOL_INPUT_TOKENS = 12000
EST_SEARCH_QUERIES = 6
MAX_BANK = 600
REMEMBER_DELETED = 300
VERIFY_GROUP = 5

# Prices in USD per 1M tokens; search in USD per 1,000 billable units.
# search_unit "query": every Google search the model runs is billed (Gemini 3).
# search_unit "prompt": each grounded request is billed once (Gemini 2.5).
# free_search: (allowance, "month"|"day") Google gives before charging.
# Sources: ai.google.dev/gemini-api/docs/pricing, December 2026.
MODELS = {
    "gemini-3.1-flash-lite": {"label": "Gemini 3.1 Flash-Lite (cheapest)",
                              "in": 0.25, "out": 1.50, "search": 14.0,
                              "search_unit": "query", "free_search": (5000, "month")},
    "gemini-3-flash-preview": {"label": "Gemini 3 Flash (preview)",
                               "in": 0.50, "out": 3.00, "search": 14.0,
                               "search_unit": "query", "free_search": (5000, "month")},
    "gemini-3.8-flash": {"label": "Gemini 3.8 Flash (newest, recommended)",
                         "in": 1.50, "out": 7.50, "search": 14.0,
                         "search_unit": "query", "free_search": (5000, "month")},
    "gemini-3.5-flash": {"label": "Gemini 3.5 Flash",
                         "in": 1.50, "out": 9.00, "search": 14.0,
                         "search_unit": "query", "free_search": (5000, "month")},
    "gemini-2.5-flash-lite": {"label": "Gemini 2.5 Flash-Lite (older)",
                              "in": 0.10, "out": 0.40, "search": 35.0,
                              "search_unit": "prompt", "free_search": (1500, "day")},
    "gemini-2.5-flash": {"label": "Gemini 2.5 Flash (older)",
                         "in": 0.30, "out": 2.50, "search": 35.0,
                         "search_unit": "prompt", "free_search": (1500, "day")},
}
DEFAULT_MODEL = "gemini-3.8-flash"

CATEGORIES = {
    "history": "History",
    "nature": "Nature & Wildlife",
    "science": "Science & Geology",
    "funny": "Funny But True",
    "legends": "Legends & Lore",
    "people": "People & Places",
    "recent": "Recent News",
}

# Accent colour per category (header text + side bar)
ACCENTS = {
    "history": (232, 184, 96), "nature": (110, 205, 120), "science": (110, 180, 245),
    "funny": (250, 140, 190), "legends": (185, 150, 250), "people": (245, 160, 90),
    "recent": (90, 215, 215), "quiz": (255, 210, 70), "answer": (120, 220, 120),
}

DEFAULTS = {
    "enabled": False,
    "lake_name": "",
    "lake_region": "",
    "title": "",
    "model": DEFAULT_MODEL,
    "custom_model": "",
    "custom_price_in": 0.0,
    "custom_price_out": 0.0,
    "search_price": 14.0,
    "free_searches": True,
    "categories": list(CATEGORIES.keys()),
    "quiz_percent": 35,
    "show_seconds": 45,
    "quiz_reveal_seconds": 20,
    "answer_seconds": 15,
    "hide_seconds": 0,
    "batch_size": 20,
    "verify": True,
    "library_size": 120,
    "refresh_days": 30,
    "max_batches_per_day": 12,
    "min_refill_minutes": 10,
    "daily_limit_usd": 3.0,
    "total_limit_usd": 0.0,
    "show_sources": True,
    "opacity": 78,
    # chat game (chat_game.py)
    "chat_enabled": False,
    "chat_replies": True,
    "chat_jabs": True,
    "chat_delay_auto": True,
    "chat_delay_seconds": 30,
    "chat_quota_daily": 3000,
    "chat_all_broadcasts": True,     # every live broadcast's chat (16:9 + vertical)
    "chat_extra_video_id": "",       # an extra broadcast by video id (optional)
    # chat command that answers with one line of links (chat_game.py "!links")
    "links_enabled": False,
    "links_command": "!links",
    "links_text": "",
    "links_cooldown": 60,            # seconds between two replies in one chat
    "links_daily_max": 40,           # replies a day, all chats together
    "links_poll_seconds": 0,         # extra chat reads between quizzes (0 = none)
    "links_auto_minutes": 0,         # post the line by itself this often (0 = never)
    "leaderboard_title": "",
    "leaderboard_every": 8,
    "leaderboard_seconds": 20,
    "leaderboard_size": 5,
}


# ==============================================================================
#  Small helpers
# ==============================================================================

def log(msg):
    # start.sh adds the timestamp when it relays the daemon's output
    print(f"[Facts] {msg}", flush=True)


def _read_json(path, default):
    try:
        with open(path, "r", encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def _write_json(path, data):
    directory = os.path.dirname(path) or "."
    os.makedirs(directory, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".lf.", suffix=".tmp", dir=directory)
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


class _FileLock:
    """flock-based lock shared by the daemon and the WebUI process."""

    def __init__(self, path, blocking=True):
        self.path, self.blocking, self.fd = path, blocking, None

    def __enter__(self):
        if fcntl is None:
            return self
        os.makedirs(os.path.dirname(self.path) or ".", exist_ok=True)
        self.fd = os.open(self.path, os.O_RDWR | os.O_CREAT, 0o600)
        flags = fcntl.LOCK_EX | (0 if self.blocking else fcntl.LOCK_NB)
        try:
            fcntl.flock(self.fd, flags)
        except OSError:
            os.close(self.fd)
            self.fd = None
            raise BlockingIOError("locked")
        return self

    def __exit__(self, *exc):
        if self.fd is not None:
            fcntl.flock(self.fd, fcntl.LOCK_UN)
            os.close(self.fd)
            self.fd = None


def _num(value, fallback, lo=None, hi=None, kind=float):
    try:
        v = kind(value)
    except (TypeError, ValueError):
        return fallback
    if v != v:   # NaN
        return fallback
    if lo is not None:
        v = max(lo, v)
    if hi is not None:
        v = min(hi, v)
    return v


def _clean_text(value, limit):
    s = re.sub(r"\s+", " ", str(value or "")).strip()
    return s[:limit]


def today(now=None):
    return datetime.date.fromtimestamp(now if now is not None else time.time()).isoformat()


def month(now=None):
    return today(now)[:7]


def norm(text):
    """Lower-case words only - for de-duplication and matching."""
    return " ".join(re.findall(r"[a-z0-9]+", str(text).lower()))


# ==============================================================================
#  Settings
# ==============================================================================

def sanitize_settings(raw):
    raw = raw if isinstance(raw, dict) else {}
    d = DEFAULTS
    s = {}
    s["enabled"] = bool(raw.get("enabled", d["enabled"]))
    s["lake_name"] = _clean_text(raw.get("lake_name", ""), 120)
    s["lake_region"] = _clean_text(raw.get("lake_region", ""), 160)
    s["title"] = _clean_text(raw.get("title", ""), 60)
    model = str(raw.get("model", d["model"]) or "").strip()
    s["model"] = model if model in MODELS or model == "custom" else DEFAULT_MODEL
    custom = str(raw.get("custom_model", "") or "").strip()
    s["custom_model"] = custom if re.fullmatch(r"[A-Za-z0-9._-]{1,80}", custom) else ""
    s["custom_price_in"] = _num(raw.get("custom_price_in"), 0.0, 0.0, 1000.0)
    s["custom_price_out"] = _num(raw.get("custom_price_out"), 0.0, 0.0, 1000.0)
    s["search_price"] = _num(raw.get("search_price"), d["search_price"], 0.0, 1000.0)
    s["free_searches"] = bool(raw.get("free_searches", d["free_searches"]))
    cats = raw.get("categories", d["categories"])
    cats = [c for c in cats if c in CATEGORIES] if isinstance(cats, list) else []
    s["categories"] = cats or list(CATEGORIES.keys())
    s["quiz_percent"] = _num(raw.get("quiz_percent"), d["quiz_percent"], 0, 100, int)
    s["show_seconds"] = _num(raw.get("show_seconds"), d["show_seconds"], 10, 900, int)
    s["quiz_reveal_seconds"] = _num(raw.get("quiz_reveal_seconds"), d["quiz_reveal_seconds"], 5, 300, int)
    s["answer_seconds"] = _num(raw.get("answer_seconds"), d["answer_seconds"], 5, 300, int)
    s["hide_seconds"] = _num(raw.get("hide_seconds"), d["hide_seconds"], 0, 3600, int)
    s["batch_size"] = _num(raw.get("batch_size"), d["batch_size"], 4, 40, int)
    s["verify"] = bool(raw.get("verify", d["verify"]))
    s["library_size"] = _num(raw.get("library_size"), d["library_size"], 10, MAX_BANK, int)
    s["refresh_days"] = _num(raw.get("refresh_days"), d["refresh_days"], 0, 365, int)
    s["max_batches_per_day"] = _num(raw.get("max_batches_per_day"), d["max_batches_per_day"], 1, 48, int)
    s["min_refill_minutes"] = _num(raw.get("min_refill_minutes"), d["min_refill_minutes"], 5, 1440, int)
    s["daily_limit_usd"] = round(_num(raw.get("daily_limit_usd"), d["daily_limit_usd"], 0.0, 1000.0), 4)
    s["total_limit_usd"] = round(_num(raw.get("total_limit_usd"), d["total_limit_usd"], 0.0, 100000.0), 4)
    s["show_sources"] = bool(raw.get("show_sources", d["show_sources"]))
    s["opacity"] = _num(raw.get("opacity"), d["opacity"], 0, 100, int)
    s["chat_enabled"] = bool(raw.get("chat_enabled", d["chat_enabled"]))
    s["chat_replies"] = bool(raw.get("chat_replies", d["chat_replies"]))
    s["chat_jabs"] = bool(raw.get("chat_jabs", d["chat_jabs"]))
    s["chat_delay_auto"] = bool(raw.get("chat_delay_auto", d["chat_delay_auto"]))
    s["chat_delay_seconds"] = _num(raw.get("chat_delay_seconds"), d["chat_delay_seconds"], 0, 120, int)
    s["chat_quota_daily"] = _num(raw.get("chat_quota_daily"), d["chat_quota_daily"], 0, 10000, int)
    s["chat_all_broadcasts"] = bool(raw.get("chat_all_broadcasts", d["chat_all_broadcasts"]))
    s["chat_extra_video_id"] = video_id(raw.get("chat_extra_video_id", ""))
    s["links_enabled"] = bool(raw.get("links_enabled", d["links_enabled"]))
    command = _clean_text(raw.get("links_command", d["links_command"]), 20).split(" ")[0].lower()
    s["links_command"] = command if command.startswith("!") and len(command) > 1 else d["links_command"]
    s["links_text"] = _clean_text(raw.get("links_text", ""), 200)
    s["links_cooldown"] = _num(raw.get("links_cooldown"), d["links_cooldown"], 30, 600, int)
    s["links_daily_max"] = _num(raw.get("links_daily_max"), d["links_daily_max"], 1, 200, int)
    poll = _num(raw.get("links_poll_seconds"), d["links_poll_seconds"], 0, 3600, int)
    s["links_poll_seconds"] = 0 if poll <= 0 else max(60, poll)
    auto = _num(raw.get("links_auto_minutes"), d["links_auto_minutes"], 0, 1440, int)
    s["links_auto_minutes"] = 0 if auto <= 0 else max(15, auto)
    s["leaderboard_title"] = _clean_text(raw.get("leaderboard_title", ""), 50)
    s["leaderboard_every"] = _num(raw.get("leaderboard_every"), d["leaderboard_every"], 0, 100, int)
    s["leaderboard_seconds"] = _num(raw.get("leaderboard_seconds"), d["leaderboard_seconds"], 5, 120, int)
    s["leaderboard_size"] = _num(raw.get("leaderboard_size"), d["leaderboard_size"], 3, 10, int)
    return s


def video_id(value):
    """An 11-character YouTube video id from an id or a watch/live/youtu.be
    URL, or '' when there is none."""
    text = str(value or "").strip()
    m = re.search(r"(?:v=|youtu\.be/|/live/|/shorts/)([A-Za-z0-9_-]{11})", text)
    if m:
        return m.group(1)
    return text if re.fullmatch(r"[A-Za-z0-9_-]{11}", text) else ""


def load_settings():
    return sanitize_settings(_read_json(SETTINGS_FILE, {}))


def save_settings(raw):
    s = sanitize_settings(raw)
    _write_json(SETTINGS_FILE, s)
    return s


def model_id(settings):
    if settings["model"] == "custom":
        return settings["custom_model"] or DEFAULT_MODEL
    return settings["model"]


def pricing(settings):
    """{'in','out','search','search_unit','free_search'} for the chosen model."""
    if settings["model"] == "custom":
        return {"in": settings["custom_price_in"], "out": settings["custom_price_out"],
                "search": settings["search_price"], "search_unit": "query",
                "free_search": (0, "month")}
    p = dict(MODELS[settings["model"]])
    p["search"] = settings["search_price"] if settings["search_price"] > 0 else p["search"]
    if not settings["free_searches"]:
        p["free_search"] = (0, p["free_search"][1])
    return p


def api_key():
    try:
        import secrets_store
        return secrets_store.get("gemini_api_key")
    except Exception:
        return os.getenv("GEMINI_API_KEY", "")


# ==============================================================================
#  Usage ledger and caps
# ==============================================================================

def _empty_bucket():
    return {"calls": 0, "input": 0, "output": 0, "thinking": 0,
            "search_queries": 0, "search_prompts": 0, "cost": 0.0}


def load_usage():
    u = _read_json(USAGE_FILE, {})
    if not isinstance(u, dict):
        u = {}
    u.setdefault("days", {})
    u.setdefault("months", {})
    u.setdefault("total", _empty_bucket())
    u.setdefault("since", today())
    return u


def cost_of(p, tokens_in, tokens_out, searches_billed):
    return (tokens_in * p["in"] + tokens_out * p["out"]) / 1_000_000 + searches_billed * p["search"] / 1000


def billable_searches(p, usage, queries, prompts, now=None):
    """How many of this call's search units Google charges for, after the
    free allowance already used this day/month (from our own ledger)."""
    units = queries if p["search_unit"] == "query" else prompts
    allowance, period = p["free_search"]
    if allowance <= 0 or units <= 0:
        return units
    if period == "day":
        used_bucket = usage["days"].get(today(now), {})
    else:
        used_bucket = usage["months"].get(month(now), {})
    used = used_bucket.get("search_queries" if p["search_unit"] == "query" else "search_prompts", 0)
    free_left = max(0, allowance - used)
    return max(0, units - free_left)


def record_usage(settings, meta, now=None):
    """Add one API call to the ledger; returns its cost in USD."""
    p = pricing(settings)
    with _FileLock(DATA_LOCK):
        usage = load_usage()
        billed = billable_searches(p, usage, meta["search_queries"], meta["search_prompts"], now)
        cost = cost_of(p, meta["input"], meta["output"] + meta["thinking"], billed)
        for bucket in (usage["days"].setdefault(today(now), _empty_bucket()),
                       usage["months"].setdefault(month(now), _empty_bucket()),
                       usage["total"]):
            for k in ("input", "output", "thinking", "search_queries", "search_prompts"):
                bucket[k] = bucket.get(k, 0) + int(meta.get(k, 0))
            bucket["calls"] = bucket.get("calls", 0) + 1
            bucket["cost"] = round(bucket.get("cost", 0.0) + cost, 6)
        # keep 120 days / 24 months
        for key, keep in (("days", 120), ("months", 24)):
            for old in sorted(usage[key])[:-keep]:
                del usage[key][old]
        _write_json(USAGE_FILE, usage)
    return cost


def reset_total():
    with _FileLock(DATA_LOCK):
        usage = load_usage()
        usage["total"] = _empty_bucket()
        usage["since"] = today()
        _write_json(USAGE_FILE, usage)


def worst_case_cost(settings, prompt_chars):
    p = pricing(settings)
    tokens_in = prompt_chars // 3 + EST_TOOL_INPUT_TOKENS
    searches = EST_SEARCH_QUERIES if p["search_unit"] == "query" else 1
    return cost_of(p, tokens_in, MAX_OUTPUT_TOKENS, searches)


def budget_left(settings, usage=None, now=None):
    """(daily_left, total_left) in USD; None means no limit."""
    usage = usage or load_usage()
    spent_today = usage["days"].get(today(now), {}).get("cost", 0.0)
    daily = settings["daily_limit_usd"]
    daily_left = max(0.0, daily - spent_today) if daily > 0 else None
    total = settings["total_limit_usd"]
    total_left = max(0.0, total - usage["total"].get("cost", 0.0)) if total > 0 else None
    return daily_left, total_left


def can_spend(settings, estimate, usage=None, now=None):
    """(ok, reason). A cap of 0 means no cap."""
    daily_left, total_left = budget_left(settings, usage, now)
    if daily_left is not None and estimate > daily_left:
        return False, (f"daily limit reached (${settings['daily_limit_usd']:.2f}/day, "
                       f"${daily_left:.3f} left, a call can cost up to ${estimate:.3f})")
    if total_left is not None and estimate > total_left:
        return False, (f"lifetime limit reached (${settings['total_limit_usd']:.2f} total, "
                       f"${total_left:.3f} left)")
    return True, ""


# ==============================================================================
#  Prompts
# ==============================================================================

SYSTEM_PROMPT = """You are the researcher behind an on-screen "facts and trivia" card on a live webcam stream of a lake. Thousands of people read these cards, so a single invented fact is a failure. Accuracy matters far more than quantity.

Rules you must follow:
1. Use Google Search for every item. Only write things you found stated in reliable sources (government and park agencies, museums, historical societies, universities, encyclopedias, established news outlets). Never rely on memory alone.
2. If you are not sure, leave it out. Never guess numbers, dates, names, depths, sizes or records. Copy figures exactly as the source gives them, with units.
3. Only write about THIS lake, its shoreline, islands, rivers and the communities right around it. If a search result is about a different lake with a similar name, ignore it.
4. Legends, myths, ghost stories and folklore are welcome, but always present them as stories, e.g. "Local legend says...", "According to Anishinaabe tradition...". Never state a legend as fact. Only include a legend if a source records that the story is actually told.
5. "Funny" items must still be true: amusing real events, odd laws, quirky records, strange names. No made-up jokes, no punchlines that bend the truth.
6. Recent news must have a date you found. Prefer things from the last few years and say the year.
7. Be respectful: no tragedies told for laughs, no named private individuals, nothing political or hateful. Name Indigenous nations as the sources do.
8. Keep each item short enough to read on a TV screen in under 20 seconds.
9. Returning fewer items, or an empty list, is completely fine when the sources run out.
10. Reply with JSON only, no prose before or after."""


def _item_schema_text():
    return """Return a JSON array. Each element is one of:
{"kind":"fact","category":"<category>","headline":"<3-6 word hook>","text":"<the fact, max 220 characters>","source":"<website name you relied on, e.g. ontario.ca>"}
{"kind":"quiz","category":"<category>","question":"<max 140 characters>","choices":["<a>","<b>","<c>","<d>"],"answer":<index of the correct choice, 0-based>,"explanation":"<one sentence that states the verified answer, max 180 characters>","source":"<website name>"}
Quiz rules: 3 or 4 short choices (max 40 characters each), exactly one correct, the wrong ones clearly wrong but plausible, and never a trick question."""


def build_generation_prompt(settings, n_fact, n_quiz, avoid):
    lake = settings["lake_name"]
    where = f" ({settings['lake_region']})" if settings["lake_region"] else ""
    cats = ", ".join(f'"{k}" ({CATEGORIES[k]})' for k in settings["categories"])
    year = datetime.date.today().year
    lines = [
        f"Lake: {lake}{where}. Today's date is {datetime.date.today().isoformat()}.",
        f"Use Google Search to research {lake}. Do not write anything from memory. "
        "Run these searches first:",
        f'  "{lake} history"',
        f'  "{lake} legend OR folklore"',
        f'  "{lake} fish and wildlife"',
        f'  "{lake} how it formed geology"',
        f'  "{lake} interesting facts"',
        f'  "{lake} news {year}"',
        "and any follow-up searches you need to confirm each detail.",
        f"Then write {n_fact} facts and {n_quiz} quiz questions about it, using only what "
        "the search results say.",
        f"Use these categories, spread across them: {cats}.",
        "Cover the whole timeline: geology and how the lake formed, Indigenous history, "
        "early explorers and settlers, industry and logging, cottages and tourism, wildlife "
        "and fish, weather records, famous visitors, shipwrecks, myths and legends, and the "
        "most recent news you can find.",
        _item_schema_text(),
    ]
    if avoid:
        lines.append("Do NOT repeat any of these, already shown on the stream:")
        lines.extend(f"- {a}" for a in avoid)
    return "\n".join(lines)


def statement_of(item):
    """The claim an item makes, in one sentence, for the fact-checker."""
    if item["kind"] == "quiz":
        return (f"Q: {item['question']} Correct answer given: {item['choices'][item['answer']]}. "
                f"Other choices: {', '.join(c for i, c in enumerate(item['choices']) if i != item['answer'])}. "
                f"Explanation: {item['explanation']}")
    return item["text"]


def build_verify_prompt(settings, items, insist=False):
    lake = settings["lake_name"]
    where = f" ({settings['lake_region']})" if settings["lake_region"] else ""
    lines = []
    if insist:
        lines.append("Your previous answer did not use Google Search, so it could not be accepted. "
                     "This time you must call Google Search before answering.")
    lines += [
        f"Use Google Search to look up each of these statements about {lake}{where}. "
        "Run the suggested search under each one (and more if needed), then judge it ONLY "
        "by what the search results say - never from memory.",
        'Verdict "true" only if the results confirm every detail (names, numbers, dates, '
        'places) and it is about this lake; "false" if any detail is wrong; "unsure" if the '
        'results do not confirm it. For a legend, "true" means the results show the legend '
        "is really told AND the item presents it as a legend. For a quiz, the marked answer "
        "must be correct and every other choice wrong.",
        'Reply with JSON only: [{"n":<number>,"verdict":"true|false|unsure","source":"<website the result came from>"}]',
        "",
    ]
    for i, item in enumerate(items, 1):
        hook = item.get("headline") or item.get("question") or item.get("text", "")[:60]
        lines.append(f"{i}. [{item['category']}] {statement_of(item)}")
        lines.append(f'   search: "{lake} {hook}"')
    return "\n".join(lines)


# ==============================================================================
#  Gemini API
# ==============================================================================

class GeminiError(Exception):
    pass


NO_SEARCH_HELP = ("Gemini answered from memory instead of running a Google search, so nothing "
                  "was kept (unchecked facts never go on air). If \"Test key\" also reports no "
                  "search, Google Search grounding is not enabled for the key: it needs billing "
                  "on the key's Google Cloud project.")


def _diagnose(model, status, data, error=""):
    """Write what Google returned for the last call (never the key) so the
    WebUI can show why a batch failed."""
    info = {"at": int(time.time()), "model": model, "http_status": status, "error": error}
    if isinstance(data, dict):
        cand = (data.get("candidates") or [{}])[0] or {}
        gm = cand.get("groundingMetadata") or {}
        parts = ((cand.get("content") or {}).get("parts")) or []
        info.update({
            "finish_reason": cand.get("finishReason", ""),
            "usage": data.get("usageMetadata") or {},
            "prompt_feedback": data.get("promptFeedback") or {},
            "grounding_keys": sorted(gm.keys()),
            "search_queries": gm.get("webSearchQueries") or [],
            "sources": [((c or {}).get("web") or {}).get("title", "") for c in gm.get("groundingChunks") or []][:20],
            "candidate_keys": sorted(cand.keys()),
            "text_start": "".join(p.get("text", "") for p in parts
                                  if isinstance(p, dict) and not p.get("thought"))[:1500],
        })
    calls = _read_json(LAST_CALL_FILE, {})
    calls = calls.get("calls", []) if isinstance(calls, dict) else []
    try:
        _write_json(LAST_CALL_FILE, {"calls": ([info] + calls)[:4]})
    except OSError:
        pass


def call_gemini(settings, prompt, key=None, timeout=180, opener=None):
    """One grounded generateContent call. Returns (text, grounding, meta).

    meta: input/output/thinking token counts and search counts for billing.
    The key travels in a header, never in the URL, so it cannot end up in a
    proxy or access log.
    """
    key = key if key is not None else api_key()
    if not key:
        raise GeminiError("no Gemini API key set")
    body = {
        "systemInstruction": {"parts": [{"text": SYSTEM_PROMPT}]},
        "contents": [{"role": "user", "parts": [{"text": prompt}]}],
        "tools": [{"google_search": {}}],
        "generationConfig": {"maxOutputTokens": MAX_OUTPUT_TOKENS},
    }
    url = f"{API_BASE}/models/{model_id(settings)}:generateContent"
    req = urllib.request.Request(url, data=json.dumps(body).encode("utf-8"), method="POST",
                                 headers={"Content-Type": "application/json",
                                          "x-goog-api-key": key})
    model = model_id(settings)
    try:
        with (opener or urllib.request.urlopen)(req, timeout=timeout) as resp:
            data = json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        detail = ""
        try:
            detail = json.loads(e.read().decode("utf-8")).get("error", {}).get("message", "")
        except Exception:
            pass
        msg = f"Gemini API HTTP {e.code}: {detail[:300] or e.reason}"
        _diagnose(model, e.code, None, msg)
        raise GeminiError(msg) from None
    except (urllib.error.URLError, OSError, ValueError) as e:
        _diagnose(model, None, None, f"unreachable: {e}")
        raise GeminiError(f"Gemini API unreachable: {e}") from None
    _diagnose(model, 200, data)
    return parse_response(data)


def test_key(settings=None, caller=None):
    result = _test_key(settings, caller)
    set_status(last_test=result["message"], last_test_ok=result["ok"], last_test_at=int(time.time()))
    return result


def _test_key(settings=None, caller=None):
    """One small grounded question, to prove the key, model and Google Search
    grounding all work. Costs a fraction of a cent (counted in the usage)."""
    settings = settings or load_settings()
    place = settings["lake_name"] or "Lake Ontario"
    if settings["lake_region"]:
        place += f" ({settings['lake_region']})"
    prompt = (f"Use Google Search to find one recent news headline about {place}. "
              'Reply with JSON only: [{"headline":"...","date":"...","source":"<website>"}]')
    ok, why = can_spend(settings, worst_case_cost(settings, len(prompt)))
    if not ok:
        return {"ok": False, "message": f"Not tested: {why}."}
    try:
        text, grounding, meta = (caller or (lambda pr: call_gemini(settings, pr)))(prompt)
    except GeminiError as e:
        return {"ok": False, "message": str(e)}
    cost = record_usage(settings, meta)
    searched = bool(grounding["queries"] or grounding["chunks"])
    if searched:
        set_status(last_error="", search_failed_at=0)
        sources = ", ".join(sorted({_domain(c["title"] or c["uri"]) for c in grounding["chunks"]})[:4])
        return {"ok": True, "message": f"Key works and Google Search is on ({len(grounding['queries'])} "
                                       f"searches{', sources: ' + sources if sources else ''}). Cost ${cost:.4f}."}
    return {"ok": False, "message": "The key works, but " + NO_SEARCH_HELP[0].lower() + NO_SEARCH_HELP[1:]
            + f" (cost ${cost:.4f})"}


def parse_response(data):
    um = data.get("usageMetadata") or {}
    cand = (data.get("candidates") or [{}])[0] or {}
    parts = ((cand.get("content") or {}).get("parts")) or []
    text = "".join(p.get("text", "") for p in parts if isinstance(p, dict) and not p.get("thought"))
    gm = cand.get("groundingMetadata") or {}
    queries = [q for q in (gm.get("webSearchQueries") or []) if q]
    chunks = []
    for c in gm.get("groundingChunks") or []:
        web = (c or {}).get("web") or {}
        chunks.append({"title": str(web.get("title") or ""), "uri": str(web.get("uri") or "")})
    supports = []
    for s in gm.get("groundingSupports") or []:
        seg = (s or {}).get("segment") or {}
        supports.append({"text": str(seg.get("text") or ""),
                         "chunks": [i for i in (s.get("groundingChunkIndices") or []) if isinstance(i, int)]})
    meta = {
        # Search results the model read are billed as input tokens
        "input": int(um.get("promptTokenCount", 0)) + int(um.get("toolUsePromptTokenCount", 0)),
        "output": int(um.get("candidatesTokenCount", 0)),
        "thinking": int(um.get("thoughtsTokenCount", 0)),
        "search_queries": len(queries),
        "search_prompts": 1 if (queries or chunks) else 0,
        "finish": cand.get("finishReason", ""),
    }
    return text, {"queries": queries, "chunks": chunks, "supports": supports}, meta


def extract_json_array(text):
    """The first JSON array in a model reply (tolerates ```json fences)."""
    text = text.strip()
    text = re.sub(r"^```(?:json)?\s*|\s*```$", "", text)
    start = text.find("[")
    while start != -1:
        depth, in_str, esc = 0, False, False
        for i in range(start, len(text)):
            ch = text[i]
            if in_str:
                if esc:
                    esc = False
                elif ch == "\\":
                    esc = True
                elif ch == '"':
                    in_str = False
            elif ch == '"':
                in_str = True
            elif ch == "[":
                depth += 1
            elif ch == "]":
                depth -= 1
                if depth == 0:
                    try:
                        val = json.loads(text[start:i + 1])
                        if isinstance(val, list):
                            return val
                    except ValueError:
                        pass
                    break
        start = text.find("[", start + 1)
    return []


# ==============================================================================
#  Items
# ==============================================================================

def validate_item(raw):
    """A clean item dict, or None if it is malformed."""
    if not isinstance(raw, dict):
        return None
    kind = raw.get("kind")
    cat = raw.get("category") if raw.get("category") in CATEGORIES else None
    if cat is None:
        return None
    source = _clean_text(raw.get("source", ""), 80)
    if kind == "fact":
        text = _clean_text(raw.get("text"), 300)
        if len(text) < 20:
            return None
        return {"kind": "fact", "category": cat,
                "headline": _clean_text(raw.get("headline", ""), 60),
                "text": text, "source": source}
    if kind == "quiz":
        q = _clean_text(raw.get("question"), 200)
        choices = raw.get("choices")
        if len(q) < 10 or not isinstance(choices, list) or not 2 <= len(choices) <= 4:
            return None
        choices = [_clean_text(c, 60) for c in choices]
        if any(not c for c in choices) or len({norm(c) for c in choices}) != len(choices):
            return None
        ans = raw.get("answer")
        if isinstance(ans, bool) or not isinstance(ans, int) or not 0 <= ans < len(choices):
            return None
        return {"kind": "quiz", "category": cat, "question": q, "choices": choices,
                "answer": ans, "explanation": _clean_text(raw.get("explanation", ""), 240),
                "source": source}
    return None


def item_key(item):
    return norm(item["question"] if item["kind"] == "quiz" else item["text"])


def _similar(a, b):
    """Word-overlap similarity, 0..1 (cheap near-duplicate check)."""
    wa, wb = set(a.split()), set(b.split())
    if not wa or not wb:
        return 0.0
    return len(wa & wb) / min(len(wa), len(wb))


def is_duplicate(key, known_keys, threshold=0.8):
    return any(key == k or _similar(key, k) >= threshold for k in known_keys)


def _domain(s):
    s = str(s or "").lower().strip()
    s = re.sub(r"^https?://", "", s).split("/")[0]
    return s[4:] if s.startswith("www.") else s


def supported_by_grounding(items, raw_text, grounding):
    """For each item, the grounding chunk indices whose cited text falls
    inside that item in the model's reply (used when verify is off)."""
    found = []
    positions = []
    for item in items:
        anchor = item["question"] if item["kind"] == "quiz" else item["text"]
        pos = raw_text.find(anchor[:40])
        positions.append(pos)
        found.append(set())
    order = sorted((p, i) for i, p in enumerate(positions) if p >= 0)
    for sup in grounding["supports"]:
        seg = sup["text"].strip()
        if len(seg) < 12:
            continue
        pos = raw_text.find(seg)
        if pos < 0:
            # fall back to word matching against every item
            ns = norm(seg)
            for i, item in enumerate(items):
                if ns and _similar(ns, item_key(item)) >= 0.6:
                    found[i].update(sup["chunks"])
            continue
        owner = None
        for p, i in order:
            if p <= pos + len(seg) - 1:
                owner = i
            else:
                break
        if owner is not None:
            found[owner].update(sup["chunks"])
    return found


def pick_source(item, chunk_titles, claimed):
    """A short source name to show on the card, only from real search hits."""
    domains = [_domain(t) for t in chunk_titles if t]
    for want in (claimed, item.get("source", "")):
        d = _domain(want)
        if d and any(d == x or d.endswith("." + x) or x.endswith("." + d) for x in domains):
            return d
    return domains[0] if domains else ""


# ==============================================================================
#  Bank
# ==============================================================================

def load_bank():
    b = _read_json(BANK_FILE, {})
    if not isinstance(b, dict):
        b = {}
    b.setdefault("items", [])
    b.setdefault("deleted", [])
    b.setdefault("lake", "")
    b.setdefault("batches", [])
    return b


def bank_for_lake(bank, settings):
    """A bank written for another lake is set aside, never shown."""
    if bank.get("lake") and norm(bank["lake"]) != norm(settings["lake_name"]):
        return {"items": [], "deleted": [], "lake": settings["lake_name"], "batches": []}
    return bank


def _update_bank(fn):
    with _FileLock(DATA_LOCK):
        bank = load_bank()
        result = fn(bank)
        _write_json(BANK_FILE, bank)
        return result


def fresh_count(bank):
    return sum(1 for it in bank["items"] if it.get("shows", 0) == 0)


def batches_today(bank, now=None):
    d = today(now)
    return sum(1 for b in bank.get("batches", []) if b.get("day") == d)


def needs_refill(settings, bank, now=None):
    """(yes, reason) - automatic refill policy.

    Build mode: until the library holds library_size items, add a batch every
    min_refill_minutes (at most max_batches_per_day). After that the library
    is simply rotated and the AI is only asked again every refresh_days
    (0 = never) - or straight away when the lake changes, since a bank for
    another lake counts as empty.
    """
    now = now if now is not None else time.time()
    last = max((b.get("at", 0) for b in bank.get("batches", [])), default=0)
    if len(bank["items"]) < settings["library_size"]:
        if batches_today(bank, now) >= settings["max_batches_per_day"]:
            return False, "batch limit for today reached"
        if now - last < settings["min_refill_minutes"] * 60:
            return False, "building the library - waiting for the next batch"
        # A lake that keeps yielding little: stop hammering after a dry batch
        recent = bank.get("batches", [])[-3:]
        if len(recent) == 3 and all(b.get("kept", 0) == 0 for b in recent) and now - last < 86400:
            return False, "last batches found nothing new - retrying tomorrow"
        return True, "building the library"
    if settings["refresh_days"] <= 0:
        return False, "library full (monthly refresh off)"
    if now - last >= settings["refresh_days"] * 86400:
        return True, "scheduled refresh"
    return False, "library full - next refresh in %d days" % max(1, int((last + settings["refresh_days"] * 86400 - now) // 86400) + 1)


def choose_next(bank, settings, rng=random, last_id=None):
    """Least-shown first, oldest showing first among those, with a quiz share
    of roughly quiz_percent."""
    items = [it for it in bank["items"] if it.get("id") != last_id] or bank["items"]
    if not items:
        return None
    want_quiz = rng.random() * 100 < settings["quiz_percent"]
    pool = [it for it in items if (it["kind"] == "quiz") == want_quiz] or items
    min_shows = min(it.get("shows", 0) for it in pool)
    pool = [it for it in pool if it.get("shows", 0) == min_shows]
    oldest = min(it.get("last_shown", 0) for it in pool)
    pool = [it for it in pool if it.get("last_shown", 0) == oldest]
    return rng.choice(pool)


def mark_shown(item_id, now=None):
    def fn(bank):
        for it in bank["items"]:
            if it.get("id") == item_id:
                it["shows"] = it.get("shows", 0) + 1
                it["last_shown"] = int(now if now is not None else time.time())
    _update_bank(fn)


def delete_item(item_id):
    def fn(bank):
        keep, gone = [], None
        for it in bank["items"]:
            if it.get("id") == item_id:
                gone = it
            else:
                keep.append(it)
        bank["items"] = keep
        if gone:
            bank["deleted"] = (bank.get("deleted", []) + [item_key(gone)])[-REMEMBER_DELETED:]
        return gone is not None
    return _update_bank(fn)


def clear_bank():
    _update_bank(lambda bank: bank.update(items=[], batches=[]))


# ==============================================================================
#  Generation
# ==============================================================================

def generate_batch(settings=None, manual=False, caller=None, now=None):
    """Write, fact-check and store one batch. Returns a summary dict.
    caller(prompt) -> (text, grounding, meta) can replace the API (tests)."""
    settings = settings or load_settings()
    if not settings["lake_name"]:
        return {"ok": False, "message": "Set the lake name first."}
    if caller is None and not api_key():
        return {"ok": False, "message": "Add your Gemini API key first."}
    try:
        lock = _FileLock(GEN_LOCK, blocking=False)
        lock.__enter__()
    except BlockingIOError:
        return {"ok": False, "message": "A batch is already being generated."}
    set_status(generating=True, generating_since=int(time.time()))
    try:
        return _generate_locked(settings, manual, caller or (lambda pr: call_gemini(settings, pr)), now)
    except Exception as e:      # never leave the WebUI showing "generating"
        set_status(last_error=f"generation failed: {e}")
        return {"ok": False, "message": f"Generation failed: {e}"}
    finally:
        set_status(generating=False)
        lock.__exit__(None, None, None)


def _record_batch(settings, now, proposed, kept, spent, manual):
    """Log a batch that added nothing, so the refill policy spaces retries."""
    def fn(b):
        if b.get("lake") and norm(b["lake"]) != norm(settings["lake_name"]):
            b["items"], b["deleted"], b["batches"] = [], [], []
        b["lake"] = settings["lake_name"]
        b["batches"] = (b.get("batches", []) + [{
            "at": int(now), "day": today(now), "proposed": proposed, "kept": kept,
            "cost": round(spent, 6), "manual": bool(manual)}])[-200:]
    _update_bank(fn)


def _generate_locked(settings, manual, caller, now):
    now = now if now is not None else time.time()
    bank = bank_for_lake(load_bank(), settings)
    known = [item_key(it) for it in bank["items"]] + list(bank.get("deleted", []))
    avoid = [(it.get("headline") or it.get("question") or it.get("text", ""))[:70]
             for it in sorted(bank["items"], key=lambda x: -x.get("created", 0))[:60]]
    n_quiz = round(settings["batch_size"] * settings["quiz_percent"] / 100)
    n_fact = settings["batch_size"] - n_quiz
    prompt = build_generation_prompt(settings, n_fact, n_quiz, avoid)

    calls = 1 + (1 if settings["verify"] else 0)
    estimate = worst_case_cost(settings, len(prompt)) * calls
    ok, why = can_spend(settings, estimate, now=now)
    if not ok:
        set_status(last_error=f"Paused: {why}")
        return {"ok": False, "message": f"Not generated: {why}."}

    spent = 0.0
    try:
        text, grounding, meta = caller(prompt)
    except GeminiError as e:
        set_status(last_error=str(e))
        return {"ok": False, "message": str(e)}
    spent += record_usage(settings, meta, now)

    items = [v for v in (validate_item(r) for r in extract_json_array(text)) if v]
    proposed = len(items)
    fresh, keys = [], list(known)
    for it in items:
        k = item_key(it)
        if not is_duplicate(k, keys):
            fresh.append(it)
            keys.append(k)
    titles = [c["title"] or c["uri"] for c in grounding["chunks"]]

    # With the fact-check on, the second (searched) call is the guard, so a
    # first draft written without searching can still be checked. Without
    # it, the draft itself must come from search results.
    if not settings["verify"] and not grounding["chunks"] and not grounding["queries"]:
        msg = NO_SEARCH_HELP
        set_status(last_error=msg, search_failed_at=int(time.time()))
        return {"ok": False, "message": msg, "cost": spent}
    if not fresh:
        msg = ("Gemini's reply had no usable new items" + (" (all duplicates)" if proposed else
               " (see 'Last call to Google' below)") + f", cost ${spent:.4f}.")
        set_status(last_error=msg)
        _record_batch(settings, now, proposed, 0, spent, manual)
        return {"ok": False, "message": msg, "cost": spent}

    kept = []
    if settings["verify"] and fresh:
        # Small groups: Gemini searches far more reliably when asked to look up
        # a handful of statements than when handed twenty at once. A group whose
        # reply did not search is asked once more; if it still did not search,
        # its items are dropped.
        searched_any = False
        for g in range(0, len(fresh), VERIFY_GROUP):
            group = fresh[g:g + VERIFY_GROUP]
            for attempt in range(2):
                ok, why = can_spend(settings, worst_case_cost(settings, 3000), now=now)
                if not ok:
                    set_status(last_error=f"Paused: {why}")
                    break
                try:
                    vtext, vground, vmeta = caller(build_verify_prompt(settings, group, insist=attempt > 0))
                except GeminiError as e:
                    set_status(last_error=f"fact-check failed: {e}")
                    break
                spent += record_usage(settings, vmeta, now)
                if vground["chunks"] or vground["queries"]:
                    break
            else:
                continue          # both attempts unsearched - group dropped
            if not (vground["chunks"] or vground["queries"]):
                continue          # budget or API error - group dropped
            searched_any = True
            verdicts = {}
            for v in extract_json_array(vtext):
                if isinstance(v, dict) and isinstance(v.get("n"), int):
                    verdicts[v["n"]] = v
            vtitles = titles + [c["title"] or c["uri"] for c in vground["chunks"]]
            for i, it in enumerate(group, 1):
                v = verdicts.get(i) or {}
                if str(v.get("verdict", "")).lower() == "true":
                    it["source"] = pick_source(it, vtitles, v.get("source", ""))
                    it["verified"] = "fact-checked"
                    kept.append(it)
        if not searched_any:
            msg = NO_SEARCH_HELP
            set_status(last_error=msg, search_failed_at=int(time.time()))
            _record_batch(settings, now, proposed, 0, spent, manual)
            return {"ok": False, "message": msg, "cost": spent}
    elif fresh:
        support = supported_by_grounding(fresh, text, grounding)
        for it, idx in zip(fresh, support):
            if idx:
                it["source"] = pick_source(it, [titles[i] for i in sorted(idx) if i < len(titles)], it["source"])
                it["verified"] = "search-backed"
                kept.append(it)

    stamp = int(now)
    for n, it in enumerate(kept):
        it["id"] = hashlib.sha1(f"{stamp}-{n}-{item_key(it)}".encode()).hexdigest()[:12]
        it["created"] = stamp
        it["shows"] = 0
        it["last_shown"] = 0

    def store(b):
        if b.get("lake") and norm(b["lake"]) != norm(settings["lake_name"]):
            b["items"], b["deleted"], b["batches"] = [], [], []
        b["lake"] = settings["lake_name"]
        b["items"].extend(kept)
        if len(b["items"]) > MAX_BANK:
            # drop the most-shown first
            b["items"].sort(key=lambda x: (x.get("shows", 0), -x.get("created", 0)))
            b["items"] = b["items"][:MAX_BANK]
        b["batches"] = (b.get("batches", []) + [{
            "at": stamp, "day": today(now), "proposed": proposed, "kept": len(kept),
            "cost": round(spent, 6), "manual": bool(manual)}])[-200:]
    _update_bank(store)

    dropped = proposed - len(kept)
    msg = (f"Added {len(kept)} new item{'s' if len(kept) != 1 else ''}"
           f" ({dropped} dropped as duplicates or unconfirmed), cost ${spent:.4f}.")
    log(msg)
    set_status(last_error="", last_batch=msg, search_failed_at=0)
    return {"ok": True, "message": msg, "kept": len(kept), "proposed": proposed, "cost": spent}


# ==============================================================================
#  Rendering
# ==============================================================================

FONT_DIRS = ["/usr/share/fonts/truetype/dejavu", "/usr/share/fonts/dejavu",
             "/usr/share/fonts/TTF", "/usr/share/fonts/truetype"]
_fonts = {}


def _font(size, bold=True):
    from PIL import ImageFont
    key = (int(size), bold)
    if key not in _fonts:
        name = "DejaVuSans-Bold.ttf" if bold else "DejaVuSans.ttf"
        font = None
        for d in FONT_DIRS:
            path = os.path.join(d, name)
            if os.path.exists(path):
                font = ImageFont.truetype(path, int(size))
                break
        if font is None:
            try:
                font = ImageFont.load_default(size=int(size))
            except TypeError:
                font = ImageFont.load_default()
        _fonts[key] = font
    return _fonts[key]


def _text_w(draw, text, font):
    return draw.textlength(text, font=font)


def _wrap(draw, text, font, width):
    lines = []
    for para in str(text).split("\n"):
        words, line = para.split(), ""
        for w in words:
            trial = f"{line} {w}".strip()
            if _text_w(draw, trial, font) <= width or not line:
                line = trial
            else:
                lines.append(line)
                line = w
        lines.append(line)
    return lines


def _layout(draw, blocks, width, height, scale):
    """[(lines, font, line_h, color, gap)] for one scale, plus total height.
    block: (text, rel_size, bold, color, gap_rel)"""
    out, total = [], 0
    for text, rel, bold, color, gap in blocks:
        size = max(8, int(rel * scale))
        font = _font(size, bold)
        if isinstance(text, tuple):   # two columns
            colw = width / 2 - size
            left, right = (_wrap(draw, t, font, colw) for t in text)
            lines = [(left[i] if i < len(left) else "", right[i] if i < len(right) else "")
                     for i in range(max(len(left), len(right)))]
            widest = max((_text_w(draw, x, font) for ln in lines for x in ln), default=0)
            if widest > colw:
                return None, 10 ** 9
        else:
            lines = _wrap(draw, text, font, width)
            widest = max((_text_w(draw, ln, font) for ln in lines), default=0)
            if widest > width:        # a single word wider than the box
                return None, 10 ** 9
        line_h = int(size * 1.22)
        g = int(gap * scale)
        out.append((lines, font, line_h, color, g))
        total += line_h * len(lines) + g
    return out, total


def fit_blocks(draw, blocks, width, height, max_scale):
    """Largest scale (font size of a rel=1.0 block) at which every block fits."""
    lo, hi, best = 6, max(7, int(max_scale)), None
    while lo <= hi:
        mid = (lo + hi) // 2
        laid, total = _layout(draw, blocks, width, height, mid)
        if laid is not None and total <= height:
            best, lo = laid, mid + 1
        else:
            hi = mid - 1
    if best is None:
        best, _ = _layout(draw, blocks, width, height, 6)
    return best or []


def render_card(item, width, height, settings, stage="show", countdown=None):
    """RGBA card at exactly width x height. stage: show | answer.
    countdown: (seconds_left, total_seconds) draws a timer ring in the
    bottom-right corner of a quiz question."""
    from PIL import Image, ImageDraw
    width, height = max(64, int(width)), max(48, int(height))
    img = Image.new("RGBA", (width, height), (0, 0, 0, 0))
    if item is None:
        return img
    draw = ImageDraw.Draw(img)
    short = min(width, height)
    pad = max(8, int(short * 0.07))
    radius = max(6, int(short * 0.08))
    alpha = int(255 * settings.get("opacity", 78) / 100)
    draw.rounded_rectangle([0, 0, width - 1, height - 1], radius=radius, fill=(8, 18, 32, alpha))
    is_quiz = item["kind"] == "quiz"
    accent_key = ("answer" if stage == "answer" else "quiz") if is_quiz else item["category"]
    accent = ACCENTS.get(accent_key, (230, 230, 230))
    bar = max(4, int(short * 0.025))
    draw.rounded_rectangle([0, 0, bar * 2, height - 1], radius=radius, fill=accent + (255,))
    draw.rectangle([bar, 0, bar * 2, height - 1], fill=(8, 18, 32, alpha))

    lake = settings.get("title") or settings.get("lake_name") or "The Lake"
    white, soft, muted = (255, 255, 255), (220, 228, 238), (160, 172, 188)
    if is_quiz and stage == "answer":
        header = f"{lake.upper()}  ·  ANSWER"
    elif is_quiz:
        header = f"{lake.upper()}  ·  TRIVIA"
    else:
        header = f"{lake.upper()}  ·  {CATEGORIES.get(item['category'], 'Did You Know').upper()}"

    blocks = [(header, 0.62, True, accent, 0.45)]
    if is_quiz and stage != "answer":
        blocks.append((item["question"], 1.0, True, white, 0.45))
        labels = [f"{'ABCD'[i]}.  {c}" for i, c in enumerate(item["choices"])]
        if width > height * 2.2 and len(labels) == 4:
            # wide box: two choices per row reads better and fits bigger text
            labels = [(labels[0], labels[1]), (labels[2], labels[3])]
        for text in labels:
            blocks.append((text, 0.86, False, soft, 0.12))
    elif is_quiz:
        right = item["choices"][item["answer"]]
        blocks.append((item["question"], 0.7, False, muted, 0.35))
        blocks.append((f"{'ABCD'[item['answer']]}.  {right}", 1.05, True, ACCENTS["answer"], 0.35))
        if item.get("explanation"):
            blocks.append((item["explanation"], 0.82, False, soft, 0.1))
    else:
        if item.get("headline"):
            blocks.append((item["headline"], 1.0, True, white, 0.3))
        blocks.append((item["text"], 0.86, False, soft, 0.1))

    footer = ""
    if is_quiz and stage != "answer":
        footer = ("Answer in chat: A, B, C or D" if len(item["choices"]) == 4 else
                  "Answer in chat with the letter") if settings.get("_chat_live") else "Answer coming up…"
    elif settings.get("show_sources", True) and item.get("source"):
        footer = f"Source: {item['source']}"

    inner_x = bar * 2 + pad
    inner_w = width - inner_x - pad
    footer_h = 0
    if footer:
        fsize = max(9, int(short * 0.065))
        ffont = _font(fsize, False)
        footer_h = int(fsize * 1.5)
    avail_h = height - pad * 2 - footer_h
    max_scale = short * 0.13 + 4
    laid = fit_blocks(draw, blocks, inner_w, avail_h, max_scale)
    y = pad
    for lines, font, line_h, color, gap in laid:
        for ln in lines:
            if isinstance(ln, tuple):
                draw.text((inner_x, y), ln[0], font=font, fill=color + (255,))
                draw.text((inner_x + inner_w // 2, y), ln[1], font=font, fill=color + (255,))
            else:
                draw.text((inner_x, y), ln, font=font, fill=color + (255,))
            y += line_h
        y += gap
    content_bottom = y
    timed = bool(countdown and is_quiz and stage != "answer" and footer_h)
    x1, y1 = width - pad, height - int(pad * 0.6)
    # timer ring: as big as the free space under the choices allows
    d = int(max(18, footer_h * 1.3, min(short * 0.24, y1 - content_bottom)))
    if footer:
        fy = height - pad - footer_h + int(footer_h * 0.2)
        text = footer
        room = inner_w - (d + pad // 2 if timed else 0)
        while _text_w(draw, text, ffont) > room and len(text) > 4:
            text = text[:-2] + "…" if not text.endswith("…") else text[:-2] + "…"
        draw.text((inner_x, fy), text, font=ffont, fill=muted + (255,))
    if timed:
        left, total = max(0, int(countdown[0])), max(1, int(countdown[1]))
        box = [x1 - d, y1 - d, x1, y1]
        ring = max(2, d // 9)
        urgent = left <= 5
        color = (255, 110, 90) if urgent else accent
        draw.ellipse(box, outline=(255, 255, 255, 60), width=ring)
        if left:
            draw.arc(box, start=-90, end=-90 + 360 * min(1.0, left / total), fill=color + (255,), width=ring)
        label = str(left)
        nfont = _font(max(8, int(d * (0.5 if len(label) < 3 else 0.36))), True)
        draw.text((x1 - d / 2, y1 - d / 2), label, font=nfont, fill=(255, 255, 255, 255), anchor="mm")
    return img


def sample_item():
    """A real library item if there is one, else a placeholder."""
    bank = load_bank()
    facts = [it for it in bank["items"] if it["kind"] == "fact"]
    if facts:
        return max(facts, key=lambda it: len(it["text"]))
    return {"kind": "fact", "category": "history", "headline": "Your facts appear here",
            "text": "Drag this box anywhere and resize it. The card is redrawn at the exact size "
                    "you choose, so the text stays sharp and re-flows to fit.",
            "source": "example.org"}


def write_png(img, path=OUTPUT_PNG):
    directory = os.path.dirname(path) or "."
    fd, tmp = tempfile.mkstemp(prefix=".facts.", suffix=".png", dir=directory)
    os.close(fd)
    try:
        img.save(tmp, "PNG")
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def box_size():
    try:
        import overlay_layout
        box = overlay_layout.load()["facts"]
        return box["w"], box["h"]
    except Exception:
        return 1100, 420


def write_playlist():
    # Re-read every second so the quiz countdown ticks on stream
    with open(PLAYLIST + ".tmp", "w") as f:
        f.write(f"file '{OUTPUT_PNG}'\nduration 1\nfile '{OUTPUT_PNG}'\n")
    os.replace(PLAYLIST + ".tmp", PLAYLIST)


def init():
    from PIL import Image
    w, h = box_size()
    write_png(Image.new("RGBA", (w, h), (0, 0, 0, 0)))
    write_playlist()


# ==============================================================================
#  Status + daemon
# ==============================================================================

_status_lock = threading.Lock()


def set_status(**kw):
    with _status_lock:
        st = _read_json(STATUS_FILE, {})
        if not isinstance(st, dict):
            st = {}
        st.update(kw)
        st["updated"] = int(time.time())
        try:
            _write_json(STATUS_FILE, st)
        except OSError:
            pass


def request_next():
    with open(NEXT_FLAG, "w") as f:
        f.write(str(time.time()))


class Daemon:
    def __init__(self):
        self.last_id = None
        self.refill_thread = None
        self.last_attempt = 0.0
        self.cards_since_board = 0
        self.chat_closes_at = 0.0   # until then the chat is still answering the last quiz
        self.settings_stamp = None
        self.blank_size = None

    def _stamp(self):
        try:
            st = os.stat(SETTINGS_FILE)
            return (st.st_mtime_ns, box_size())
        except OSError:
            return (None, box_size())

    def wait(self, seconds):
        """Sleep, returning early (True) on 'next' or a settings/layout change."""
        end = time.time() + seconds
        start_stamp = self._stamp()
        while time.time() < end:
            time.sleep(min(1, max(0.05, end - time.time())))
            if os.path.exists(NEXT_FLAG):
                try:
                    os.unlink(NEXT_FLAG)
                except OSError:
                    pass
                return True
            if self._stamp() != start_stamp:
                return True
        return False

    def blank(self):
        from PIL import Image
        size = box_size()
        if self.blank_size != size:
            write_png(Image.new("RGBA", size, (0, 0, 0, 0)))
            self.blank_size = size

    def show(self, img):
        write_png(img)
        self.blank_size = None

    def maybe_refill(self, settings, bank):
        if self.refill_thread and self.refill_thread.is_alive():
            return
        if not api_key():
            return
        yes, _ = needs_refill(settings, bank)
        if not yes:
            return
        # A failed attempt (bad key, cap reached, Google down) leaves no batch
        # record, so space attempts out here or it would retry every card.
        if time.time() - self.last_attempt < settings["min_refill_minutes"] * 60:
            return
        # After a batch came back without a web search, don't keep paying for
        # more until the operator fixes the key (Test key clears this).
        failed = _read_json(STATUS_FILE, {}).get("search_failed_at", 0) or 0
        if time.time() - failed < 6 * 3600:
            return
        self.last_attempt = time.time()
        self.refill_thread = threading.Thread(target=generate_batch, args=(settings,), daemon=True)
        self.refill_thread.start()

    def step(self):
        settings = load_settings()
        if not settings["enabled"] or not settings["lake_name"]:
            set_status(state="off", current=None)
            self.blank()
            self.wait(10)
            return
        bank = bank_for_lake(load_bank(), settings)
        self.maybe_refill(settings, bank)
        item = choose_next(bank, settings, last_id=self.last_id)
        if item is not None and item["kind"] == "quiz" and time.time() < self.chat_closes_at:
            # Viewers are still answering the previous quiz (they see it a
            # stream delay late). A second question now would mix the two
            # sets of answers up, so a fact goes in between.
            item = choose_next(bank, dict(settings, quiz_percent=0), last_id=self.last_id)
            if item is not None and item["kind"] == "quiz":      # library has no facts
                self.wait(max(1, min(60, self.chat_closes_at - time.time())))
                return
        if item is None:
            set_status(state="waiting", current=None,
                       note="No facts yet" + ("" if api_key() else " - add a Gemini API key"))
            self.blank()
            self.wait(15)
            return
        w, h = box_size()
        if self.maybe_leaderboard(settings, w, h):
            return
        self.last_id = item["id"]
        set_status(state="showing", current={"id": item["id"], "kind": item["kind"],
                                             "text": item.get("question") or item.get("text")})
        interrupted = False
        if item["kind"] == "quiz":
            chat_id = self.chat_ready(settings)
            shown_at = time.time()
            # Countdown ring: follows the "reveal the answer after" setting and
            # is redrawn every second until the answer shows.
            total = settings["quiz_reveal_seconds"]
            qsettings = dict(settings, _chat_live=bool(chat_id))
            deadline = shown_at + total
            while not interrupted:
                left = deadline - time.time()
                if left <= 0:
                    break
                self.show(render_card(item, w, h, qsettings, "show",
                                      countdown=(int(left + 0.999), total)))
                interrupted = self.wait(min(1, left))
            if not interrupted:
                self.show(render_card(item, w, h, settings, "answer"))
                if chat_id:
                    self.schedule_chat_round(item, chat_id, shown_at, settings)
                interrupted = self.wait(settings["answer_seconds"])
        else:
            self.show(render_card(item, w, h, settings, "show"))
            interrupted = self.wait(settings["show_seconds"])
        mark_shown(item["id"])
        if settings["hide_seconds"] and not interrupted:
            self.blank()
            self.wait(settings["hide_seconds"])

    def chat_ready(self, settings):
        try:
            import chat_game
            chat_id, reason = chat_game.ready(settings)
            set_status(chat_note=reason)
            # say once in the log why quizzes stopped being scored in chat
            # (a used-up quota budget is otherwise silent)
            if reason != getattr(self, "chat_reason", ""):
                if reason and reason != "off":
                    log(f"Chat game paused: {reason}")
                elif not reason and getattr(self, "chat_reason", ""):
                    log("Chat game playing again")
                self.chat_reason = reason
            return chat_id
        except Exception as e:
            set_status(chat_note=f"chat game: {e}")
            return None

    def schedule_chat_round(self, item, chat_id, shown_at, settings):
        """Viewers see every frame a stream delay late. Their answers count
        until the answer card reaches THEM, and the result is posted just
        after that - never before the answer is on their screen. Runs on a
        timer so the cards keep rotating meanwhile."""
        try:
            import chat_game
            delay, _ = chat_game.stream_delay(settings)
        except Exception as e:
            log(f"chat round not scheduled: {e}")
            return
        # LATE_GRACE: viewers further behind than the estimate still count
        closed_at = time.time() + delay + chat_game.LATE_GRACE
        self.chat_closes_at = closed_at + 3
        timer = threading.Timer(closed_at - time.time() + chat_game.POST_MARGIN, self.play_chat_round,
                                args=(item, chat_id, shown_at, closed_at, settings))
        timer.daemon = True
        timer.start()

    def play_chat_round(self, item, chat_id, shown_at, closed_at, settings):
        try:
            import chat_game
            r = chat_game.play_round(item, chat_id, shown_at, closed_at, settings)
            if r["answers"] or r["error"]:
                log(f"Chat round: {r['answers']} answers, {r['correct']} correct"
                    + (", posted" if r["posted"] else "") + (f" ({r['error']})" if r["error"] else ""))
        except Exception as e:
            log(f"chat round failed: {e}")

    def maybe_leaderboard(self, settings, w, h):
        """Show the leaderboard card every leaderboard_every cards."""
        every = settings["leaderboard_every"]
        if not settings["chat_enabled"] or not every:
            return False
        self.cards_since_board += 1
        if self.cards_since_board <= every:
            return False
        self.cards_since_board = 0
        try:
            import chat_game
            rows = chat_game.leaderboard(settings["leaderboard_size"])
            if not rows:
                return False
            set_status(state="showing", current={"id": "", "kind": "leaderboard",
                                                 "text": chat_game.board_title(settings)})
            self.show(chat_game.render_leaderboard(rows, w, h, settings))
            self.wait(settings["leaderboard_seconds"])
            return True
        except Exception as e:
            log(f"leaderboard card failed: {e}")
            return False

    def commands_loop(self):
        """Chat commands (!links) on their own timer, so they work whatever
        the cards are doing - also while the overlay itself is off."""
        while True:
            time.sleep(5)
            try:
                settings = load_settings()
                if settings["links_enabled"]:
                    import chat_game
                    for outcome in chat_game.commands_tick(settings):
                        if outcome == "posted":
                            log("Chat: posted the links line")
            except Exception as e:
                log(f"chat commands: {e}")
                time.sleep(60)

    def run(self):
        log("Overlay daemon started")
        threading.Thread(target=self.commands_loop, daemon=True, name="chat-commands").start()
        try:
            init()
        except Exception as e:
            log(f"init failed: {e}")
        while True:
            try:
                self.step()
            except Exception as e:     # never die - keep the card cycling
                log(f"error: {e}")
                set_status(last_error=f"overlay: {e}")
                time.sleep(10)


# ==============================================================================
#  WebUI view
# ==============================================================================

def _chat_view(settings):
    try:
        import chat_game
        return chat_game.view(settings)
    except Exception as e:
        return {"connected": False, "reason": str(e), "players": [], "player_count": 0,
                "quota_used": 0, "quota_budget": settings["chat_quota_daily"]}


def view():
    settings = load_settings()
    usage = load_usage()
    bank = bank_for_lake(load_bank(), settings)
    status = _read_json(STATUS_FILE, {})
    daily_left, total_left = budget_left(settings, usage)
    p = pricing(settings)
    items = sorted(bank["items"], key=lambda x: -x.get("created", 0))
    days = sorted(usage["days"].items(), reverse=True)[:14]
    return {
        "settings": settings,
        "models": [{"id": k, "label": v["label"], "in": v["in"], "out": v["out"],
                    "search": v["search"], "search_unit": v["search_unit"],
                    "free_search": list(v["free_search"])} for k, v in MODELS.items()],
        "categories": CATEGORIES,
        "key_set": bool(api_key()),
        "pricing": {"in": p["in"], "out": p["out"], "search": p["search"],
                    "search_unit": p["search_unit"], "free_search": list(p["free_search"])},
        "batch_estimate": round(worst_case_cost(settings, 6000) * (2 if settings["verify"] else 1), 4),
        "usage": {
            "today": usage["days"].get(today(), _empty_bucket()),
            "month": usage["months"].get(month(), _empty_bucket()),
            "total": usage["total"], "since": usage["since"],
            "days": [{"day": d, **b} for d, b in days],
        },
        "budget": {"daily_left": daily_left, "total_left": total_left},
        "bank": {
            "count": len(bank["items"]), "fresh": fresh_count(bank),
            "quizzes": sum(1 for it in bank["items"] if it["kind"] == "quiz"),
            "batches_today": batches_today(bank),
            "last_batches": list(reversed(bank.get("batches", [])[-5:])),
            "items": items[:200],
        },
        "status": status if isinstance(status, dict) else {},
        "chat": _chat_view(settings),
        "last_calls": (_read_json(LAST_CALL_FILE, {}) or {}).get("calls", []),
    }


def main(argv):
    cmd = argv[1] if len(argv) > 1 else "run"
    if cmd == "run":
        Daemon().run()
    elif cmd == "init":
        init()
    elif cmd == "generate":
        print(json.dumps(generate_batch(manual=True), indent=2))
    elif cmd == "render" and len(argv) >= 5:
        render_card(sample_item(), int(argv[3]), int(argv[4]), load_settings()).save(argv[2])
    else:
        sys.exit(f"usage: {argv[0]} [run|init|generate|render OUT W H]")


if __name__ == "__main__":
    main(sys.argv)
