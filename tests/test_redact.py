"""Redaction helper: every masking form the requirements name."""
import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
import redact  # noqa: E402

NO_LITERALS = ()


class RedactPatterns(unittest.TestCase):
    def r(self, text):
        return redact.redact(text, literals=NO_LITERALS)

    def test_rtsp_credentials(self):
        self.assertEqual(self.r("rtsp://user:pass@192.168.4.71:8554/dock"),
                         "rtsp://***:***@192.168.4.71:8554/dock")

    def test_rtsp_password_with_at_sign(self):
        out = self.r("[rtsp @ 0x5] rtsp://admin:p@ss@w0rd@10.0.0.2/stream: 401")
        self.assertNotIn("p@ss", out)
        self.assertIn("rtsp://***:***@10.0.0.2/stream", out)

    def test_rtmps_key(self):
        self.assertEqual(self.r("rtmps://a.rtmps.youtube.com/live2/abcd-efgh-ijkl-mnop"),
                         "rtmps://a.rtmps.youtube.com/live2/****")

    def test_rtmp_with_port_and_tee_spec(self):
        out = self.r("[f=flv:onfail=ignore]rtmp://live-api-s.facebook.com:80/rtmp/FB-123?s_bl=1"
                     "|[f=flv:onfail=ignore]rtmp://live.twitch.tv/app/live_9876")
        self.assertNotIn("FB-123", out)
        self.assertNotIn("live_9876", out)
        self.assertIn("rtmp://live-api-s.facebook.com:80/rtmp/****", out)

    def test_ingest_without_key_untouched(self):
        self.assertEqual(self.r("rtmp://a.rtmp.youtube.com/live2"), "rtmp://a.rtmp.youtube.com/live2")

    def test_webhook_bearer_params(self):
        out = self.r("POST https://discord.com/api/webhooks/123/AbCdEf_tok failed; "
                     "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.x.y; "
                     "body refresh_token=1//0gSecret&client_secret=GOCSPX-zz")
        for leak in ("AbCdEf_tok", "eyJhbGci", "1//0gSecret", "GOCSPX-zz"):
            self.assertNotIn(leak, out)

    def test_json_style_param(self):
        out = self.r('{"refresh_token": "1//secretvalue", "ok": true}')
        self.assertNotIn("secretvalue", out)

    def test_literals(self):
        out = redact.redact("YouTube said: key abcd-efgh-ijkl-mnop is invalid",
                            literals=("abcd-efgh-ijkl-mnop",))
        self.assertEqual(out, "YouTube said: key **** is invalid")

    def test_never_raises_on_odd_input(self):
        self.assertEqual(redact.redact(None), None)
        self.assertIsInstance(redact.redact(b"\xff\xfe"), str)

    def test_redact_obj(self):
        obj = {"a": ["rtsp://u:p@h/x", {"b": "rtmp://h/app/KEY123"}], "n": 3}
        out = redact.redact_obj(obj)
        self.assertEqual(out["a"][0], "rtsp://***:***@h/x")
        self.assertEqual(out["a"][1]["b"], "rtmp://h/app/****")
        self.assertEqual(out["n"], 3)

    def test_scrub_file(self):
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            p = os.path.join(d, "ffmpeg.log")
            with open(p, "w") as f:
                f.write("ok line\nrtsp://cam:hunter22@1.2.3.4/x refused\n")
            os.chmod(p, 0o640)
            self.assertTrue(redact.scrub_file(p))
            with open(p) as f:
                text = f.read()
            self.assertNotIn("hunter22", text)
            self.assertIn("ok line", text)
            self.assertEqual(os.stat(p).st_mode & 0o777, 0o640)
            self.assertFalse(redact.scrub_file(p))


if __name__ == "__main__":
    unittest.main()
