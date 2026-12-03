package engine

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Health answers the supervisor's questions about the outside world.
type Health interface {
	// CameraHost: the camera answers on TCP.
	CameraHost() bool
	// CameraRelay: MediaMTX has the camera stream (always true when the
	// camera is read directly).
	CameraRelay() bool
	// Ingest: the YouTube ingest host answers on TCP.
	Ingest() bool
	// CameraSize probes the camera's resolution (0, 0 when unknown).
	CameraSize() (int, int)
}

// NetHealth checks for real.
type NetHealth struct {
	CameraAddr  func() (string, int) // current camera host/port
	RelayOn     func() bool
	RelayURL    string // rtsp://127.0.0.1:8554/cam
	IngestHost  string
	IngestPort  int
	FFprobe     string
	CameraInput func() string
}

// TCPReachable dials host:port.
func TCPReachable(host string, port int, timeout time.Duration) bool {
	if host == "" {
		return false
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func (h *NetHealth) CameraHost() bool {
	host, port := h.CameraAddr()
	return TCPReachable(host, port, 2*time.Second)
}

// RTSPDescribeOK sends an RTSP DESCRIBE and reports a 200 answer. MediaMTX
// answers 404 while the camera is down or rejects the credentials.
func RTSPDescribeOK(url string, timeout time.Duration) bool {
	rest := strings.TrimPrefix(url, "rtsp://")
	hostport := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		hostport = rest[:i]
	}
	c, err := net.DialTimeout("tcp", hostport, timeout)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := fmt.Fprintf(c, "DESCRIBE %s RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\n\r\n", url); err != nil {
		return false
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return err == nil && strings.HasPrefix(line, "RTSP/1.0 200")
}

func (h *NetHealth) CameraRelay() bool {
	if h.RelayOn != nil && !h.RelayOn() {
		return true
	}
	return RTSPDescribeOK(h.RelayURL, 3*time.Second)
}

func (h *NetHealth) Ingest() bool {
	if h.IngestHost == "" {
		return true
	}
	return TCPReachable(h.IngestHost, h.IngestPort, 5*time.Second)
}

func (h *NetHealth) CameraSize() (int, int) {
	out, err := RunCapture(context.Background(), 15*time.Second, h.FFprobe, "-v", "error", "-rtsp_transport", "tcp",
		"-timeout", "5000000", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "csv=p=0:s=x", h.CameraInput())
	if err != nil {
		return 0, 0
	}
	line := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	w, hgt, ok := strings.Cut(line, "x")
	if !ok {
		return 0, 0
	}
	wi, err1 := strconv.Atoi(w)
	hi, err2 := strconv.Atoi(hgt)
	if err1 != nil || err2 != nil || wi <= 0 || hi <= 0 {
		return 0, 0
	}
	return wi, hi
}

// ParseIngest returns scheme, host and port of an ingest URL.
func ParseIngest(url string) (scheme, host string, port int) {
	scheme, rest, ok := strings.Cut(url, "://")
	if !ok {
		return "", "", 0
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	host = rest
	port = 1935
	if scheme == "rtmps" {
		port = 443
	}
	if i := strings.LastIndexByte(rest, ':'); i >= 0 {
		host = rest[:i]
		if n, err := strconv.Atoi(rest[i+1:]); err == nil && n > 0 {
			port = n
		} else {
			port = 1935
		}
	}
	return scheme, host, port
}
