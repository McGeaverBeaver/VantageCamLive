#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
The one redaction helper for VantageCamLive.

Everything that can end up in front of a person - container logs, FFmpeg's
stderr, /config/*.log, events.jsonl, supervisor_state.json, API responses and
exception text - goes through redact() before it is written or sent.

Two layers:

  1. Pattern masking, which works even for values the app has never seen
     (an old key in an old log line, a URL typed into an error message):
       rtsp://user:pass@host/path       -> rtsp://***:***@host/path
       rtmps://host/live2/KEY           -> rtmps://host/live2/****
       .../api/webhooks/ID/TOKEN        -> .../api/webhooks/****
       Authorization: Bearer TOKEN      -> Authorization: Bearer ****
       ?refresh_token=X&client_secret=Y -> ?refresh_token=****&client_secret=****
  2. Literal masking of every secret currently in the secrets store, so a
     bare stream key or token in a message is caught too.

Used as a module (redact(), RedactingLogFilter) and as a line filter:

    some_command 2>&1 | python3 -u /redact.py

The filter never exits on bad input (a dead filter would take the pipeline
writing into it down with it) and picks up secrets replaced in the WebUI
without a restart.
"""

import os
import re
import sys
import time
import logging

# Userinfo in any URL: scheme://user:pass@  (greedy to the LAST '@' before the
# path, so a password containing '@' is masked whole).
_USERINFO_RE = re.compile(r"\b([a-zA-Z][a-zA-Z0-9+.-]{1,15}://)[^\s/@'\"<>]*(?:@[^\s/@'\"<>]*)*@")
# RTMP family: keep scheme, host and application, mask the stream name.
_RTMP_KEY_RE = re.compile(r"\b(rtmp[ste]?s?://[^\s/'\"<>]+/[^\s/'\"<>?]+/)([^\s'\"<>|\]]+)", re.I)
# Discord-style webhook tokens.
_WEBHOOK_RE = re.compile(r"(/api/webhooks/)[^\s'\"<>]+", re.I)
_BEARER_RE = re.compile(r"(\b(?:Bearer|Basic)\s+)[A-Za-z0-9._~+/=-]{8,}", re.I)
# key=value pairs in query strings, form bodies, logs and JSON.
_PARAM_RE = re.compile(
    r"""(\b(?:refresh_token|access_token|client_secret|id_token|api_key|apikey|"""
    r"""stream_key|streamkey|password|passwd|token|secret)\b["']?\s*[=:]\s*["']?)"""
    r"""([^\s&"',}<>]{3,})""", re.I)

MASK = "****"
# Literal secrets shorter than this are not masked word-for-word (a 3-char
# password would turn every "abc" in a log into ****). The URL/param patterns
# above still cover them wherever they appear in context.
MIN_LITERAL = 6

_literal_cache = {"loaded_at": 0.0, "stamp": None, "values": ()}
_LITERAL_TTL = 5.0


def _secret_literals():
    """Every current secret value worth masking verbatim, longest first."""
    now = time.monotonic()
    if now - _literal_cache["loaded_at"] < _LITERAL_TTL:
        return _literal_cache["values"]
    _literal_cache["loaded_at"] = now
    try:
        import secrets_store
        stamp = secrets_store.store_stamp()
        if stamp == _literal_cache["stamp"] and _literal_cache["values"]:
            return _literal_cache["values"]
        values = secrets_store.literal_values()
        _literal_cache["stamp"] = stamp
    except Exception:
        values = []
    vals = sorted({v for v in values if v and len(v) >= MIN_LITERAL}, key=len, reverse=True)
    _literal_cache["values"] = tuple(vals)
    return _literal_cache["values"]


def redact(text, literals=None):
    """Return text with every credential masked. Never raises."""
    if text is None:
        return text
    if not isinstance(text, str):
        try:
            text = str(text)
        except Exception:
            return "<unprintable>"
    try:
        for value in (literals if literals is not None else _secret_literals()):
            if value in text:
                text = text.replace(value, MASK)
        text = _USERINFO_RE.sub(r"\1***:***@", text)
        text = _RTMP_KEY_RE.sub(lambda m: m.group(1) + MASK, text)
        text = _WEBHOOK_RE.sub(r"\1" + MASK, text)
        text = _BEARER_RE.sub(r"\1" + MASK, text)
        text = _PARAM_RE.sub(lambda m: m.group(1) + MASK, text)
        return text
    except Exception:
        return "<redaction failed - line suppressed>"


def redact_obj(obj):
    """Redact every string inside a JSON-like structure (API responses)."""
    if isinstance(obj, str):
        return redact(obj)
    if isinstance(obj, dict):
        return {k: redact_obj(v) for k, v in obj.items()}
    if isinstance(obj, (list, tuple)):
        return [redact_obj(v) for v in obj]
    return obj


def mask_rtsp_url(url):
    """rtsp://user:pass@host:port/path -> rtsp://***:***@host:port/path."""
    if not url:
        return ""
    return _USERINFO_RE.sub(r"\1***:***@", url)


def mask_rtmp_url(url):
    """rtmps://host/live2/KEY -> rtmps://host/live2/****."""
    if not url:
        return ""
    masked = _RTMP_KEY_RE.sub(lambda m: m.group(1) + MASK, mask_rtsp_url(url))
    return masked


class RedactingLogFilter(logging.Filter):
    """Attach to logging handlers so file and console logs are scrubbed."""

    def filter(self, record):
        try:
            msg = record.getMessage()
            red = redact(msg)
            if record.exc_info:
                exc = logging.Formatter().formatException(record.exc_info)
                red = red + "\n" + redact(exc)
                record.exc_info = None
                record.exc_text = None
            record.msg = red
            record.args = ()
        except Exception:
            record.msg = "<log line suppressed: redaction failed>"
            record.args = ()
        return True


def install_logging_filter(logger=None):
    """Add the redacting filter to every handler of `logger` (root by default)."""
    target = logger or logging.getLogger()
    for handler in target.handlers:
        if not any(isinstance(f, RedactingLogFilter) for f in handler.filters):
            handler.addFilter(RedactingLogFilter())


def scrub_file(path, max_bytes=50 * 1024 * 1024):
    """Rewrite a text file in place with every credential masked.

    Returns True when the file changed. Used once per boot on the logs and
    state files under /config so secrets leaked by older versions go away.
    """
    try:
        if not os.path.isfile(path) or os.path.getsize(path) > max_bytes:
            return False
        with open(path, "r", encoding="utf-8", errors="surrogateescape") as f:
            original = f.read()
    except OSError:
        return False
    cleaned = "".join(redact(line) for line in original.splitlines(keepends=True))
    if cleaned == original:
        return False
    tmp = path + ".redact.tmp"
    try:
        st = os.stat(path)
        with open(tmp, "w", encoding="utf-8", errors="surrogateescape") as f:
            f.write(cleaned)
        try:
            os.chmod(tmp, st.st_mode & 0o777)
        except OSError:
            pass
        os.replace(tmp, path)
        return True
    except OSError:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        return False


def _filter_stream(inp, out):
    while True:
        try:
            line = inp.readline()
        except Exception:
            continue
        if not line:
            return
        try:
            out.write(redact(line))
            out.flush()
        except BrokenPipeError:
            return
        except Exception:
            pass


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == "scrub":
        changed = [p for p in sys.argv[2:] if scrub_file(p)]
        for p in changed:
            print(f"[Secrets] Removed credentials from {p}")
        sys.exit(0)
    # Line filter. Decode leniently: FFmpeg sometimes prints raw bytes.
    inp = open(sys.stdin.fileno(), "r", encoding="utf-8", errors="replace", closefd=False)
    out = open(sys.stdout.fileno(), "w", encoding="utf-8", errors="replace", closefd=False)
    try:
        _filter_stream(inp, out)
    except KeyboardInterrupt:
        pass
