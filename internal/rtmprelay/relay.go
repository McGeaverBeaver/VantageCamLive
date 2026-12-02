// Package rtmprelay is the local RTMP relay that keeps stream keys out of
// every process's command line, a port of rtmp_relay.py.
//
// FFmpeg publishes to a loopback URL that carries no secret:
//
//	rtmp://127.0.0.1:19350/vcl/<per-boot token>
//
// and the relay forwards the session to the real ingest, swapping in the real
// application, tcUrl and stream key in memory. The key never appears on a
// command line, in FFmpeg's output or in an error message FFmpeg prints.
//
// Why a relay and not a restream server: everything except the RTMP command
// messages is forwarded unchanged and the ingest's replies go straight back to
// FFmpeg, so a rejected key, a dropped TLS session or an unreachable ingest
// still make FFmpeg fail exactly as before, and the supervisor's diagnosis,
// backoff and the watchdog keep working.
//
//   - The handshake (C0/C1/C2 and S0/S1/S2) is passed through byte for byte.
//   - Client to ingest: the chunk stream is reassembled into messages and
//     re-chunked with full headers, so a command can change length without
//     desynchronising FFmpeg's header compression. AMF0 commands get app,
//     tcUrl and stream name rewritten.
//   - Ingest to client: passed through untouched.
//   - Only connections presenting this boot's token may publish; listeners
//     bind to 127.0.0.1 only.
package rtmprelay

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
)

const (
	listenHost     = "127.0.0.1"
	handshakeC01   = 1537
	handshakeC2    = 1536
	connectTimeout = 10 * time.Second
)

