"""RTMP relay: chunk codec (incl. extended timestamps), AMF0, key injection."""
import os
import sys
import struct
import random
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
import rtmp_relay as rr  # noqa: E402


def dest(**kw):
    conf = {"name": "youtube", "listen_port": 19350, "token": "vcl-tok-0", "local_app": "vcl",
            "upstream": {"scheme": "rtmps", "host": "a.rtmps.youtube.com", "port": 443,
                         "app": "live2", "playpath": "real-key-1234"}}
    conf.update(kw)
    return rr.Destination(conf)


def cmd(*values, csid=3, sid=0, ts=0):
    return rr.Message(csid, rr.MSG_AMF0_COMMAND, sid, ts, rr.amf0_encode(list(values)))


class ChunkCodec(unittest.TestCase):
    def roundtrip(self, msgs, chunk=128, split=None):
        wire = b"".join(rr.encode_message(m, chunk) for m in msgs)
        reader = rr.ChunkReader(chunk)
        out = []
        if split:
            for i in range(0, len(wire), split):
                out += reader.feed(wire[i:i + split])
        else:
            out = reader.feed(wire)
        return out

    def test_roundtrip_with_byte_by_byte_feeding(self):
        rnd = random.Random(1)
        msgs = [rr.Message(csid, rr.MSG_VIDEO, 1, ts, bytes(rnd.getrandbits(8) for _ in range(size)))
                for csid, ts, size in [(4, 0, 0), (6, 33, 300), (300, 66, 5000), (70, 99, 128)]]
        out = self.roundtrip(msgs, split=1)
        self.assertEqual([(m.csid, m.timestamp, m.payload) for m in out],
                         [(m.csid, m.timestamp, m.payload) for m in msgs])

    def test_extended_timestamp_after_4h40m(self):
        ts = 0xFFFFFF + 12345     # what a 24/7 stream reaches after 4.66 hours
        msgs = [rr.Message(6, rr.MSG_VIDEO, 1, ts, b"x" * 1000)]
        wire = rr.encode_message(msgs[0], 128)
        # type-3 continuation chunks carry the 4-byte extended timestamp too
        self.assertEqual(wire.count(struct.pack(">I", ts)), (1000 + 127) // 128)
        out = self.roundtrip(msgs, split=7)
        self.assertEqual(out[0].timestamp, ts)
        self.assertEqual(out[0].payload, b"x" * 1000)

    def test_ffmpeg_style_compressed_headers(self):
        # type 0, then type 1 (delta+len), type 2 (delta only), type 3 (repeat delta)
        wire = bytearray()
        wire += bytes([0x06]) + (1000).to_bytes(3, "big") + (4).to_bytes(3, "big") + bytes([9]) + struct.pack("<I", 1) + b"AAAA"
        wire += bytes([0x46]) + (40).to_bytes(3, "big") + (2).to_bytes(3, "big") + bytes([9]) + b"BB"
        wire += bytes([0x86]) + (33).to_bytes(3, "big") + b"CC"
        wire += bytes([0xC6]) + b"DD"
        out = rr.ChunkReader().feed(bytes(wire))
        self.assertEqual([(m.timestamp, m.payload) for m in out],
                         [(1000, b"AAAA"), (1040, b"BB"), (1073, b"CC"), (1106, b"DD")])

    def test_set_chunk_size_applies_to_following_chunks(self):
        scs = rr.Message(2, rr.MSG_SET_CHUNK_SIZE, 0, 0, struct.pack(">I", 4096))
        big = rr.Message(6, rr.MSG_VIDEO, 1, 10, b"y" * 4000)
        wire = rr.encode_message(scs, 128) + rr.encode_message(big, 4096)
        reader = rr.ChunkReader(128)
        out = reader.feed(wire)
        self.assertEqual(len(out), 2)
        self.assertEqual(out[1].payload, b"y" * 4000)
        self.assertEqual(reader.chunk_size, 4096)


class Amf(unittest.TestCase):
    def test_roundtrip(self):
        vals = ["connect", 1.0, {"app": "vcl", "tcUrl": "rtmp://127.0.0.1:19350/vcl",
                                 "fpad": False, "nested": {"a": None}}, None, [1.0, "x"],
                rr.EcmaArray({"duration": 0.0})]
        self.assertEqual(rr.amf0_decode(rr.amf0_encode(vals)), vals)


class Rewriter(unittest.TestCase):
    def test_connect_and_publish_get_real_values(self):
        rw = rr.Rewriter(dest())
        out = rw.process(cmd("connect", 1.0, {"app": "vcl", "tcUrl": "rtmp://127.0.0.1:19350/vcl"}))
        connect = rr.amf0_decode(out.payload)[2]
        self.assertEqual(connect["app"], "live2")
        self.assertEqual(connect["tcUrl"], "rtmps://a.rtmps.youtube.com:443/live2")
        for name in ("releaseStream", "FCPublish"):
            vals = rr.amf0_decode(rw.process(cmd(name, 2.0, None, "vcl-tok-0")).payload)
            self.assertEqual(vals[3], "real-key-1234")
        self.assertFalse(rw.authorized)
        vals = rr.amf0_decode(rw.process(cmd("publish", 5.0, None, "vcl-tok-0", "live", sid=1)).payload)
        self.assertEqual(vals[3:], ["real-key-1234", "live"])
        self.assertTrue(rw.authorized)
        media = rr.Message(4, rr.MSG_AUDIO, 1, 0, b"\xaf\x01")
        self.assertIs(rw.process(media), media)

    def test_wrong_token_or_app_is_refused(self):
        rw = rr.Rewriter(dest())
        with self.assertRaises(rr.ProtocolError):
            rw.process(cmd("connect", 1.0, {"app": "live2"}))
        with self.assertRaises(rr.ProtocolError):
            rw.process(cmd("publish", 5.0, None, "guessed", "live"))
        with self.assertRaises(rr.ProtocolError):
            rw.process(cmd("play", 5.0, None, "vcl-tok-0"))

    def test_media_before_publish_is_refused(self):
        with self.assertRaises(rr.ProtocolError):
            rr.Rewriter(dest()).process(rr.Message(6, rr.MSG_VIDEO, 1, 0, b"\x17"))


if __name__ == "__main__":
    unittest.main()
