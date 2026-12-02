package rtmprelay

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func dest() Destination {
	return Destination{Name: "youtube", ListenPort: 19350, Token: "vcl-tok-0", LocalApp: "vcl", TLSVerify: true,
		Upstream: Upstream{"rtmps", "a.rtmps.youtube.com", 443, "live2", "real-key-1234"}}
}

func cmd(t *testing.T, sid uint32, values ...any) Message {
	t.Helper()
	p, err := EncodeAMF0(values...)
	if err != nil {
		t.Fatal(err)
	}
	return Message{CSID: 3, Type: MsgAMF0Command, StreamID: sid, Payload: p}
}

func feedSplit(t *testing.T, wire []byte, split int) []Message {
	t.Helper()
	r := NewChunkReader()
	var out []Message
	for i := 0; i < len(wire); i += split {
		msgs, err := r.Feed(wire[i:min(i+split, len(wire))])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, msgs...)
	}
	return out
}

func TestRoundtripByteByByte(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	var msgs []Message
	for _, c := range [][3]int{{4, 0, 0}, {6, 33, 300}, {300, 66, 5000}, {70, 99, 128}} {
		p := make([]byte, c[2])
		rnd.Read(p)
		msgs = append(msgs, Message{uint32(c[0]), MsgVideo, 1, uint32(c[1]), p})
	}
	var wire []byte
	for _, m := range msgs {
		wire = append(wire, EncodeMessage(m, 128)...)
	}
	out := feedSplit(t, wire, 1)
	if len(out) != len(msgs) {
		t.Fatal(len(out))
	}
	for i := range msgs {
		if out[i].CSID != msgs[i].CSID || out[i].Timestamp != msgs[i].Timestamp || !bytes.Equal(out[i].Payload, msgs[i].Payload) {
			t.Fatalf("message %d differs", i)
		}
	}
}

func TestExtendedTimestamp(t *testing.T) {
	ts := uint32(0xFFFFFF + 12345) // a 24/7 stream reaches this after 4.66 hours
	m := Message{6, MsgVideo, 1, ts, bytes.Repeat([]byte("x"), 1000)}
	wire := EncodeMessage(m, 128)
	if n := bytes.Count(wire, binary.BigEndian.AppendUint32(nil, ts)); n != (1000+127)/128 {
		t.Fatal(n)
	}
	out := feedSplit(t, wire, 7)
	if out[0].Timestamp != ts || !bytes.Equal(out[0].Payload, m.Payload) {
		t.Fatal(out[0].Timestamp)
	}
}

func TestFFmpegCompressedHeaders(t *testing.T) {
	var w []byte
	w = append(w, 0x06, 0, 0x03, 0xE8, 0, 0, 4, 9, 1, 0, 0, 0)
	w = append(w, "AAAA"...)
	w = append(w, 0x46, 0, 0, 40, 0, 0, 2, 9)
	w = append(w, "BB"...)
	w = append(w, 0x86, 0, 0, 33)
	w = append(w, "CC"...)
	w = append(w, 0xC6)
	w = append(w, "DD"...)
	out, err := NewChunkReader().Feed(w)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, m := range out {
		got = append(got, string(m.Payload)+":"+itoa(m.Timestamp))
	}
	if strings.Join(got, ",") != "AAAA:1000,BB:1040,CC:1073,DD:1106" {
		t.Fatal(got)
	}
}

func itoa(v uint32) string { return strconv.FormatUint(uint64(v), 10) }

func TestSetChunkSize(t *testing.T) {
	scs := Message{2, MsgSetChunkSize, 0, 0, binary.BigEndian.AppendUint32(nil, 4096)}
	big := Message{6, MsgVideo, 1, 10, bytes.Repeat([]byte("y"), 4000)}
	wire := append(EncodeMessage(scs, 128), EncodeMessage(big, 4096)...)
	r := NewChunkReader()
	out, err := r.Feed(wire)
	if err != nil || len(out) != 2 || !bytes.Equal(out[1].Payload, big.Payload) || r.ChunkSize != 4096 {
		t.Fatal(err, len(out), r.ChunkSize)
	}
}

func TestAMFRoundtrip(t *testing.T) {
	vals := []any{"connect", 1.0, Object{{"app", "vcl"}, {"tcUrl", "rtmp://127.0.0.1:19350/vcl"},
		{"fpad", false}, {"nested", Object{{"a", nil}}}}, nil, []any{1.0, "x"},
		EcmaArray{{"duration", 0.0}}, Undefined{}}
	b, err := EncodeAMF0(vals...)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeAMF0(b)
	if err != nil || !reflect.DeepEqual(got, vals) {
		t.Fatalf("%#v %v", got, err)
	}
	if _, err := DecodeAMF0([]byte{0x02, 0, 9, 'a'}); !errors.Is(err, ErrAMFUnsupported) {
		t.Fatal(err)
	}
}

