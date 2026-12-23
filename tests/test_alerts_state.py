"""weather.py's alert check as other programs read it (alerts_state.json): a
failed check must never look like "no alerts"."""
import os
import sys
import json
import shutil
import asyncio
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

try:
    import PIL       # noqa: F401  (weather.py draws with Pillow)
    import requests  # noqa: F401
    HAVE_DEPS = True
except ImportError:
    HAVE_DEPS = False


class FakeResponse:
    def __init__(self, data, status=200):
        self.data, self.status = data, status

    def raise_for_status(self):
        if self.status >= 400:
            raise RuntimeError(f"HTTP {self.status}")

    def json(self):
        return self.data


@unittest.skipUnless(HAVE_DEPS, "needs Pillow and requests (present in the image)")
class AlertsStateTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        import weather
        self.W = importlib.reload(weather)
        self.W.LOG_FILE = os.path.join(self.dir, "weather_debug.log")

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def saved(self):
        self.assertTrue(self.W.write_alerts_state(now=1234))
        with open(self.W.ALERTS_STATE_FILE) as f:
            return json.load(f)

    def test_nws_alerts_are_saved_with_their_details(self):
        feed = {"features": [{"properties": {"event": "Winter Storm Warning", "severity": "Severe",
                                             "areaDesc": "Erie"}}]}
        self.W.requests.get = lambda *a, **k: FakeResponse(feed)
        self.assertEqual(len(self.W.fetch_nws_alerts()), 1)
        data = self.saved()
        self.assertEqual((data["at"], data["ok"]), (1234, True))
        self.assertEqual(data["alerts"], [{"name": "WINTER STORM WARNING", "area": "Erie", "type": "WARNING",
                                           "severity": "moderate", "color": "orange"}])

    def test_no_alerts_is_ok_and_empty(self):
        self.W.requests.get = lambda *a, **k: FakeResponse({"features": []})
        self.assertEqual(self.W.fetch_nws_alerts(), [])
        self.assertEqual(self.saved(), {"at": 1234, "ok": True, "alerts": []})

    def test_failed_check_is_not_all_clear(self):
        def boom(*a, **k):
            raise OSError("network down")
        self.W.requests.get = boom
        self.assertEqual(self.W.fetch_nws_alerts(), [])
        self.assertFalse(self.saved()["ok"])
        self.W.requests.get = lambda *a, **k: FakeResponse({}, status=503)
        self.assertEqual(self.W.fetch_nws_alerts(), [])
        self.assertFalse(self.saved()["ok"])

    def test_environment_canada(self):
        W = self.W

        class Feed:
            alerts = {"warnings": {"label": "Warnings", "value": [
                          {"title": "Snow Squall Warning", "area": "Innisfil", "alertColourLevel": "orange"}]},
                      "endings": {"value": [{"title": "Wind Warning Ended"}]}}

            def __init__(self, coordinates=None):
                pass

            async def update(self):
                if Feed.alerts is None:
                    raise OSError("feed down")

        W.HAS_EC, W.ECWeather = True, Feed
        self.assertEqual(len(asyncio.run(W.fetch_ec_alerts())), 1)
        data = self.saved()
        self.assertTrue(data["ok"])
        self.assertEqual(data["alerts"][0]["name"], "Snow Squall Warning")
        self.assertEqual(data["alerts"][0]["type"], "WARNING")
        Feed.alerts = {}
        self.assertEqual(asyncio.run(W.fetch_ec_alerts()), [])
        self.assertEqual(self.saved(), {"at": 1234, "ok": True, "alerts": []})
        Feed.alerts = None
        self.assertEqual(asyncio.run(W.fetch_ec_alerts()), [])
        self.assertFalse(self.saved()["ok"])
        W.HAS_EC = False
        W.detect_country = lambda: "CA"
        self.assertEqual(W.fetch_active_alerts(), [])
        self.assertFalse(self.saved()["ok"])


if __name__ == "__main__":
    unittest.main()
