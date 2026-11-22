#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Local RTMP relay that keeps stream keys out of every process's argv.

FFmpeg publishes to a loopback URL that carries no secret:

    rtmp://127.0.0.1:19350/vcl/<per-boot token>

and this relay forwards the session to the real ingest, swapping in the real
application, tcUrl and stream key from its config file (chmod 600, written by
relays.py) while it is in memory. The key never appears on a command line, in
FFmpeg's output or in an error message FFmpeg prints.

Why a relay and not a restream server: everything except the RTMP command
messages is forwarded unchanged and the ingest's replies go straight back to
FFmpeg, so a rejected key, a dropped TLS session or an unreachable ingest
still make FFmpeg fail exactly as before - start.sh's output-side diagnosis,
backoff and the watchdog keep working. A restream server (nginx-rtmp,
MediaMTX + a forwarding child) would accept the publish locally and hide
every upstream failure from the supervisor, and the child it spawns to push
upstream would put the key straight back into argv.

How:
  * Handshake (C0/C1/C2 and S0/S1/S2) is passed through byte for byte.
  * Client -> ingest: the chunk stream is reassembled into messages and
    re-chunked with full headers, so a command can change length without
    desynchronising the header compression FFmpeg uses afterwards. AMF0
    command messages get app / tcUrl / stream name rewritten.
  * Ingest -> client: passed through untouched.
  * Only connections that present this boot's token may publish; the
    listeners bind to 127.0.0.1 only.