// Upstream is the real ingest.
type Upstream struct {
	Scheme   string `json:"scheme"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	App      string `json:"app"`
	Playpath string `json:"playpath"`
}

// Destination is one relay listener and where it forwards to. The JSON form
// matches rtmp_relay.json from relays.py.
type Destination struct {
	Name       string   `json:"name"`
	ListenPort int      `json:"listen_port"`
	Token      string   `json:"token"`
	LocalApp   string   `json:"local_app"`
	TLSVerify  bool     `json:"tls_verify"`
	Upstream   Upstream `json:"upstream"`
}

// TCURL is the tcUrl FFmpeg itself would send (port always included).
func (d Destination) TCURL() string {
	return fmt.Sprintf("%s://%s:%d/%s", d.Upstream.Scheme, d.Upstream.Host, d.Upstream.Port, d.Upstream.App)
}

// Label describes the destination without its key.
func (d Destination) Label() string { return d.Name + " -> " + d.TCURL() }

func (d Destination) localApp() string {
	if d.LocalApp == "" {
		return "vcl"
	}
	return d.LocalApp
}

// LocalURL is what the encoder publishes to.
func (d Destination) LocalURL() string {
	return fmt.Sprintf("rtmp://%s:%d/%s/%s", listenHost, d.ListenPort, d.localApp(), d.Token)
}

// ProtocolError means the client broke the relay's rules; the session ends.
type ProtocolError struct{ Msg string }

func (e *ProtocolError) Error() string { return e.Msg }

func perr(format string, a ...any) error { return &ProtocolError{fmt.Sprintf(format, a...)} }

var guardedCommands = map[string]bool{"publish": true, "releaseStream": true, "FCPublish": true, "play": true}

func isMedia(t byte) bool {
	switch t {
	case MsgAudio, MsgVideo, MsgAMF0Data, MsgAMF3Data, MsgAggregate:
		return true
	}
	return false
}

// Rewriter rewrites AMF0 commands and enforces the per-boot token.
type Rewriter struct {
	Dest       Destination
	Authorized bool
}

// Process returns the message to forward, or a *ProtocolError.
func (rw *Rewriter) Process(m Message) (Message, error) {
	if isMedia(m.Type) && !rw.Authorized {
		return m, perr("media before an authorised publish")
	}
	if m.Type == MsgAMF3Command {
		return m, perr("AMF3 commands are not supported")
	}
	if m.Type != MsgAMF0Command {
		return m, nil
	}
	values, err := DecodeAMF0(m.Payload)
	if err != nil {
		return m, perr("undecodable command (%v)", err)
	}
	name, ok := firstString(values)
	if !ok {
		return m, perr("command without a name")
	}
	if name == "connect" {
		for i, v := range values[1:] {
			obj, ok := v.(Object)
			if !ok {
				continue
			}
			if app, _ := obj.Get("app"); app != rw.Dest.localApp() {
				return m, perr("unexpected application")
			}
			obj.Set("app", rw.Dest.Upstream.App)
			if _, has := obj.Get("tcUrl"); has {
				obj.Set("tcUrl", rw.Dest.TCURL())
			}
			obj.Delete("swfUrl")
			obj.Delete("pageUrl")
			values[i+1] = obj
		}
	} else {
		hadToken := false
		for i := 1; i < len(values); i++ {
			if s, ok := values[i].(string); ok && s == rw.Dest.Token {
				values[i] = rw.Dest.Upstream.Playpath
				hadToken = true
			}
		}
		if guardedCommands[name] {
			if name == "play" || !hadToken {
				return m, perr("'%s' without this boot's token", name)
			}
			if name == "publish" {
				rw.Authorized = true
			}
		}
	}
	payload, err := EncodeAMF0(values...)
	if err != nil {
		return m, perr("cannot re-encode command (%v)", err)
	}
	m.Payload = payload
	return m, nil
}

func firstString(values []any) (string, bool) {
	if len(values) == 0 {
		return "", false
	}
	s, ok := values[0].(string)
	return s, ok
}

// Relay runs one loopback listener per destination.
type Relay struct {
	Logf func(string)

	mu        sync.Mutex
	dests     map[int]Destination
	listeners map[int]net.Listener
}

// New returns an empty relay; call Reconcile to start listeners.
func New(logf func(string)) *Relay {
	return &Relay{Logf: logf, dests: map[int]Destination{}, listeners: map[int]net.Listener{}}
}

func (r *Relay) log(format string, a ...any) {
	if r.Logf != nil {
		r.Logf(redact.Redact("[Relay] " + fmt.Sprintf(format, a...)))
	}
}

// Reconcile starts, updates and stops listeners to match dests. A changed key
// applies to the next publish; open sessions continue.
func (r *Relay) Reconcile(dests []Destination) {
	want := map[int]Destination{}
	for _, d := range dests {
		want[d.ListenPort] = d
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for port, ln := range r.listeners {
		if _, ok := want[port]; !ok {
			_ = ln.Close()
			delete(r.listeners, port)
			delete(r.dests, port)
			r.log("Stopped listener on %s:%d", listenHost, port)
		}
	}
	for port, d := range want {
		old, had := r.dests[port]
		r.dests[port] = d
		if _, listening := r.listeners[port]; !listening {
			ln, err := net.Listen("tcp", net.JoinHostPort(listenHost, strconv.Itoa(port)))
			if err != nil {
				r.log("Cannot listen on %s:%d: %v", listenHost, port, err)
				continue
			}
			r.listeners[port] = ln
			r.log("Listening on %s:%d for %s", listenHost, port, d.Label())
			go r.accept(ln, port)
		} else if had && old != d {
			r.log("Updated %s (applies to the next publish)", d.Label())
		}
	}
}

// Close stops every listener.
func (r *Relay) Close() {
	r.Reconcile(nil)
}

func (r *Relay) accept(ln net.Listener, port int) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		r.mu.Lock()
		d, ok := r.dests[port]
		r.mu.Unlock()
		if !ok {
			_ = c.Close()
			continue
		}
		go r.session(c, d)
	}
}

func dialUpstream(d Destination) (net.Conn, error) {
	addr := net.JoinHostPort(d.Upstream.Host, strconv.Itoa(d.Upstream.Port))
	dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	if d.Upstream.Scheme == "rtmps" {
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
		defer cancel()
		td := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{
			ServerName:         d.Upstream.Host,
			InsecureSkipVerify: !d.TLSVerify, //nolint:gosec // operator opt-out (RTMP_TLS_VERIFY=false)
		}}
		return td.DialContext(ctx, "tcp", addr)
	}
	return dialer.Dial("tcp", addr)
}

func (r *Relay) session(client net.Conn, d Destination) {
	defer client.Close()
	started := time.Now()
	up, err := dialUpstream(d)
	if err != nil {
		r.log("%s: cannot reach %s:%d (%v) - closing the encoder connection", d.Name, d.Upstream.Host, d.Upstream.Port, err)
		return
	}
	defer up.Close()
	r.log("%s: session opened (%s)", d.Name, d.Label())
	go func() {
		// Ingest to encoder, untouched. When the ingest hangs up, close the
		// encoder side at once so FFmpeg sees it.
		_, _ = io.Copy(client, up)
		_ = client.Close()
	}()
	sent, err := pumpUp(client, up, d)
	reason := "closed"
	var pe *ProtocolError
	switch {
	case errors.As(err, &pe):
		reason = "refused: " + pe.Msg
	case err != nil:
		reason = "encoder disconnected"
	}
	r.log("%s: session ended after %ds, %.1f MiB sent (%s)", d.Name, int(time.Since(started).Seconds()),
		float64(sent)/1048576, reason)
}

// pumpUp forwards encoder to ingest, rewriting commands. It returns bytes
// sent upstream.
func pumpUp(client io.Reader, up io.Writer, d Destination) (int64, error) {
	hs := make([]byte, handshakeC01)
	if _, err := io.ReadFull(client, hs); err != nil {
		return 0, err
	}
	if _, err := up.Write(hs); err != nil {
		return 0, err
	}
	hs = hs[:handshakeC2]
	if _, err := io.ReadFull(client, hs); err != nil {
		return 0, err
	}
	if _, err := up.Write(hs); err != nil {
		return 0, err
	}
	reader := NewChunkReader()
	outChunk := uint32(128)
	rw := &Rewriter{Dest: d}
	var sent int64
	buf := make([]byte, 64*1024)
	for {
		n, rerr := client.Read(buf)
		if n > 0 {
			msgs, err := reader.Feed(buf[:n])
			if err != nil {
				return sent, &ProtocolError{err.Error()}
			}
			var wire []byte
			for _, m := range msgs {
				if m.Type == MsgAbort {
					continue // only complete messages are ever forwarded
				}
				if m, err = rw.Process(m); err != nil {
					return sent, err
				}
				wire = append(wire, EncodeMessage(m, outChunk)...)
				if m.Type == MsgSetChunkSize && len(m.Payload) >= 4 {
					outChunk = max(1, binary.BigEndian.Uint32(m.Payload)&0x7FFFFFFF)
				}
			}
			if len(wire) > 0 {
				if _, err := up.Write(wire); err != nil {
					return sent, err
				}
				sent += int64(len(wire))
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return sent, nil
			}
			return sent, rerr
		}
	}
}
