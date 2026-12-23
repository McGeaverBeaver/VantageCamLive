"""Sunrise broadcast rollover: when it fires, the order of the steps, and what
happens when YouTube fails or the container restarts in the middle."""
import os
import sys
import json
import shutil
import tempfile
import datetime
import importlib
import unittest
from zoneinfo import ZoneInfo

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

TZ = ZoneInfo("America/Toronto")
TITLE = "\U0001F534 LIVE: Lake Simcoe Ice & Weather Cam | Cook\u2019s Bay, Innisfil (24/7)"
ALERT_TITLE = "\U0001F534 LIVE: Lake Simcoe Snow Squall Warning! Cook\u2019s Bay, Innisfil"


def at(text):
    """Epoch seconds of a local Toronto time, '2026-12-23 07:40'."""
    return datetime.datetime.strptime(text, "%Y-%m-%d %H:%M").replace(tzinfo=TZ).timestamp()


class YouTubeError(Exception):
    def __init__(self, message):
        super().__init__(message)
        self.message = message


class FakeYT:
    """A small YouTube: broadcasts with a lifecycle, bound to stream ids."""

    def __init__(self):
        self.b = {}
        self.calls = []
        self.fail = {}            # method name -> number of calls to refuse
        self.seq = 0
        self.kill_new_on_complete = False
        # What the real YouTube did on 2026-12-23: Go Live is refused for a
        # broadcast with auto-start on; "testing" only exists with a monitor
        # stage. refuse_manual: Go Live refused whatever the settings are, the
        # broadcast only starts when its stream key reconnects.
        self.refuse_manual = False

    def add(self, bid, stream, title=TITLE, lifecycle="live", started="2026-12-01T12:00:00Z", **extra):
        self.b[bid] = dict({"id": bid, "title": title, "description": "The lake, live.",
                            "privacy": "public", "lifecycle": lifecycle, "bound_stream_id": stream,
                            "dvr": True, "latency": "normal", "auto_start": True, "auto_stop": False,
                            "thumbnail": "https://i.ytimg.com/vi/x/custom.jpg",
                            "actual_start": started, "watch_url": f"https://www.youtube.com/watch?v={bid}"},
                           **extra)
        return self.b[bid]

    def _call(self, name, *args):
        self.calls.append((name,) + args)
        if self.fail.get(name, 0) > 0:
            self.fail[name] -= 1
            raise YouTubeError(f"YouTube API error 500: backendError in {name}")

    def record(self, bid):
        b = dict(self.b[bid])
        b["state"] = "active" if b["lifecycle"] in ("live", "liveStarting", "testing") else "upcoming"
        return b

    def insert_broadcast(self, title, description="", privacy="public", auto_start=True,
                         auto_stop=True, dvr=None, latency=None):
        self._call("insert", title)
        self.seq += 1
        bid = f"new{self.seq}"
        self.add(bid, None, title=title, lifecycle="created", started=None, description=description,
                 privacy=privacy, auto_start=auto_start, auto_stop=auto_stop, dvr=dvr, latency=latency,
                 thumbnail=None)
        return self.record(bid)

    def bind_broadcast(self, bid, stream_id):
        self._call("bind", bid, stream_id)
        self.b[bid].update(bound_stream_id=stream_id, lifecycle="ready")
        return self.record(bid)

    def copy_thumbnail(self, url, bid):
        self._call("thumbnail", bid)

    def copy_video_details(self, from_id, to_id):
        self._call("details", from_id, to_id)
        return ["category"]

    def transition(self, bid, status):
        self._call("transition", bid, status)
        b = self.b[bid]
        if status == "testing":
            raise YouTubeError("YouTube API error 403: Invalid transition")
        if status == "live":
            if b["lifecycle"] != "live" and (b.get("auto_start") or self.refuse_manual):
                raise YouTubeError("YouTube API error 403: Invalid transition")
            b["lifecycle"] = "live"
        elif status == "complete":
            b["lifecycle"] = "complete"
            if self.kill_new_on_complete:
                for other in self.b.values():
                    if other["id"] != bid and other["lifecycle"] == "live":
                        other["lifecycle"] = "complete"
        return b["lifecycle"]

    def set_auto_start(self, bid, enabled):
        self._call("auto_start", bid, enabled)
        self.b[bid]["auto_start"] = enabled
        return True

    def reconnect(self, stream):
        """The stream key drops and connects again: YouTube starts the
        waiting broadcasts that have auto-start on."""
        for b in self.b.values():
            if b["bound_stream_id"] == stream and b["lifecycle"] == "ready" and b.get("auto_start"):
                b["lifecycle"] = "live"

    def get_broadcast(self, bid):
        self._call("get", bid)
        return self.record(bid) if bid in self.b else None

    def delete_broadcast(self, bid):
        self._call("delete", bid)
        del self.b[bid]

    def set_title(self, bid, title, expect=None):
        self._call("set_title", bid, title)
        current = self.b[bid]["title"]
        if current == title or (expect is not None and current not in expect):
            return {"changed": False, "current": current, "previous": current}
        self.b[bid]["title"] = title
        return {"changed": True, "current": title, "previous": current}

    def names(self):
        return [c[0] for c in self.calls]

    def live(self, stream):
        return [b["id"] for b in self.b.values() if b["bound_stream_id"] == stream and b["lifecycle"] == "live"]