One listener per destination (YouTube + each simulcast target). The config is
re-read when it changes, so a key replaced in the WebUI applies on the next
encoder start without restarting the relay.
"""

import os
import sys
import ssl
import json
import time
import struct
import asyncio

import redact

RUNTIME_DIR = os.getenv("VANTAGECAM_RUNTIME_DIR", "/tmp/vantagecam")
CONFIG_PATH = os.getenv("RTMP_RELAY_CONFIG", os.path.join(RUNTIME_DIR, "rtmp_relay.json"))
LISTEN_HOST = "127.0.0.1"
HANDSHAKE_C01 = 1537
HANDSHAKE_C2 = 1536
CONNECT_TIMEOUT = 10

# RTMP message types
MSG_SET_CHUNK_SIZE = 1
MSG_ABORT = 2
MSG_AUDIO = 8
MSG_VIDEO = 9
MSG_AMF3_DATA = 15
MSG_AMF3_COMMAND = 17
MSG_AMF0_DATA = 18
MSG_AMF0_COMMAND = 20
MSG_AGGREGATE = 22

GUARDED_COMMANDS = {"publish", "releaseStream", "FCPublish", "play"}
MEDIA_TYPES = {MSG_AUDIO, MSG_VIDEO, MSG_AMF0_DATA, MSG_AMF3_DATA, MSG_AGGREGATE}


def log(msg):
    print(redact.redact(f"[Relay] {msg}"), flush=True)


class ProtocolError(Exception):
    pass


# ==============================================================================
#  AMF0
# ==============================================================================

class _AmfObjectEnd:
    pass


class EcmaArray(dict):
    pass


class AmfUnsupported(Exception):
    pass


def amf0_decode(buf):
    """Decode every AMF0 value in buf. Raises AmfUnsupported on anything odd."""
    out = []
    pos = 0
    n = len(buf)

    def read_string(p, long=False):
        if long:
            if p + 4 > n:
                raise AmfUnsupported("truncated")
            ln = struct.unpack_from(">I", buf, p)[0]
            p += 4
        else:
            if p + 2 > n:
                raise AmfUnsupported("truncated")
            ln = struct.unpack_from(">H", buf, p)[0]
            p += 2
        if p + ln > n:
            raise AmfUnsupported("truncated")
        return bytes(buf[p:p + ln]).decode("utf-8", "surrogateescape"), p + ln

    def read_value(p):
        if p >= n:
            raise AmfUnsupported("truncated")
        t = buf[p]
        p += 1
        if t == 0x00:
            if p + 8 > n:
                raise AmfUnsupported("truncated")
            return struct.unpack_from(">d", buf, p)[0], p + 8
        if t == 0x01:
            if p + 1 > n:
                raise AmfUnsupported("truncated")
            return bool(buf[p]), p + 1
        if t == 0x02:
            return read_string(p)
        if t == 0x0C:
            return read_string(p, long=True)
        if t in (0x03, 0x08):
            obj = {} if t == 0x03 else EcmaArray()
            if t == 0x08:
                p += 4  # approximate count, re-computed on encode
            while True:
                key, p = read_string(p)
                if key == "" and p < n and buf[p] == 0x09:
                    return obj, p + 1
                val, p = read_value(p)
                obj[key] = val
        if t == 0x05:
            return None, p
        if t == 0x06:
            return _Undefined, p
        if t == 0x0A:
            if p + 4 > n:
                raise AmfUnsupported("truncated")
            cnt = struct.unpack_from(">I", buf, p)[0]
            p += 4
            arr = []
            for _ in range(cnt):
                val, p = read_value(p)
                arr.append(val)
            return arr, p
        raise AmfUnsupported(f"type 0x{t:02x}")

    while pos < n:
        val, pos = read_value(pos)
        out.append(val)
    return out


class _UndefinedType:
    def __repr__(self):
        return "undefined"


_Undefined = _UndefinedType()


def amf0_encode(values):
    out = bytearray()

    def enc_string_body(s):
        b = s.encode("utf-8", "surrogateescape")
        return struct.pack(">H", len(b)) + b

    def enc(v):
        if v is None:
            out.append(0x05)
        elif v is _Undefined:
            out.append(0x06)
        elif isinstance(v, bool):
            out.append(0x01)
            out.append(1 if v else 0)
        elif isinstance(v, (int, float)):
            out.append(0x00)
            out.extend(struct.pack(">d", float(v)))
        elif isinstance(v, str):
            b = v.encode("utf-8", "surrogateescape")
            if len(b) > 0xFFFF:
                out.append(0x0C)
                out.extend(struct.pack(">I", len(b)))
            else:
                out.append(0x02)
                out.extend(struct.pack(">H", len(b)))
            out.extend(b)
        elif isinstance(v, dict):
            if isinstance(v, EcmaArray):
                out.append(0x08)
                out.extend(struct.pack(">I", len(v)))
            else:
                out.append(0x03)
            for k, val in v.items():
                out.extend(enc_string_body(k))
                enc(val)
            out.extend(b"\x00\x00\x09")
        elif isinstance(v, list):
            out.append(0x0A)
            out.extend(struct.pack(">I", len(v)))
            for val in v:
                enc(val)
        else:
            raise AmfUnsupported(type(v).__name__)

    for value in values:
        enc(value)
    return bytes(out)


# ==============================================================================
#  Chunk stream
# ==============================================================================

class Message:
    __slots__ = ("csid", "type", "stream_id", "timestamp", "payload")

    def __init__(self, csid, mtype, stream_id, timestamp, payload):
        self.csid = csid
        self.type = mtype
        self.stream_id = stream_id
        self.timestamp = timestamp
        self.payload = payload


class _ChanState:
    __slots__ = ("ts_field", "timestamp", "size", "type", "stream_id", "buf", "remaining")

    def __init__(self):
        self.ts_field = 0
        self.timestamp = 0
        self.size = 0
        self.type = 0
        self.stream_id = 0
        self.buf = None
        self.remaining = 0


class ChunkReader:
    """Incremental RTMP chunk-stream parser (client -> server direction).

    Mirrors FFmpeg's own reader (libavformat/rtmppkt.c), including the
    extended-timestamp field on type-3 chunks, which a 24/7 stream reaches
    after 4.66 hours.
    """

    def __init__(self, chunk_size=128):
        self.chunk_size = chunk_size
        self.chans = {}
        self.buf = bytearray()

    def feed(self, data):
        self.buf.extend(data)
        out = []
        buf = self.buf
        pos = 0
        n = len(buf)
        while True:
            start = pos
            if pos >= n:
                break
            b0 = buf[pos]
            fmt = b0 >> 6
            csid = b0 & 0x3F
            pos += 1
            if csid == 0:
                if pos + 1 > n:
                    pos = start
                    break
                csid = 64 + buf[pos]
                pos += 1
            elif csid == 1:
                if pos + 2 > n:
                    pos = start
                    break
                csid = 64 + buf[pos] + (buf[pos + 1] << 8)
                pos += 2
            hdr_len = (11, 7, 3, 0)[fmt]
            if pos + hdr_len > n:
                pos = start
                break
            st = self.chans.get(csid)
            if st is None:
                if fmt != 0:
                    raise ProtocolError(f"chunk stream {csid} starts without a full header")
                st = self.chans[csid] = _ChanState()
            size = st.size
            mtype = st.type
            sid = st.stream_id
            ts_field = st.ts_field
            if fmt <= 2:
                ts_field = (buf[pos] << 16) | (buf[pos + 1] << 8) | buf[pos + 2]
            if fmt <= 1:
                size = (buf[pos + 3] << 16) | (buf[pos + 4] << 8) | buf[pos + 5]
                mtype = buf[pos + 6]
            if fmt == 0:
                sid = struct.unpack_from("<I", buf, pos + 7)[0]
            pos += hdr_len
            if ts_field == 0xFFFFFF:
                if pos + 4 > n:
                    pos = start
                    break
                ts_value = struct.unpack_from(">I", buf, pos)[0]
                pos += 4
            else:
                ts_value = ts_field
            continuing = st.buf is not None
            if not continuing:
                need = size
            else:
                need = st.remaining
            take = min(self.chunk_size, need)
            if pos + take > n:
                pos = start
                break
            if not continuing:
                if fmt == 0:
                    st.timestamp = ts_value
                else:
                    st.timestamp = (st.timestamp + ts_value) & 0xFFFFFFFF
                st.ts_field = ts_field
                st.size = size
                st.type = mtype
                st.stream_id = sid
                st.buf = bytearray()
                st.remaining = size
            elif fmt != 3:
                # FFmpeg never sends this; tolerate a header refresh mid-message
                st.ts_field = ts_field
            st.buf.extend(buf[pos:pos + take])
            st.remaining -= take
            pos += take
            if st.remaining <= 0:
                msg = Message(csid, st.type, st.stream_id, st.timestamp, bytes(st.buf))
                st.buf = None
                st.remaining = 0
                out.append(msg)
                if msg.type == MSG_SET_CHUNK_SIZE and len(msg.payload) >= 4:
                    self.chunk_size = max(1, struct.unpack(">I", msg.payload[:4])[0] & 0x7FFFFFFF)
                elif msg.type == MSG_ABORT and len(msg.payload) >= 4:
                    aborted = self.chans.get(struct.unpack(">I", msg.payload[:4])[0])
                    if aborted is not None:
                        aborted.buf = None
                        aborted.remaining = 0
        if pos:
            del buf[:pos]
        return out


def _basic_header(fmt, csid):
    if csid < 64:
        return bytes([(fmt << 6) | csid])
    if csid < 320:
        return bytes([fmt << 6, csid - 64])
    c = csid - 64
    return bytes([(fmt << 6) | 1, c & 0xFF, c >> 8])


def encode_message(msg, chunk_size):
    """Serialise a message with a type-0 header and type-3 continuations."""
    ts = msg.timestamp & 0xFFFFFFFF
    ext = ts >= 0xFFFFFF
    field = 0xFFFFFF if ext else ts
    size = len(msg.payload)
    out = bytearray(_basic_header(0, msg.csid))
    out += bytes([(field >> 16) & 0xFF, (field >> 8) & 0xFF, field & 0xFF,
                  (size >> 16) & 0xFF, (size >> 8) & 0xFF, size & 0xFF, msg.type & 0xFF])
    out += struct.pack("<I", msg.stream_id & 0xFFFFFFFF)
    ext_bytes = struct.pack(">I", ts) if ext else b""
    out += ext_bytes
    cont = _basic_header(3, msg.csid) + ext_bytes
    payload = msg.payload
    off = 0
    first = True
    while first or off < size:
        if not first:
            out += cont
        first = False
        out += payload[off:off + chunk_size]
        off += chunk_size
    return bytes(out)


# ==============================================================================
#  Session
# ==============================================================================

class Destination:
    def __init__(self, conf):
        self.name = conf["name"]
        self.port = int(conf["listen_port"])
        self.token = conf["token"]
        self.local_app = conf.get("local_app", "vcl")
        up = conf["upstream"]
        self.scheme = up["scheme"]
        self.host = up["host"]
        self.up_port = int(up["port"])
        self.app = up["app"]
        self.playpath = up["playpath"]
        self.tls_verify = bool(conf.get("tls_verify", True))

    @property
    def tc_url(self):
        # Same form FFmpeg itself sends (libavformat/rtmpproto.c: port always included)
        return f"{self.scheme}://{self.host}:{self.up_port}/{self.app}"

    @property
    def label(self):
        return f"{self.name} -> {self.scheme}://{self.host}:{self.up_port}/{self.app}"

    def fingerprint(self):
        return (self.port, self.token, self.local_app, self.scheme, self.host,
                self.up_port, self.app, self.playpath, self.tls_verify)


class Rewriter:
    """Rewrites AMF0 commands and enforces the per-boot token."""

    def __init__(self, dest):
        self.dest = dest
        self.authorized = False

    def _swap(self, value):
        if isinstance(value, str) and value == self.dest.token:
            return self.dest.playpath, True
        return value, False

    def process(self, msg):
        """Return the message to forward, or raise ProtocolError."""
        if msg.type in MEDIA_TYPES and not self.authorized:
            raise ProtocolError("media before an authorised publish")
        if msg.type == MSG_AMF3_COMMAND:
            raise ProtocolError("AMF3 commands are not supported")
        if msg.type != MSG_AMF0_COMMAND:
            return msg
        try:
            values = amf0_decode(msg.payload)
        except AmfUnsupported as e:
            raise ProtocolError(f"undecodable command ({e})")
        if not values or not isinstance(values[0], str):
            raise ProtocolError("command without a name")
        name = values[0]
        if name == "connect":
            for v in values[1:]:
                if isinstance(v, dict):
                    if v.get("app") != self.dest.local_app:
                        raise ProtocolError("unexpected application")
                    v["app"] = self.dest.app
                    if "tcUrl" in v:
                        v["tcUrl"] = self.dest.tc_url
                    for k in ("swfUrl", "pageUrl"):
                        v.pop(k, None)
        else:
            had_token = False
            for i in range(1, len(values)):
                values[i], hit = self._swap(values[i])
                had_token = had_token or hit
            if name in GUARDED_COMMANDS:
                if name == "play" or not had_token:
                    raise ProtocolError(f"'{name}' without this boot's token")
                if name == "publish":
                    self.authorized = True
        msg.payload = amf0_encode(values)
        return msg


class Relay:
    def __init__(self, config_path):
        self.config_path = config_path
        self.config_stamp = None
        self.dests = {}         # port -> Destination
        self.servers = {}       # port -> asyncio.Server
        self.active = {}        # port -> set of tasks

    def _read_config(self):
        try:
            st = os.stat(self.config_path)
        except OSError:
            return None
        stamp = (st.st_mtime_ns, st.st_size)
        if stamp == self.config_stamp:
            return None
        self.config_stamp = stamp
        try:
            with open(self.config_path, "r", encoding="utf-8") as f:
                conf = json.load(f)
            dests = {}
            for d in conf.get("destinations", []):
                dest = Destination(d)
                dests[dest.port] = dest
            return dests
        except (OSError, ValueError, KeyError, TypeError) as e:
            log(f"Config unreadable ({type(e).__name__}) - keeping the previous one")
            return None

    async def reconcile(self):
        dests = self._read_config()
        if dests is None:
            return
        for port in list(self.servers):
            if port not in dests:
                self.servers.pop(port).close()
                log(f"Stopped listener on {LISTEN_HOST}:{port}")
        for port, dest in dests.items():
            old = self.dests.get(port)
            self.dests[port] = dest
            if port not in self.servers:
                try:
                    server = await asyncio.start_server(
                        lambda r, w, p=port: self._session(r, w, p),
                        LISTEN_HOST, port, reuse_address=True)
                except OSError as e:
                    log(f"Cannot listen on {LISTEN_HOST}:{port}: {e.strerror}")
                    continue
                self.servers[port] = server
                log(f"Listening on {LISTEN_HOST}:{port} for {dest.label}")
            elif old is not None and old.fingerprint() != dest.fingerprint():
                log(f"Updated {dest.label} (applies to the next publish)")
        for port in list(self.dests):
            if port not in dests:
                del self.dests[port]

    async def _open_upstream(self, dest):
        ctx = None
        if dest.scheme == "rtmps":
            ctx = ssl.create_default_context()
            if not dest.tls_verify:
                ctx.check_hostname = False
                ctx.verify_mode = ssl.CERT_NONE
        return await asyncio.wait_for(
            asyncio.open_connection(dest.host, dest.up_port, ssl=ctx,
                                    server_hostname=dest.host if ctx else None),
            CONNECT_TIMEOUT)

    async def _session(self, client_r, client_w, port):
        dest = self.dests.get(port)
        peer = client_w.get_extra_info("peername")
        if dest is None:
            client_w.close()
            return
        started = time.monotonic()
        up_w = None
        sent = 0
        reason = "closed"
        try:
            try:
                up_r, up_w = await self._open_upstream(dest)
            except (OSError, asyncio.TimeoutError, ssl.SSLError) as e:
                detail = getattr(e, "strerror", None) or type(e).__name__
                if isinstance(e, ssl.SSLError):
                    detail = f"TLS error: {e.reason or e}"
                log(f"{dest.name}: cannot reach {dest.host}:{dest.up_port} ({detail}) - "
                    f"closing the encoder connection")
                return
            log(f"{dest.name}: session opened ({dest.label})")
            down = asyncio.ensure_future(self._pump_down(up_r, client_w))
            try:
                sent = await self._pump_up(client_r, up_w, dest)
            except ProtocolError as e:
                reason = f"refused: {e}"
            except (asyncio.IncompleteReadError, ConnectionError, OSError):
                reason = "encoder disconnected"
            finally:
                down.cancel()
                try:
                    await down
                except BaseException:
                    pass
        finally:
            for w in (client_w, up_w):
                if w is None:
                    continue
                try:
                    w.close()
                except Exception:
                    pass
            if up_w is not None:
                secs = int(time.monotonic() - started)
                log(f"{dest.name}: session ended after {secs}s, "
                    f"{sent / 1048576:.1f} MiB sent ({reason})")

    @staticmethod
    async def _pump_down(up_r, client_w):
        try:
            while True:
                data = await up_r.read(65536)
                if not data:
                    break
                client_w.write(data)
                await client_w.drain()
        except (ConnectionError, OSError, asyncio.CancelledError):
            pass
        finally:
            # Ingest hung up: make FFmpeg see it at once
            try:
                client_w.close()
            except Exception:
                pass

    async def _pump_up(self, client_r, up_w, dest):
        # Handshake: C0+C1, then C2 once FFmpeg has S1 (pumped down concurrently)
        up_w.write(await client_r.readexactly(HANDSHAKE_C01))
        await up_w.drain()
        up_w.write(await client_r.readexactly(HANDSHAKE_C2))
        await up_w.drain()
        reader = ChunkReader()
        out_chunk = 128
        rewriter = Rewriter(dest)
        sent = 0
        while True:
            data = await client_r.read(65536)
            if not data:
                return sent
            for msg in reader.feed(data):
                if msg.type == MSG_ABORT:
                    continue  # we only ever forward complete messages
                msg = rewriter.process(msg)
                wire = encode_message(msg, out_chunk)
                up_w.write(wire)
                sent += len(wire)
                if msg.type == MSG_SET_CHUNK_SIZE and len(msg.payload) >= 4:
                    out_chunk = max(1, struct.unpack(">I", msg.payload[:4])[0] & 0x7FFFFFFF)
            await up_w.drain()

    async def run(self):
        while True:
            try:
                await self.reconcile()
            except Exception as e:
                log(f"Reload failed: {type(e).__name__}")
            await asyncio.sleep(2)


def main():
    if not os.path.exists(CONFIG_PATH):
        log(f"No relay config at {CONFIG_PATH} - nothing to do")
    try:
        asyncio.run(Relay(CONFIG_PATH).run())
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
