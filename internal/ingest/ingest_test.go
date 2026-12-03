package ingest

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseURL(t *testing.T) {
	cases := []struct {
		in     string
		scheme string
		host   string
		port   int
	}{
		{"rtmps://a.rtmps.youtube.com/live2", "rtmps", "a.rtmps.youtube.com", 443},
		{"rtmp://a.rtmp.youtube.com/live2", "rtmp", "a.rtmp.youtube.com", 1935},
		{"rtmp://host:1940/app/key", "rtmp", "host", 1940},
		{"RTMPS://[2001:db8::1]:8443/x", "rtmps", "2001:db8::1", 8443},
		{"[::1]/x", "rtmp", "::1", 1935},
		{"srt://h/x", "srt", "h", 1935},
		{"host.only", "rtmp", "host.only", 1935},
	}
	for _, c := range cases {
		s, h, p := ParseURL(c.in)
		if s != c.scheme || h != c.host || p != c.port {
			t.Errorf("ParseURL(%q) = %q %q %d", c.in, s, h, p)
		}
	}
}

func fast() Prober { return Prober{Timeout: 2 * time.Second} }

func TestPlainRTMPReachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	r := fast().Probe(context.Background(), "rtmp://"+ln.Addr().String()+"/live2")
	if !r.OK() || r.TLS != nil {
		t.Fatalf("%+v", r)
	}
	if got := r.Lines(); len(got) != 1 || !strings.Contains(got[0], "reachable") {
		t.Fatal(got)
	}
}

func TestPortBlocked(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	r := fast().Probe(context.Background(), "rtmp://"+addr+"/live2")
	if r.Verdict != "port-blocked" || *r.TCP {
		t.Fatalf("%+v", r)
	}
	lines := strings.Join(r.Lines(), "\n")
	if !strings.Contains(lines, "TCP: FAILED") || !strings.Contains(lines, "TLS: -") {
		t.Fatal(lines)
	}
}

func TestDNSFailure(t *testing.T) {
	p := fast()
	p.Resolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no dns here")
	}}
	r := p.Probe(context.Background(), "rtmps://ingest.example/live2")
	if r.Verdict != "dns-failure" || *r.DNS || r.TCP != nil {
		t.Fatalf("%+v", r)
	}
}

func TestTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")

	// Untrusted certificate: works only without verification
	r := fast().Probe(context.Background(), "rtmps://"+host+"/live2")
	if r.Verdict != "tls-trust-failure" || *r.TLS || !*r.TLSNoVerifyOK {
		t.Fatalf("%+v", r)
	}

	// Trusted
	p := fast()
	p.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	r = p.Probe(context.Background(), "rtmps://"+host+"/live2")
	if !r.OK() || !*r.TLS || r.TLSVersion == "" {
		t.Fatalf("%+v", r)
	}
}

func TestTLSCut(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close() // a middlebox killing the TLS session
		}
	}()
	r := fast().Probe(context.Background(), "rtmps://"+ln.Addr().String()+"/live2")
	if r.Verdict != "tls-failure" || *r.TLSNoVerifyOK {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains(r.Hint, "port 1935") {
		t.Fatal(r.Hint)
	}
}
