"""Weather-alert titles: which alert is named, when YouTube is called, and the
edge cases (restart, overlap, feed failure, a title edited by hand)."""
import os
import sys
import json
import shutil
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

DEFAULT = "\U0001F534 LIVE: Lake Simcoe Ice & Weather Cam | Cook\u2019s Bay, Innisfil (24/7)"
TEMPLATE = "\U0001F534 LIVE: Lake Simcoe {alert}! {emoji} Cook\u2019s Bay, Innisfil \U0001F1E8\U0001F1E6"
SQUALL = "\U0001F534 LIVE: Lake Simcoe Snow Squall Warning! \U0001F328\uFE0F Cook\u2019s Bay, Innisfil \U0001F1E8\U0001F1E6"
WIND = "\U0001F534 LIVE: Lake Simcoe Wind Warning! \U0001F4A8 Cook\u2019s Bay, Innisfil \U0001F1E8\U0001F1E6"


def alert(name, kind="WARNING", color="orange"):
    return {"name": name, "area": "Innisfil", "type": kind, "severity": "moderate", "color": color}


class FakeYouTube:
    """Remembers titles like YouTube does and counts the calls."""

    def __init__(self, titles):
        self.titles = dict(titles)
        self.calls = 0
        self.fail = False

    def set_title(self, bid, title, expect=None):
        self.calls += 1
        if self.fail:
            raise RuntimeError("quotaExceeded")
        if bid not in self.titles:
            return {"changed": False, "current": None, "previous": None}
        current = self.titles[bid]
        if current == title or (expect is not None and current not in expect):
            return {"changed": False, "current": current, "previous": current}
        self.titles[bid] = title
        return {"changed": True, "current": title, "previous": current}


class AlertTitlesTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["WEATHER_LOCATION"] = "Innisfil"
        import alert_titles
        self.A = importlib.reload(alert_titles)
        self.settings = self.A.sanitize({"enabled": True, "default_title": DEFAULT, "template": TEMPLATE})
        self.state = self.A.new_state()
        self.yt = FakeYouTube({"main": DEFAULT})
        self.now = 1_000_000
        self.targets = [("primary", "main")]

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def step(self, reading, minutes=15):
        """One check `minutes` later; returns how many YouTube calls it made."""
        self.now += minutes * 60
        before = self.yt.calls
        actions, self.state = self.A.decide(self.settings, self.state, reading, self.targets, self.now)
        if actions:
            self.state = self.A.apply(actions, self.state, self.yt, self.now)
        return self.yt.calls - before

    def ok(self, *alerts):
        return ("ok", list(alerts), self.now + 1)   # a new check each time

    # ---- naming ------------------------------------------------------------

    def test_names_and_emoji(self):
        A = self.A
        self.assertEqual(A.clean_name("SNOW SQUALL WARNING"), "Snow Squall Warning")
        self.assertEqual(A.clean_name("Yellow Warning - Snowfall"), "Snowfall Warning")
        self.assertEqual(A.clean_name("special weather statement in effect"), "Special Weather Statement")
        self.assertEqual(A.alert_title(TEMPLATE, "Snow Squall Warning"), SQUALL)
        self.assertEqual(A.alert_title(TEMPLATE, "Wind Warning"), WIND)
        self.assertIn("\u26A0", A.alert_title(TEMPLATE, "Special Weather Statement"))

    def test_title_never_over_the_limit_and_keeps_its_ending(self):
        title = self.A.alert_title(TEMPLATE, "Severe Thunderstorm And Extreme Rainfall And Flooding Warning Extended")
        self.assertLessEqual(len(title), 100)
        self.assertTrue(title.endswith("\U0001F1E8\U0001F1E6"))
        self.assertNotIn("<", self.A.alert_title("{alert} <b>", "Wind Warning"))

    def test_default_template_uses_the_location(self):
        self.assertEqual(self.A.alert_title(self.A.DEFAULT_TEMPLATE, "Wind Warning"),
                         "\U0001F534 LIVE: Wind Warning! \U0001F4A8 Innisfil")
        self.assertEqual(self.A.sanitize({"template": "no placeholder"})["template"], self.A.DEFAULT_TEMPLATE)

    def test_most_severe_alert_is_named(self):
        pick = self.A.pick_alert
        kinds = self.settings["kinds"]
        alerts = [alert("Special Weather Statement", "STATEMENT", "grey"), alert("Wind Warning", "WARNING", "yellow"),
                  alert("Snow Squall Warning", "WARNING", "orange"), alert("Winter Storm Watch", "WATCH", "red")]
        self.assertEqual(pick(alerts, kinds)["name"], "Snow Squall Warning")
        self.assertEqual(pick(alerts, {**kinds, "warning": False})["name"], "Winter Storm Watch")
        self.assertIsNone(pick([alert("Snow Squall Warning Ended", "ENDED")], kinds))
        self.assertIsNone(pick([], kinds))

    # ---- when YouTube is called ---------------------------------------------

    def test_alert_sets_title_once_and_clear_puts_it_back(self):
        self.assertEqual(self.step(self.ok()), 0)                        # quiet day: no call
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 1)
        self.assertEqual(self.yt.titles["main"], SQUALL)
        for _ in range(5):                                               # alert still on: no calls
            self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 0)
        self.assertEqual(self.step(self.ok()), 0)                        # first clear check: wait
        self.assertEqual(self.yt.titles["main"], SQUALL)
        self.assertEqual(self.step(self.ok()), 1)                        # second: back to normal
        self.assertEqual(self.yt.titles["main"], DEFAULT)
        self.assertEqual(self.state["titles"], {})
        self.assertEqual(self.state["alert"], "")
        self.assertEqual(self.step(self.ok()), 0)

    def test_same_check_seen_twice_does_not_count_as_two(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        reading = ("ok", [], 555)
        self.step(reading)
        self.assertEqual(self.step(reading), 0)
        self.assertEqual(self.yt.titles["main"], SQUALL)

    def test_feed_failure_keeps_the_alert_title(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        for _ in range(4):
            self.assertEqual(self.step(("unknown", "the weather alert feed could not be read", self.now)), 0)
        self.assertEqual(self.yt.titles["main"], SQUALL)
        self.step(self.ok())
        self.step(("unknown", "feed down", self.now))
        self.assertEqual(self.yt.titles["main"], SQUALL)                 # one clear check is not enough
        self.step(self.ok())
        self.assertEqual(self.yt.titles["main"], DEFAULT)

    def test_alert_returning_resets_the_clear_count(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        self.step(self.ok())
        self.step(self.ok(alert("Snow Squall Warning")))
        self.assertEqual(self.step(self.ok()), 0)
        self.assertEqual(self.yt.titles["main"], SQUALL)

    def test_overlapping_alerts_change_the_title_only_when_the_named_one_changes(self):
        squall, wind = alert("Snow Squall Warning"), alert("Wind Warning", color="yellow")
        self.step(self.ok(wind))
        self.assertEqual(self.yt.titles["main"], WIND)
        self.assertEqual(self.step(self.ok(wind, squall)), 1)            # a more severe one joins
        self.assertEqual(self.yt.titles["main"], SQUALL)
        self.assertEqual(self.step(self.ok(squall, wind)), 0)            # order changes: nothing
        self.assertEqual(self.step(self.ok(wind)), 1)                    # squall ends, wind stays
        self.assertEqual(self.yt.titles["main"], WIND)
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["main"], DEFAULT)                # back to the real default

    def test_changes_are_spaced_out(self):
        squall, wind = alert("Snow Squall Warning"), alert("Wind Warning", color="yellow")
        self.step(self.ok(wind))
        self.assertEqual(self.step(self.ok(wind, squall), minutes=2), 0)  # under 10 minutes: wait
        self.assertEqual(self.yt.titles["main"], WIND)
        self.assertEqual(self.step(self.ok(wind, squall), minutes=9), 1)
        self.assertEqual(self.yt.titles["main"], SQUALL)

    def test_spacing_and_retry_survive_a_reload(self):
        """The loop reloads its state file on every check."""
        squall, wind = alert("Snow Squall Warning"), alert("Wind Warning", color="yellow")
        self.now += 0.5                                                   # real clocks are not whole seconds
        self.step(self.ok(wind))
        self.A.save_state(self.state)
        self.state = self.A.load_state()
        self.assertEqual(self.state["last_write"], int(self.now))
        self.assertEqual(self.step(self.ok(wind, squall), minutes=2), 0)  # still inside the 10 minutes
        self.yt.fail = True
        self.step(self.ok(wind, squall), minutes=10)
        self.A.save_state(self.state)
        self.state = self.A.load_state()
        self.assertGreater(self.state["retry_after"], self.now)
        self.assertEqual(self.step(self.ok(wind, squall), minutes=1), 0)

    def test_restart_during_an_alert_changes_nothing(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        self.A.save_state(self.state)
        self.A = importlib.reload(self.A)                                # the program starts again
        self.state = self.A.load_state()
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 0)
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["main"], DEFAULT)

    def test_title_edited_by_hand_during_an_alert_is_left_alone(self):
        squall, wind = alert("Snow Squall Warning"), alert("Wind Warning", color="yellow")
        self.step(self.ok(wind))
        self.yt.titles["main"] = "Bob's own title"
        self.assertEqual(self.step(self.ok(wind)), 0)
        self.step(self.ok(wind, squall))                                 # would retitle: finds the edit
        self.assertEqual(self.yt.titles["main"], "Bob's own title")
        self.assertEqual(self.step(self.ok(wind, squall)), 0)            # and does not keep trying
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["main"], "Bob's own title")      # not overwritten on clear
        self.assertEqual(self.state["titles"], {})
        self.step(self.ok(alert("Fog Advisory", "ADVISORY", "yellow")))  # the next new alert works again
        self.assertIn("Fog Advisory", self.yt.titles["main"])

    def test_without_a_default_the_previous_title_comes_back(self):
        self.settings = self.A.sanitize({"enabled": True, "template": TEMPLATE})
        self.yt.titles["main"] = "My lake cam"
        self.step(self.ok(alert("Snow Squall Warning")))
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["main"], "My lake cam")

    def test_vertical_only_with_its_own_default(self):
        snap = {"available": True, "broadcast": {"id": "main"}, "vertical": {"broadcast": {"id": "vert"}}}
        self.assertEqual(self.A.targets_from_snapshot(snap, self.settings), [("primary", "main")])
        self.settings = self.A.sanitize({**self.settings, "vertical_default_title": "Lake Simcoe vertical"})
        self.targets = self.A.targets_from_snapshot(snap, self.settings)
        self.assertEqual(self.targets, [("primary", "main"), ("vertical", "vert")])
        self.yt.titles["vert"] = "Lake Simcoe vertical"
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 2)
        self.assertEqual(self.yt.titles["vert"], SQUALL)
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles, {"main": DEFAULT, "vert": "Lake Simcoe vertical"})
        self.assertEqual(self.A.targets_from_snapshot({"available": False}, self.settings), [])

    def test_alert_pattern_typed_as_the_normal_title_is_never_put_on_youtube(self):
        snap = {"available": True, "broadcast": {"id": "main"}, "vertical": {"broadcast": {"id": "vert"}}}
        self.settings = self.A.sanitize({**self.settings, "vertical_default_title": TEMPLATE})
        self.targets = self.A.targets_from_snapshot(snap, self.settings)
        self.yt.titles["vert"] = "Waiting for the freeze"
        self.step(self.ok(alert("Snow Squall Warning")))
        self.assertEqual(self.yt.titles["vert"], SQUALL)
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["vert"], "Waiting for the freeze")

    def test_new_broadcast_during_an_alert_gets_the_alert_title_and_a_normal_start(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        self.A.save_settings(self.settings)
        self.A.save_state(self.state)
        self.assertEqual(self.A.title_for_new_broadcast(SQUALL), DEFAULT)   # the watchdog's template
        self.assertIsNone(self.A.title_for_new_broadcast("Some other title"))
        self.yt.titles["new"] = DEFAULT
        self.targets = [("primary", "new")]
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 1)
        self.assertEqual(self.yt.titles["new"], SQUALL)
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["new"], DEFAULT)
        self.assertEqual(self.state["titles"], {})                          # the ended one is forgotten too

    def test_ended_broadcast_that_refuses_does_not_block_the_live_one(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        self.yt.titles["new"] = DEFAULT
        self.targets = [("primary", "new")]
        self.step(self.ok(alert("Snow Squall Warning")))
        real = self.yt.set_title

        def refuse_old(bid, title, expect=None):
            if bid == "main":
                self.yt.calls += 1
                raise RuntimeError("broadcast has ended")
            return real(bid, title, expect)
        self.yt.set_title = refuse_old
        self.step(self.ok())
        self.step(self.ok())
        self.assertEqual(self.yt.titles["new"], DEFAULT)
        self.assertEqual(self.state["titles"], {})
        self.assertEqual(self.state["error"], "")

    def test_youtube_failure_is_retried_later_not_hammered(self):
        self.yt.fail = True
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 1)
        self.assertTrue(self.state["error"])
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning")), minutes=1), 0)
        self.yt.fail = False
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning")), minutes=6), 1)
        self.assertEqual(self.yt.titles["main"], SQUALL)
        self.assertEqual(self.state["error"], "")

    def test_switching_off_during_an_alert_puts_the_title_back(self):
        self.step(self.ok(alert("Snow Squall Warning")))
        self.settings = self.A.sanitize({**self.settings, "enabled": False})
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 1)
        self.assertEqual(self.yt.titles["main"], DEFAULT)
        self.assertEqual(self.step(self.ok(alert("Snow Squall Warning"))), 0)

    # ---- the alert file -----------------------------------------------------

    def write_alerts(self, **data):
        with open(self.A.ALERTS_FILE, "w") as f:
            json.dump(data, f)

    def test_reading_the_alert_file(self):
        self.assertEqual(self.A.read_alerts(1000)[0], "unknown")          # no file
        self.write_alerts(at=1000, ok=True, alerts=[alert("Wind Warning")])
        kind, alerts, at = self.A.read_alerts(1500)
        self.assertEqual((kind, len(alerts), at), ("ok", 1, 1000))
        self.assertEqual(self.A.read_alerts(1000 + 4 * 3600)[0], "unknown")   # too old
        self.write_alerts(at=1000, ok=False, alerts=[])
        self.assertEqual(self.A.read_alerts(1500)[0], "unknown")              # failed check

    def test_settings_are_cleaned(self):
        s = self.A.save_settings({"enabled": 1, "default_title": "  a <b>  title \n", "min_interval": 5,
                                  "kinds": {"statement": False}})
        self.assertEqual(s["default_title"], "a b title")
        self.assertEqual(s["min_interval"], 60)
        self.assertEqual(s["kinds"], {"warning": True, "watch": True, "advisory": True, "statement": False})
        self.assertEqual(self.A.load_settings(), s)
        self.assertEqual(self.A.view()["example"], "\U0001F534 LIVE: Snow Squall Warning! \U0001F328\uFE0F Innisfil")


