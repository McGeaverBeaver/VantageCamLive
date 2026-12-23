"""Automatic recovery of the vertical broadcast: when it steps in, what it
does, and that it leaves the main broadcast alone."""
import os
import sys
import json
import shutil
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


class YouTubeError(Exception):
    def __init__(self, message):
        super().__init__(message)
        self.message = message


class FakeYT:
    def __init__(self):
        self.b = {}
        self.calls = []
        self.refuse_live = 0
        self.stuck = False
        self.refuse_manual = False     # Go Live refused: only a reconnect of the key starts it

    def add(self, bid, stream, lifecycle, **extra):
        self.b[bid] = dict({"id": bid, "title": "Vertical cam", "description": "d", "privacy": "unlisted",
                            "lifecycle": lifecycle, "bound_stream_id": stream, "monitor_stream": False,
                            "auto_stop": True, "dvr": False, "latency": "normal", "thumbnail": None}, **extra)

    def get_broadcast(self, bid):
        return dict(self.b[bid]) if bid in self.b else None

    def transition(self, bid, status):
        self.calls.append(("transition", bid, status))
        b = self.b[bid]
        if status == "live":
            if (b["monitor_stream"] and b["lifecycle"] != "testing") or self.refuse_manual:
                raise YouTubeError("YouTube API error 403: Invalid transition")
            if self.refuse_live:
                self.refuse_live -= 1
                raise YouTubeError("YouTube API error 500: backendError")
            if not self.stuck:
                b["lifecycle"] = "live"
        else:
            b["lifecycle"] = status
        return b["lifecycle"]

    def set_auto_start(self, bid, enabled):
        self.calls.append(("auto_start", bid, enabled))
        self.b[bid]["auto_start"] = enabled
        return True

    def reconnect(self):
        for b in self.b.values():
            if b["lifecycle"] in ("ready", "testing") and b.get("auto_start"):
                b["lifecycle"] = "live"
        return True

    def set_auto_stop(self, bid, enabled):
        self.calls.append(("auto_stop", bid, enabled))
        changed = self.b[bid]["auto_stop"] != enabled
        self.b[bid]["auto_stop"] = enabled
        return changed

    def list_broadcasts(self, status, n):
        return [dict(b) for b in self.b.values() if b["lifecycle"] == "complete"] if status == "completed" else []

    def insert_broadcast(self, title, description="", privacy="public", auto_start=True, auto_stop=True,
                         dvr=None, latency=None):
        self.calls.append(("insert", title, privacy, auto_stop))
        self.add("made", None, "created", title=title, privacy=privacy, auto_stop=auto_stop)
        return dict(self.b["made"])

    def bind_broadcast(self, bid, stream_id):
        self.calls.append(("bind", bid, stream_id))
        self.b[bid].update(bound_stream_id=stream_id, lifecycle="ready")
        return dict(self.b[bid])

    def copy_thumbnail(self, url, bid):
        self.calls.append(("thumbnail", bid))


class FakeModule:
    def __init__(self, yt):
        self.yt = yt
        self.vertical_status = "active"
        self.invalidated = 0

    def client(self):
        return self.yt

    def _secret(self, name):
        return "key"

    def invalidate_snapshot(self):
        self.invalidated += 1

    def snapshot(self, stream_key=None, max_age=None):
        def on(stream):
            for b in self.yt.b.values():
                if b["bound_stream_id"] == stream and b["lifecycle"] != "complete":
                    return dict(b, state="active" if b["lifecycle"] in ("live", "liveStarting", "testing") else "upcoming")
            return None
        return {"configured": True, "available": True, "broadcast": on("S1"),
                "ingest": {"id": "S1", "stream_status": "active", "health": "good"},
                "vertical": {"broadcast": on("S2"),
                             "ingest": {"id": "S2", "stream_status": self.vertical_status, "health": "good"}}}


class VerticalRescueTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        import vertical_stream
        import broadcast_rollover
        import vertical_rescue
        importlib.reload(vertical_stream)
        importlib.reload(broadcast_rollover)
        self.R = importlib.reload(vertical_rescue)
        self.yt = FakeYT()
        self.mod = FakeModule(self.yt)
        self.yt.add("main", "S1", "live", title="Main cam", privacy="public")
        self.log, self.events = [], []
        self.state = self.R.new_state()
        self.enable(True)

    def tearDown(self):
        shutil.rmtree(self.dir, ignore_errors=True)

    def enable(self, on, **extra):
        with open(os.path.join(self.dir, "vertical_stream.json"), "w") as f:
            json.dump(dict({"enabled": on}, **extra), f)

    def tick(self, now):
        return self.R.tick(self.state, now, self.mod, self.log.append,
                           lambda m, level="info": self.events.append((level, m)), sleep=lambda s: None)

    def transitions(self):
        return [c for c in self.yt.calls if c[0] == "transition"]

    def test_ready_broadcast_is_taken_live_after_the_wait(self):
        self.yt.add("v1", "S2", "ready")
        self.tick(1000)
        self.tick(1000 + self.R.WAIT_SECONDS - 10)
        self.assertEqual(self.transitions(), [])                 # YouTube gets its chance first
        self.tick(1000 + self.R.WAIT_SECONDS)
        self.assertEqual(self.yt.b["v1"]["lifecycle"], "live")
        self.assertFalse(self.yt.b["v1"]["auto_stop"])           # survives the next short interruption
        self.assertEqual(self.yt.b["main"]["lifecycle"], "live")
        self.assertTrue(all(c[1] != "main" for c in self.yt.calls))
        self.assertEqual(self.events[-1][0], "success")
        self.assertGreaterEqual(self.mod.invalidated, 1)

    def test_preview_stage_is_passed_through(self):
        self.yt.add("v1", "S2", "ready", monitor_stream=True)     # what Studio's own broadcasts have
        self.tick(1000)
        self.tick(1000 + self.R.WAIT_SECONDS)
        self.assertEqual(self.transitions(), [("transition", "v1", "testing"), ("transition", "v1", "live")])
        self.assertEqual(self.yt.b["v1"]["lifecycle"], "live")

    def test_refused_go_live_reconnects_the_vertical_feed_so_youtube_starts_it(self):
        # 2026-12-23: YouTube answered Go Live with "Invalid transition" for a
        # key that was already sending
        self.yt.add("v1", "S2", "ready")
        self.yt.refuse_manual = True
        asked = []
        self.R._reconnect_feed = lambda: asked.append(1) or self.yt.reconnect()
        self.tick(1000)
        self.tick(1000 + self.R.WAIT_SECONDS)
        self.assertEqual(asked, [1])
        self.assertIn(("auto_start", "v1", True), self.yt.calls)
        self.assertEqual(self.yt.b["v1"]["lifecycle"], "live")
        self.assertEqual(self.yt.b["main"]["lifecycle"], "live")
        self.assertTrue(all(c[1] != "main" for c in self.yt.calls))

    def test_no_broadcast_creates_one_like_the_last_vertical_one(self):
        self.yt.add("oldv", "S2", "complete", title="Vertical cam", privacy="unlisted")
        self.tick(1000)
        self.tick(1000 + self.R.WAIT_SECONDS)
        made = self.yt.b["made"]
        self.assertEqual((made["title"], made["privacy"], made["auto_stop"], made["bound_stream_id"], made["lifecycle"]),
                         ("Vertical cam", "public", False, "S2", "live"))   # visibility follows the main one

    def test_visibility_is_kept_when_it_does_not_follow_the_main_stream(self):
        self.enable(True, follow_privacy=False)
        self.yt.add("oldv", "S2", "complete", privacy="unlisted")
        self.tick(1000)
        self.tick(1000 + self.R.WAIT_SECONDS)
        self.assertEqual(self.yt.b["made"]["privacy"], "unlisted")

    def test_nothing_happens_when_live_off_or_not_receiving(self):
        self.yt.add("v1", "S2", "live")
        for now in (1000, 2000, 3000):
            self.tick(now)
        self.yt.b["v1"]["lifecycle"] = "ready"
        self.mod.vertical_status = "inactive"
        for now in (4000, 5000):
            self.tick(now)
        self.mod.vertical_status = "active"
        self.enable(False)
        for now in (6000, 7000):
            self.tick(now)
        self.assertEqual(self.yt.calls, [])

    def test_tries_are_limited_and_spaced(self):
        self.yt.add("v1", "S2", "ready")
        self.yt.stuck = True
        now = 1000
        for _ in range(200):
            self.tick(now)
            now += 30
        lives = [c for c in self.transitions() if c[2] == "live"]
        self.assertEqual(len(lives), self.R.MAX_ATTEMPTS)
        self.assertTrue(any("Start it now" in m for _l, m in self.events))
        self.yt.stuck = False                                    # the button still works afterwards
        ok, message = self.R.rescue_now(self.mod, self.log.append, lambda *a: None, sleep=lambda s: None)
        self.assertTrue(ok, message)
        self.assertEqual(self.yt.b["v1"]["lifecycle"], "live")

    def test_hands_off_during_a_rollover(self):
        import broadcast_rollover
        self.yt.add("v1", "S2", "ready")
        self.tick(1000)
        broadcast_rollover.set_hold(1000 + self.R.WAIT_SECONDS + 200)
        self.tick(1000 + self.R.WAIT_SECONDS)
        self.assertEqual(self.transitions(), [])
        broadcast_rollover.clear_hold()
        self.tick(1000 + self.R.WAIT_SECONDS + 30)
        self.assertEqual(self.yt.b["v1"]["lifecycle"], "live")

    def test_button_says_why_when_there_is_nothing_to_start(self):
        self.mod.vertical_status = "inactive"
        ok, message = self.R.rescue_now(self.mod, self.log.append, lambda *a: None, sleep=lambda s: None)
        self.assertFalse(ok)
        self.assertIn("not receiving", message)
        self.enable(False)
        self.assertEqual(self.R.rescue_now(self.mod)[1], "The vertical stream is switched off.")


class AutoStopTest(unittest.TestCase):
    def test_only_auto_stop_changes(self):
        import youtube_api
        Y = importlib.reload(youtube_api)
        sent = []
        details = {"enableAutoStop": True, "enableAutoStart": True, "enableDvr": False,
                   "monitorStream": {"enableMonitorStream": True}, "boundStreamId": "S2",
                   "boundStreamLastUpdateTimeMs": "x", "latencyPreference": "normal"}

        class Fake(Y.YouTubeClient):
            def _request(self, url, data=None, method="GET", timeout=10):
                if method == "PUT":
                    sent.append((url, json.loads(data)))
                    return {}
                return {"items": [{"id": "v1", "contentDetails": dict(details)}]}
        yt = Fake("id", "secret", "token")
        self.assertTrue(yt.set_auto_stop("v1", False))
        url, body = sent[0]
        self.assertIn("part=contentDetails", url)
        self.assertEqual(body, {"id": "v1", "contentDetails": {
            "enableAutoStop": False, "enableAutoStart": True, "enableDvr": False,
            "monitorStream": {"enableMonitorStream": True}, "latencyPreference": "normal"}})
        details["enableAutoStop"] = False
        self.assertFalse(yt.set_auto_stop("v1", False))
        self.assertEqual(len(sent), 1)


if __name__ == "__main__":
    unittest.main()