class FakeModule:
    """Stands in for youtube_api: the snapshot is built from the fake YouTube."""

    def __init__(self, yt):
        self.yt = yt
        self.snapshots = 0
        self.invalidated = 0
        self.stream_status = {"S1": "active", "S2": "active"}
        self.available = True

    def client(self):
        return self.yt

    def _secret(self, name):
        return "key"

    def invalidate_snapshot(self):
        self.invalidated += 1

    def snapshot(self, stream_key=None, max_age=None):
        self.snapshots += 1
        if not self.available:
            return {"configured": True, "available": False, "note": "timeout"}

        def on(stream):
            ids = self.yt.live(stream)
            return self.yt.record(ids[0]) if ids else None

        def ingest(stream):
            return {"id": stream, "stream_status": self.stream_status[stream], "health": "good"}

        return {"configured": True, "available": True, "broadcast": on("S1"), "ingest": ingest("S1"),
                "vertical": {"broadcast": on("S2"), "ingest": ingest("S2")}}


class RolloverTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["WEATHER_LAT"], os.environ["WEATHER_LON"] = "44.23", "-79.53"
        os.environ["WEATHER_TIMEZONE"] = "America/Toronto"
        import vertical_stream
        import alert_titles
        import broadcast_rollover
        importlib.reload(vertical_stream)
        self.titles = importlib.reload(alert_titles)
        self.ro = importlib.reload(broadcast_rollover)
        self.yt = FakeYT()
        self.mod = FakeModule(self.yt)
        self.yt.add("old1", "S1")
        self.yt.add("oldv", "S2", title="Vertical cam")
        self.log = []
        self.events = []
        self.vertical(True)

    def tearDown(self):
        shutil.rmtree(self.dir, ignore_errors=True)

    def vertical(self, on):
        with open(os.path.join(self.dir, "vertical_stream.json"), "w") as f:
            json.dump({"enabled": on}, f)

    def tick(self, when):
        now = at(when) if isinstance(when, str) else when
        return self.ro.tick(now, self.mod, self.log.append, lambda m, level="info": self.events.append((level, m)))

    def run_until_idle(self, start, step=5, limit=200):
        now = at(start) if isinstance(start, str) else start
        for _ in range(limit):
            if not self.tick(now):
                return now
            now += step
        self.fail("the rollover never finished")

    def stream(self, name="main"):
        return self.ro.load_state()["streams"][name]

    # ---- sunrise ---------------------------------------------------------------

    def test_sunrise_is_worked_out_locally(self):
        cases = {"2026-12-23": (7, 52), "2026-06-21": (5, 35), "2027-03-14": (7, 34)}   # last: first DST day
        for day, (hour, minute) in cases.items():
            rise = self.ro.sunrise(datetime.date.fromisoformat(day))
            local = datetime.datetime.fromtimestamp(rise, TZ)
            self.assertEqual(local.date().isoformat(), day)
            self.assertLessEqual(abs((local.hour * 60 + local.minute) - (hour * 60 + minute)), 3, day)

    def test_no_weather_location_falls_back_to_cooks_bay(self):
        del os.environ["WEATHER_LAT"]
        lat, lon, tz, source = self.ro.location()
        self.assertEqual((lat, lon, tz), (44.23, -79.53, "America/Toronto"))
        self.assertIn("Cook", source)

    def test_polar_night_has_no_sunrise(self):
        self.assertIsNone(self.ro.sunrise(datetime.date(2026, 12, 23), 78.2, 15.6, ZoneInfo("Arctic/Longyearbyen")))

    # ---- settings ----------------------------------------------------------------

    def test_everything_is_off_by_default(self):
        s = self.ro.load_settings()
        self.assertEqual(s, {"main_enabled": False, "vertical_enabled": False, "minutes_before": 5,
                             "main_last": False, "on_alert": False})
        self.assertFalse(self.tick("2026-12-23 07:48"))
        self.assertEqual(self.yt.calls, [])
        self.assertEqual(self.mod.snapshots, 0)

    def test_settings_are_cleaned(self):
        s = self.ro.save_settings({"main_enabled": "yes", "vertical_enabled": True, "minutes_before": 500})
        self.assertEqual(s, {"main_enabled": False, "vertical_enabled": True, "minutes_before": 120,
                             "main_last": False, "on_alert": False})
        self.assertEqual(self.ro.save_settings({"minutes_before": -3})["minutes_before"], 0)
        self.assertEqual(self.ro.save_settings({"minutes_before": "abc"})["minutes_before"], 5)

    # ---- the rollover itself ---------------------------------------------------

    def test_nothing_before_the_time_and_no_api_calls(self):
        self.ro.save_settings({"main_enabled": True})
        self.assertFalse(self.tick("2026-12-23 07:40"))       # sunrise 07:52, rollover 07:47
        self.assertEqual(self.mod.snapshots, 0)
        self.assertEqual(self.yt.calls, [])

    def test_main_rolls_over_new_first_then_old(self):
        self.ro.save_settings({"main_enabled": True})
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.live("S1"), ["new1"])
        self.assertEqual(self.yt.b["old1"]["lifecycle"], "complete")
        self.assertEqual(self.yt.live("S2"), ["oldv"])        # the vertical stream is not touched
        names = self.yt.names()
        order = [names.index("insert"), names.index("bind"), names.index("thumbnail"),
                 self.yt.calls.index(("transition", "new1", "live")),
                 self.yt.calls.index(("transition", "old1", "complete"))]
        self.assertEqual(order, sorted(order))
        new = self.yt.b["new1"]
        self.assertEqual((new["title"], new["privacy"], new["dvr"], new["latency"], new["auto_stop"]),
                         (TITLE, "public", True, "normal", False))
        st = self.stream()
        self.assertEqual((st["last_date"], st["last_status"], st["last_new"], st["job"]),
                         ("2026-12-23", "ok", "new1", None))
        self.assertGreaterEqual(self.mod.invalidated, 1)
        self.assertFalse(self.ro.hold_active(at("2026-12-23 07:50")))
        self.assertEqual(self.events[-1][0], "success")

    def test_only_once_a_day_even_after_a_restart(self):
        self.ro.save_settings({"main_enabled": True})
        end = self.run_until_idle("2026-12-23 07:48")
        calls = len(self.yt.calls)
        self.ro = importlib.reload(self.ro)                    # a container restart
        for minutes in (1, 5, 20, 120, 600):
            self.assertFalse(self.tick(end + minutes * 60))
        self.assertEqual(len(self.yt.calls), calls)
        # and again the next morning (the new broadcast is a day old by then)
        self.yt.b["new1"]["actual_start"] = "2026-12-23T12:48:00Z"
        self.run_until_idle("2026-12-24 07:49")
        self.assertEqual(self.yt.live("S1"), ["new2"])

    def test_both_streams_roll_over_vertical_first_and_main_last(self):
        self.ro.save_settings({"main_enabled": True, "vertical_enabled": True})
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.live("S2"), ["new1"])
        self.assertEqual(self.yt.live("S1"), ["new2"])            # the main one started last: it is the newest
        self.assertEqual(self.yt.b["new1"]["title"], "Vertical cam")
        done_vertical = self.yt.calls.index(("transition", "oldv", "complete"))
        first_main = next(i for i, c in enumerate(self.yt.calls) if c[0] == "insert" and c[1] == TITLE)
        self.assertLess(done_vertical, first_main)

    def test_main_last_follows_a_vertical_only_rollover(self):
        self.ro.save_settings({"vertical_enabled": True, "main_last": True})
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.live("S2"), ["new1"])
        self.assertEqual(self.yt.live("S1"), ["new2"])
        self.assertEqual(self.stream()["last_status"], "ok")

    def test_without_main_last_a_vertical_rollover_leaves_main_alone(self):
        self.ro.save_settings({"vertical_enabled": True})
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.live("S1"), ["old1"])

    def test_main_follows_a_restarted_vertical_broadcast_but_not_over_and_over(self):
        self.ro.save_settings({"main_last": True})
        now = at("2026-12-23 15:00")
        self.assertTrue(self.ro.main_after_vertical("test", now))
        self.run_until_idle(now)
        self.assertEqual(self.yt.live("S1"), ["new1"])
        self.assertEqual(self.yt.live("S2"), ["oldv"])
        self.assertFalse(self.ro.main_after_vertical("test", now + 600))   # flapping vertical stream
        self.assertTrue(self.ro.main_after_vertical("test", now + 3600))
        self.ro.save_settings({"main_last": False, "on_alert": False})
        self.assertFalse(self.ro.main_after_vertical("test", now + 9000))

    def test_vertical_switched_off_is_skipped_with_the_reason(self):
        self.ro.save_settings({"vertical_enabled": True})
        self.vertical(False)
        self.tick("2026-12-23 07:48")
        self.assertIn("vertical stream is switched off", self.stream("vertical")["waiting"])
        self.tick("2026-12-23 08:20")                          # the window is over
        st = self.stream("vertical")
        self.assertEqual(st["last_status"], "skipped")
        self.assertIn("switched off", st["last_note"])
        self.assertEqual(self.yt.calls, [])
        self.assertTrue(any("switched off" in line for line in self.log))

    def test_stream_not_live_waits_then_rolls_over_inside_the_window(self):
        self.ro.save_settings({"main_enabled": True})
        self.yt.b["old1"]["lifecycle"] = "complete"
        self.tick("2026-12-23 07:48")
        self.assertIn("no broadcast is live", self.stream()["waiting"])
        self.yt.add("back", "S1")
        self.run_until_idle("2026-12-23 07:55")
        self.assertEqual(self.yt.live("S1"), ["new1"])

    def test_waiting_asks_youtube_at_most_once_a_minute(self):
        self.ro.save_settings({"main_enabled": True})
        self.mod.stream_status["S1"] = "inactive"
        start = at("2026-12-23 07:48")
        for i in range(30):                                    # ten minutes of passes
            self.tick(start + i * 20)
        self.assertLessEqual(self.mod.snapshots, 11)
        self.assertIn("not receiving", self.stream()["waiting"])

    def test_fresh_broadcast_is_not_rolled_over(self):
        self.ro.save_settings({"main_enabled": True})
        self.yt.b["old1"]["actual_start"] = "2026-12-23T12:00:00Z"     # 07:00 local
        self.tick("2026-12-23 07:48")
        st = self.stream()
        self.assertEqual(st["last_status"], "skipped")
        self.assertEqual(self.yt.live("S1"), ["old1"])
        self.assertFalse(self.tick("2026-12-23 07:50"))
        self.assertEqual(self.mod.snapshots, 1)

    def test_container_down_through_the_window_does_nothing_late(self):
        self.ro.save_settings({"main_enabled": True})
        self.assertFalse(self.tick("2026-12-23 09:30"))
        self.assertEqual(self.yt.calls, [])
        self.assertEqual(self.stream()["last_status"], "")

    # ---- failures --------------------------------------------------------------

    def test_transient_errors_are_retried_with_a_pause(self):
        self.ro.save_settings({"main_enabled": True})
        self.yt.fail = {"insert": 2, "bind": 1}
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.live("S1"), ["new1"])
        self.assertEqual(self.yt.names().count("insert"), 3)
        self.assertEqual(len([b for b in self.yt.b if b.startswith("new")]), 1)
        self.assertEqual(self.stream()["last_status"], "ok")

    def test_giving_up_leaves_the_old_broadcast_alone_and_removes_the_new_one(self):
        self.ro.save_settings({"main_enabled": True})
        self.yt.fail = {"transition": 99}
        end = self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.live("S1"), ["old1"])
        self.assertNotIn("new1", self.yt.b)
        st = self.stream()
        self.assertEqual(st["last_status"], "failed")
        self.assertIn("left as it is", st["last_note"])
        self.assertLessEqual(self.yt.names().count("transition"), self.ro.MAX_ATTEMPTS)
        self.assertFalse(self.ro.hold_active(end))
        # no second try the same day
        calls = len(self.yt.calls)
        self.assertFalse(self.tick(end + 120))
        self.assertEqual(len(self.yt.calls), calls)

    def test_new_broadcast_is_made_without_auto_start_so_go_live_is_accepted(self):
        # 2026-12-23: with auto-start on, YouTube answered every Go Live with
        # "Invalid transition"
        self.ro.save_settings({"main_enabled": True})
        self.run_until_idle("2026-12-23 07:48")
        self.assertFalse(self.yt.b["new1"]["auto_start"])
        self.assertEqual(self.yt.live("S1"), ["new1"])
        self.assertNotIn(("transition", "new1", "testing"), self.yt.calls)

    def reconnects(self):
        import vertical_stream
        asked = []

        def request(pause=0):
            asked.append(pause)
            self.yt.reconnect("S2")
            return True

        vertical_stream.request_reconnect = request
        return asked

    def test_refused_go_live_on_vertical_reconnects_the_vertical_feed_once(self):
        self.ro.save_settings({"vertical_enabled": True})
        self.yt.refuse_manual = True
        asked = self.reconnects()
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(asked, [self.ro.RECONNECT_PAUSE])
        self.assertIn(("auto_start", "new1", True), self.yt.calls)
        self.assertEqual(self.yt.live("S2"), ["new1"])
        self.assertEqual(self.yt.live("S1"), ["old1"])
        self.assertEqual(self.stream("vertical")["last_status"], "ok")
        self.assertEqual(self.yt.names().count("transition"), 2)      # one refused Go Live, one "complete"

    def test_refused_go_live_on_main_never_reconnects_and_leaves_it_alone(self):
        self.ro.save_settings({"main_enabled": True})
        self.yt.refuse_manual = True
        asked = self.reconnects()
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(asked, [])
        self.assertEqual(self.yt.live("S1"), ["old1"])
        self.assertNotIn("new1", self.yt.b)
        self.assertEqual(self.stream()["last_status"], "failed")

    def test_reconnect_that_does_not_help_gives_up_and_removes_the_new_broadcast(self):
        self.ro.save_settings({"vertical_enabled": True})
        self.yt.refuse_manual = True
        import vertical_stream
        asked = []
        vertical_stream.request_reconnect = lambda pause=0: asked.append(pause) or True
        self.run_until_idle("2026-12-23 07:48", limit=400)
        self.assertEqual(len(asked), 1)
        self.assertEqual(self.yt.live("S2"), ["oldv"])
        self.assertNotIn("new1", self.yt.b)
        self.assertEqual(self.stream("vertical")["last_status"], "failed")

    def test_broadcast_youtube_already_started_is_not_asked_again(self):
        self.ro.save_settings({"main_enabled": True})
        real = self.yt.bind_broadcast

        def bind(bid, stream_id):
            real(bid, stream_id)
            self.yt.b[bid]["lifecycle"] = "liveStarting"
            return self.yt.record(bid)

        self.yt.bind_broadcast = bind
        now = at("2026-12-23 07:48")
        for _ in range(6):
            self.tick(now)
            now += 5
        self.assertNotIn(("transition", "new1", "live"), self.yt.calls)
        self.yt.b["new1"]["lifecycle"] = "live"
        self.run_until_idle(now)
        self.assertEqual(self.yt.live("S1"), ["new1"])

    def test_restart_in_the_middle_resumes_without_a_second_broadcast(self):
        self.ro.save_settings({"main_enabled": True})
        now = at("2026-12-23 07:48")
        self.tick(now)            # preflight, job created
        self.tick(now + 5)        # insert
        self.assertEqual(self.stream()["job"]["step"], "bind")
        self.ro = importlib.reload(self.ro)
        self.run_until_idle(now + 60)
        self.assertEqual(self.yt.names().count("insert"), 1)
        self.assertEqual(self.yt.live("S1"), ["new1"])

    def test_restart_after_the_new_one_is_live_still_ends_the_old_one(self):
        self.ro.save_settings({"main_enabled": True})
        now = at("2026-12-23 07:48")
        while self.stream()["job"] is None or self.stream()["job"]["step"] != "finish":
            self.tick(now)
            now += 5
        self.assertEqual(sorted(self.yt.live("S1")), ["new1", "old1"])
        self.ro = importlib.reload(self.ro)
        self.run_until_idle(now + 3600)                        # back an hour later
        self.assertEqual(self.yt.live("S1"), ["new1"])

    def test_new_broadcast_dying_at_the_handover_is_reported_and_releases_the_watchdog(self):
        self.ro.save_settings({"main_enabled": True})
        self.yt.kill_new_on_complete = True
        end = self.run_until_idle("2026-12-23 07:48")
        st = self.stream()
        self.assertEqual(st["last_status"], "failed")
        self.assertIn("watchdog", st["last_note"])
        self.assertFalse(self.ro.hold_active(end))
        self.assertEqual(st["last_date"], "2026-12-23")        # no second rollover today

    def test_watchdog_hold_is_set_during_the_handover_and_expires(self):
        self.ro.save_settings({"main_enabled": True})
        now = at("2026-12-23 07:48")
        while self.stream()["job"] is None or self.stream()["job"]["step"] != "finish":
            self.tick(now)
            now += 5
        self.assertTrue(self.ro.hold_active(now))
        self.assertFalse(self.ro.hold_active(now + self.ro.HOLD_SECONDS + 10))

    # ---- by hand -----------------------------------------------------------------

    def test_roll_over_now_works_with_the_switches_off(self):
        self.ro.request_now("vertical", at("2026-12-23 15:00"))
        self.run_until_idle("2026-12-23 15:00")
        self.assertEqual(self.yt.live("S2"), ["new1"])
        self.assertEqual(self.yt.live("S1"), ["old1"])
        self.assertEqual(self.stream("vertical")["last_status"], "ok")

    def test_roll_over_now_when_not_live_says_why_and_is_not_repeated(self):
        self.yt.b["old1"]["lifecycle"] = "complete"
        self.ro.request_now("main", at("2026-12-23 15:00"))
        self.assertFalse(self.tick("2026-12-23 15:00"))
        self.assertIn("no broadcast is live", self.stream()["last_note"])
        self.yt.add("back", "S1")
        self.assertFalse(self.tick("2026-12-23 15:01"))
        self.assertEqual(self.yt.live("S1"), ["back"])

    def test_an_old_request_is_ignored(self):
        self.ro.request_now("main", at("2026-12-23 15:00"))
        self.assertFalse(self.tick("2026-12-23 16:00"))
        self.assertEqual(self.yt.calls, [])

    # ---- alert titles ----------------------------------------------------------

    def test_alert_title_moves_to_the_new_broadcast_and_the_old_one_gets_its_normal_title(self):
        self.titles.save_settings({"enabled": True, "default_title": TITLE})
        self.yt.b["old1"]["title"] = ALERT_TITLE
        state = self.titles.new_state()
        state["alert"] = "Snow Squall Warning"
        state["titles"] = {"old1": {"set": ALERT_TITLE, "original": TITLE, "role": "primary"}}
        self.titles.save_state(state)
        self.ro.save_settings({"main_enabled": True})
        self.run_until_idle("2026-12-23 07:48")
        self.assertEqual(self.yt.b["new1"]["title"], ALERT_TITLE)
        self.assertEqual(self.yt.b["old1"]["title"], TITLE)
        titles = self.titles.load_state()["titles"]
        self.assertEqual(list(titles), ["new1"])
        self.assertEqual(titles["new1"]["original"], TITLE)

    # ---- a new weather alert -----------------------------------------------------

    def test_new_alert_starts_a_fresh_broadcast_only_when_switched_on(self):
        self.ro.save_settings({"main_enabled": True, "vertical_enabled": True})
        now = at("2026-12-23 14:00")
        self.assertEqual(self.ro.alert_started("Snow Squall Warning", now), [])
        self.ro.save_settings({"main_enabled": True, "vertical_enabled": True, "on_alert": True})
        self.assertEqual(self.ro.alert_started("Snow Squall Warning", now), ["vertical", "main"])
        self.run_until_idle(now)
        self.assertEqual(self.yt.live("S2"), ["new1"])
        self.assertEqual(self.yt.live("S1"), ["new2"])
        self.assertTrue(any("a new weather alert" in line for line in self.log))

    def test_alert_rollover_only_for_streams_that_are_switched_on(self):
        self.ro.save_settings({"vertical_enabled": True, "on_alert": True})
        now = at("2026-12-23 14:00")
        self.assertEqual(self.ro.alert_started("Snow Squall Warning", now), ["vertical"])
        self.run_until_idle(now)
        self.assertEqual(self.yt.live("S1"), ["old1"])

    def test_alerts_close_together_roll_over_once(self):
        self.ro.save_settings({"main_enabled": True, "on_alert": True})
        now = at("2026-12-23 14:00")
        self.ro.alert_started("Snow Squall Warning", now)
        end = self.run_until_idle(now)
        self.assertEqual(self.ro.alert_started("Winter Storm Warning", end + 3600, self.log.append), [])
        self.assertTrue(any("less than 6 hours ago" in line for line in self.log))
        self.assertEqual(self.ro.alert_started("Winter Storm Warning", end + self.ro.ALERT_MIN_GAP + 1), ["main"])

    def test_alert_right_after_a_fresh_broadcast_does_not_roll_over_or_use_up_the_day(self):
        self.ro.save_settings({"main_enabled": True, "on_alert": True})
        now = at("2026-12-23 03:00")
        self.yt.b["old1"]["actual_start"] = "2026-12-23T07:30:00Z"      # 2:30 AM local
        self.ro.alert_started("Snow Squall Warning", now)
        self.run_until_idle(now)
        self.assertEqual(self.yt.live("S1"), ["old1"])
        self.assertEqual(self.stream()["closed_date"], "")

    def test_alert_titles_ask_once_per_alert_and_not_when_it_ends(self):
        asked = []
        self.ro.alert_started = lambda name, now=None, log=None: asked.append(name)
        state = self.titles.new_state()
        self.titles._roll_over_for_new_alert(state, 100)                # no alert
        state["alert"] = "Snow Squall Warning"
        self.titles._roll_over_for_new_alert(state, 100)                # title not on a broadcast yet
        state["titles"] = {"old1": {"set": ALERT_TITLE, "original": TITLE, "role": "primary"}}
        self.titles._roll_over_for_new_alert(state, 100)
        self.titles.save_state(state)                                   # seen 2026-12-23: forgotten on reload,
        state = self.titles.load_state()                                # so it asked again every 30 seconds
        self.titles._roll_over_for_new_alert(state, 200)
        self.assertEqual(asked, ["Snow Squall Warning"])
        state["alert"], state["titles"] = "", {}                        # alert over: title back, no restart
        self.titles._roll_over_for_new_alert(state, 300)
        self.assertEqual(asked, ["Snow Squall Warning"])
        state["alert"] = "Snow Squall Warning"
        state["titles"] = {"old1": {"set": ALERT_TITLE, "original": TITLE, "role": "primary"}}
        self.titles._roll_over_for_new_alert(state, 400)
        self.assertEqual(len(asked), 2)

    # ---- view ------------------------------------------------------------------

    def test_view_shows_local_times(self):
        self.ro.save_settings({"main_enabled": True, "minutes_before": 10})
        v = self.ro.view(at("2026-12-23 06:00"))
        self.assertEqual(v["sunrise_text"][:16], "Wed Dec 23, 7:52"[:16])
        self.assertTrue(v["streams"]["main"]["next_text"].startswith("Wed Dec 23, 7:4"))
        self.assertEqual(v["streams"]["vertical"]["next_text"], "")
        self.assertEqual(v["location"]["timezone"], "America/Toronto")
        self.run_until_idle("2026-12-23 07:45")
        v = self.ro.view(at("2026-12-23 07:50"))
        self.assertTrue(v["streams"]["main"]["next_text"].startswith("Thu Dec 24, 7:4"))
        self.assertTrue(v["streams"]["main"]["last_text"].startswith("Wed Dec 23, 7:4"))