class SetTitleTest(unittest.TestCase):
    """youtube_api.set_title: reads first, sends everything in the snippet back."""

    def setUp(self):
        import youtube_api
        self.Y = importlib.reload(youtube_api)
        self.item = {"id": "b1", "snippet": {"title": "Old", "description": "About the lake",
                                             "scheduledStartTime": "2026-10-25T12:00:00Z"}}
        self.puts = []
        test = self

        class Fake(self.Y.YouTubeClient):
            def _request(self, url, data=None, method="GET", timeout=10):
                if method == "PUT":
                    body = json.loads(data)
                    test.puts.append((url, body))
                    return {"snippet": body["snippet"]}
                return {"items": [test.item] if test.item else []}
        self.yt = Fake("id", "secret", "token")

    def test_keeps_description_and_start_time(self):
        r = self.yt.set_title("b1", "New <title>\n here")
        self.assertEqual(r, {"changed": True, "current": "New title here", "previous": "Old"})
        url, body = self.puts[0]
        self.assertIn("part=snippet", url)
        self.assertEqual(body, {"id": "b1", "snippet": {"title": "New title here", "description": "About the lake",
                                                        "scheduledStartTime": "2026-10-25T12:00:00Z"}})

    def test_no_write_when_same_or_edited_or_gone(self):
        self.assertFalse(self.yt.set_title("b1", "Old")["changed"])
        r = self.yt.set_title("b1", "New", expect=["Something else"])
        self.assertEqual((r["changed"], r["current"]), (False, "Old"))
        self.assertTrue(self.yt.set_title("b1", "New", expect=["Old"])["changed"])
        self.item = None
        self.assertIsNone(self.yt.set_title("b1", "New")["current"])
        self.assertEqual(len(self.puts), 1)
        self.assertEqual(len(self.Y.clean_title("x" * 300)), 100)


if __name__ == "__main__":
    unittest.main()