func TestRewriterConnectAndPublish(t *testing.T) {
	rw := &Rewriter{Dest: dest()}
	out, err := rw.Process(cmd(t, 0, "connect", 1.0, Object{{"app", "vcl"}, {"tcUrl", "rtmp://127.0.0.1:19350/vcl"}, {"swfUrl", "x"}}))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := DecodeAMF0(out.Payload)
	obj := v[2].(Object)
	if app, _ := obj.Get("app"); app != "live2" {
		t.Fatal(app)
	}
	if tc, _ := obj.Get("tcUrl"); tc != "rtmps://a.rtmps.youtube.com:443/live2" {
		t.Fatal(tc)
	}
	if _, has := obj.Get("swfUrl"); has {
		t.Fatal("swfUrl kept")
	}
	for _, name := range []string{"releaseStream", "FCPublish"} {
		out, err := rw.Process(cmd(t, 0, name, 2.0, nil, "vcl-tok-0"))
		if err != nil {
			t.Fatal(err)
		}
		v, _ := DecodeAMF0(out.Payload)
		if v[3] != "real-key-1234" {
			t.Fatal(v)
		}
	}
	if rw.Authorized {
		t.Fatal("authorised too early")
	}
	out, err = rw.Process(cmd(t, 1, "publish", 5.0, nil, "vcl-tok-0", "live"))
	if err != nil {
		t.Fatal(err)
	}
	v, _ = DecodeAMF0(out.Payload)
	if v[3] != "real-key-1234" || v[4] != "live" || !rw.Authorized {
		t.Fatal(v)
	}
	media := Message{4, MsgAudio, 1, 0, []byte{0xaf, 1}}
	if got, err := rw.Process(media); err != nil || !bytes.Equal(got.Payload, media.Payload) {
		t.Fatal(err)
	}
}

func TestRewriterRefuses(t *testing.T) {
	var pe *ProtocolError
	for _, m := range []Message{
		cmd(t, 0, "connect", 1.0, Object{{"app", "live2"}}),
		cmd(t, 0, "publish", 5.0, nil, "guessed", "live"),
		cmd(t, 0, "play", 5.0, nil, "vcl-tok-0"),
		{6, MsgVideo, 1, 0, []byte{0x17}},
		{3, MsgAMF3Command, 0, 0, []byte{0}},
	} {
		if _, err := (&Rewriter{Dest: dest()}).Process(m); !errors.As(err, &pe) {
			t.Fatalf("type %d: %v", m.Type, err)
		}
	}
}

// End to end: a fake encoder publishes through the relay to a fake ingest,
// which must see the real key and never the token.
func TestRelayEndToEnd(t *testing.T) {
	ingest, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ingest.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := ingest.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		hs := make([]byte, handshakeC01)
		_, _ = io.ReadFull(c, hs)
		_, _ = c.Write(append([]byte{3}, make([]byte, 1536*2)...)) // S0 S1 S2
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		rest, _ := io.ReadAll(c)
		got <- rest
	}()
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	d := dest()
	d.ListenPort = port
	d.Upstream = Upstream{"rtmp", "127.0.0.1", ingest.Addr().(*net.TCPAddr).Port, "live2", "real-key-1234"}
	var logs []string
	r := New(func(s string) { logs = append(logs, s) })
	r.Reconcile([]Destination{d})
	defer r.Close()

	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(uint32(port))))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write(make([]byte, handshakeC01))
	_, _ = io.ReadFull(c, make([]byte, 1+1536*2))
	_, _ = c.Write(make([]byte, handshakeC2))
	var wire []byte
	wire = append(wire, EncodeMessage(cmd(t, 0, "connect", 1.0, Object{{"app", "vcl"}, {"tcUrl", "rtmp://x/vcl"}}), 128)...)
	wire = append(wire, EncodeMessage(cmd(t, 1, "publish", 5.0, nil, "vcl-tok-0", "live"), 128)...)
	wire = append(wire, EncodeMessage(Message{6, MsgVideo, 1, 40, bytes.Repeat([]byte("v"), 500)}, 128)...)
	_, _ = c.Write(wire)
	time.Sleep(200 * time.Millisecond)
	_ = c.Close()

	rest := <-got
	if !bytes.Contains(rest, []byte("real-key-1234")) || bytes.Contains(rest, []byte("vcl-tok-0")) {
		t.Fatal("key not swapped")
	}
	if !bytes.Contains(rest, bytes.Repeat([]byte("v"), 128)) {
		t.Fatal("video not forwarded")
	}
	time.Sleep(100 * time.Millisecond)
	if strings.Contains(strings.Join(logs, "\n"), "real-key-1234") {
		t.Fatal("key in logs")
	}
}