class VideoDetailsTest(unittest.TestCase):
    """youtube_api.copy_video_details / delete_broadcast against a fake wire."""

    def setUp(self):
        import youtube_api
        self.Y = importlib.reload(youtube_api)
        self.videos = {
            "old": {"id": "old", "snippet": {"title": "Old", "description": "d", "categoryId": "19", "tags": ["lake"]},
                    "status": {"privacyStatus": "public", "embeddable": True, "selfDeclaredMadeForKids": False}},
            "new": {"id": "new", "snippet": {"title": "New title", "description": "new d", "categoryId": "22"},
                    "status": {"privacyStatus": "unlisted", "embeddable": True, "selfDeclaredMadeForKids": False}},
        }
        self.sent = []
        test = self

        class Fake(self.Y.YouTubeClient):
            def _request(self, url, data=None, method="GET", timeout=10):
                test.sent.append((method, url, json.loads(data) if data else None))
                if method == "GET":
                    return {"items": list(test.videos.values())}
                return {}
        self.yt = Fake("id", "secret", "token")

    def test_copies_category_and_tags_but_keeps_title_and_visibility(self):
        self.assertEqual(self.yt.copy_video_details("old", "new"), ["category", "tags"])
        method, url, body = self.sent[-1]
        self.assertEqual(method, "PUT")
        self.assertIn("part=snippet", url)
        self.assertNotIn("status", url)
        self.assertEqual(body, {"id": "new", "snippet": {"title": "New title", "description": "new d",
                                                         "categoryId": "19", "tags": ["lake"]}})

    def test_status_change_keeps_the_new_visibility(self):
        self.videos["old"]["status"]["embeddable"] = False
        self.videos["new"]["snippet"].update(categoryId="19", tags=["lake"])
        self.assertEqual(self.yt.copy_video_details("old", "new"), ["embedding"])
        body = self.sent[-1][2]
        self.assertEqual(body["status"], {"privacyStatus": "unlisted", "embeddable": False,
                                          "selfDeclaredMadeForKids": False})
        self.assertNotIn("snippet", body)

    def test_nothing_different_means_no_write(self):
        self.videos["new"]["snippet"].update(categoryId="19", tags=["lake"])
        self.assertEqual(self.yt.copy_video_details("old", "new"), [])
        self.assertEqual([m for m, _u, _b in self.sent], ["GET"])

    def test_delete_uses_the_delete_method(self):
        self.yt.delete_broadcast("new")
        method, url, _ = self.sent[-1]
        self.assertEqual(method, "DELETE")
        self.assertIn("liveBroadcasts?id=new", url)


if __name__ == "__main__":
    unittest.main()
