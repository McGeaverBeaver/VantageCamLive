// Package ingest probes the RTMP/RTMPS ingest one layer at a time
// (DNS -> TCP -> TLS) so a blocked port, a broken TLS path and a rejected
// stream key stop looking identical in FFmpeg's generic "I/O error". It sends
// no stream key and performs no RTMP handshake, so it is safe to run while a
// broadcast is live. Port of ingest_probe.py.
package ingest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Default ports per scheme.
var defaultPorts = map[string]int{"rtmps": 443, "rtmp": 1935}

// Result is the probe's verdict. Pointers are nil when a layer was not tried.
type Result struct {
	Scheme        string   `json:"url_scheme"`
	Host          string   `json:"host"`
	Port          int      `json:"port"`
	DNS           *bool    `json:"dns"`
	TCP           *bool    `json:"tcp"`
	TLS           *bool    `json:"tls"`
	Addresses     []string `json:"addresses"`
	ConnectedVia  string   `json:"connected_via,omitempty"`
	TLSVersion    string   `json:"tls_version,omitempty"`
	TLSNoVerifyOK *bool    `json:"tls_without_verification,omitempty"`
	Error         string   `json:"error"`
	Verdict       string   `json:"verdict"` // ok | misconfigured | dns-failure | port-blocked | tls-failure | tls-trust-failure
	Hint          string   `json:"hint"`
}

// OK reports whether every layer worked.
func (r Result) OK() bool { return r.Verdict == "ok" }

// ParseURL splits an ingest URL into scheme, host and port.
func ParseURL(url string) (scheme, host string, port int) {
	scheme, rest, found := strings.Cut(url, "://")
	if !found {
		rest, scheme = scheme, "rtmp"
	}
	scheme = strings.ToLower(scheme)
	hostport, _, _ := strings.Cut(rest, "/")
	switch {
	case strings.HasPrefix(hostport, "["):
		h, tail, _ := strings.Cut(hostport[1:], "]")
		host = h
		if p, err := strconv.Atoi(strings.TrimPrefix(tail, ":")); err == nil && strings.HasPrefix(tail, ":") {
			port = p
		}
	case strings.Contains(hostport, ":"):
		i := strings.LastIndex(hostport, ":")
		host = hostport[:i]
		if p, err := strconv.Atoi(hostport[i+1:]); err == nil {
			port = p
		}
	default:
		host = hostport
	}
	if port == 0 {
		port = defaultPorts[scheme]
		if port == 0 {
			port = 1935
		}
	}
	return scheme, host, port
}

// Prober runs probes; zero value uses the system resolver and trust store.
type Prober struct {
	Timeout      time.Duration // per layer (4 s)
	MaxAddresses int           // candidates tried for TCP (3)
	Resolver     *net.Resolver
	RootCAs      *x509.CertPool // nil = system trust store
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// Probe walks the layers for url.
func (p Prober) Probe(ctx context.Context, url string) Result {
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 4 * time.Second
	}
	maxAddr := p.MaxAddresses
	if maxAddr == 0 {
		maxAddr = 3
	}
	res := p.Resolver
	if res == nil {
		res = net.DefaultResolver
	}
	scheme, host, port := ParseURL(url)
	r := Result{Scheme: scheme, Host: host, Port: port, Addresses: []string{}}
	if host == "" {
		r.Error = "could not parse a host out of the ingest URL"
		r.Verdict = "misconfigured"
		return r
	}

	// DNS
	dctx, cancel := context.WithTimeout(ctx, timeout)
	ips, err := res.LookupIPAddr(dctx, host)
	cancel()
	if err != nil || len(ips) == 0 {
		if err == nil {
			err = fmt.Errorf("no addresses")
		}
		r.DNS = no()
		r.Error = "DNS lookup failed: " + err.Error()
		r.Verdict = "dns-failure"
		r.Hint = "This computer cannot resolve the ingest hostname. Check its DNS settings."
		return r
	}
	r.DNS = yes()
	seen := map[string]bool{}
	for _, ip := range ips {
		if s := ip.IP.String(); !seen[s] {
			seen[s] = true
			r.Addresses = append(r.Addresses, s)
		}
	}
	sort.Strings(r.Addresses)

	// TCP: IPv4 first - FFmpeg has no Happy-Eyeballs fallback, so a broken
	// v6 path fails there where a browser would silently recover.
	cands := append([]net.IPAddr(nil), ips...)
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].IP.To4() != nil && cands[j].IP.To4() == nil })
	if len(cands) > maxAddr {
		cands = cands[:maxAddr]
	}
	var conn net.Conn
	var lastErr string
	d := net.Dialer{Timeout: timeout}
	for _, ip := range cands {
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.IP.String(), strconv.Itoa(port)))
		if err == nil {
			conn = c
			r.ConnectedVia = ip.IP.String()
			break
		}
		lastErr = ip.IP.String() + ": " + err.Error()
	}
	if conn == nil {
		r.TCP = no()
		r.Error = "TCP connect failed (" + lastErr + ")"
		r.Verdict = "port-blocked"
		r.Hint = fmt.Sprintf("Nothing is reachable on %s:%d. A firewall, the Docker network, or the ISP "+
			"is blocking outbound traffic to that port.", host, port)
		return r
	}
	r.TCP = yes()
	if scheme != "rtmps" {
		conn.Close()
		r.Verdict = "ok"
		return r
	}

	// TLS
	_ = conn.SetDeadline(time.Now().Add(timeout))
	tc := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: p.RootCAs})
	err = tc.HandshakeContext(ctx)
	if err == nil {
		r.TLS = yes()
		r.TLSVersion = tls.VersionName(tc.ConnectionState().Version)
		tc.Close()
		r.Verdict = "ok"
		return r
	}
	conn.Close()
	r.TLS = no()
	r.Error = "TLS handshake failed: " + err.Error()
	r.Verdict = "tls-failure"

	// Retry without verification to tell "untrusted certificate" apart from
	// "the TLS connection itself is being cut".
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(r.ConnectedVia, strconv.Itoa(port)))
	if err == nil {
		_ = raw.SetDeadline(time.Now().Add(timeout))
		tc := tls.Client(raw, &tls.Config{ServerName: host, InsecureSkipVerify: true}) //nolint:gosec // diagnosis only, nothing is sent
		err = tc.HandshakeContext(ctx)
		if err == nil {
			r.TLSNoVerifyOK = yes()
			r.TLSVersion = tls.VersionName(tc.ConnectionState().Version)
			tc.Close()
			r.Verdict = "tls-trust-failure"
			r.Hint = "TLS only succeeds when certificate verification is disabled, so this computer's " +
				"CA trust store is missing or stale. Update the system's root certificates " +
				"(the 'ca-certificates' package in Docker, Windows Update on Windows)."
			return r
		}
		raw.Close()
	}
	r.TLSNoVerifyOK = no()
	r.Hint = "The TLS connection is being cut even without certificate verification. Something " +
		"between this computer and the ingest is terminating TLS on that port (firewall / deep " +
		"packet inspection / transparent proxy). Try the plain RTMP ingest on port 1935 instead: " +
		"YOUTUBE_URL=rtmp://a.rtmp.youtube.com/live2"
	return r
}

// Lines renders the result as log lines (the probe's --text form).
func (r Result) Lines() []string {
	target := fmt.Sprintf("%s://%s:%d", r.Scheme, r.Host, r.Port)
	if r.OK() {
		detail := ""
		if r.TLS != nil && *r.TLS {
			detail = " (TLS " + r.TLSVersion + ")"
		}
		return []string{"Ingest check: " + target + " reachable" + detail}
	}
	out := []string{
		"[ERROR] Ingest check FAILED for " + target,
		fmt.Sprintf("[ERROR]   DNS: %s   TCP: %s   TLS: %s", mark(r.DNS), mark(r.TCP), mark(r.TLS)),
	}
	if len(r.Addresses) > 0 {
		out = append(out, "[ERROR]   resolved to: "+strings.Join(r.Addresses, ", "))
	}
	if r.Error != "" {
		out = append(out, "[ERROR]   "+r.Error)
	}
	if r.Hint != "" {
		out = append(out, "[ERROR]   "+r.Hint)
	}
	return out
}

func mark(v *bool) string {
	switch {
	case v == nil:
		return "-"
	case *v:
		return "ok"
	default:
		return "FAILED"
	}
}
