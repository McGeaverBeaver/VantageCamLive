package setup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Router is an internet gateway found with UPnP.
type Router struct {
	Location    string `json:"location"`
	Name        string `json:"name"`
	ControlURL  string `json:"-"`
	ServiceType string `json:"-"`
	LocalIP     string `json:"local_ip"` // this PC's address towards the router
}

// ErrNoRouter means no UPnP gateway answered.
var ErrNoRouter = errors.New("no router answered: UPnP is off or not supported. Forward the port by hand in the router's settings")

var gatewayTypes = []string{
	"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
	"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
}

// ssdpSearch returns the LOCATION headers of gateways that answer.
func ssdpSearch(ctx context.Context, wait time.Duration) []string {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil
	}
	defer conn.Close()
	dst := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, st := range gatewayTypes {
		msg := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + st + "\r\n\r\n"
		_, _ = conn.WriteToUDP([]byte(msg), dst)
	}
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)
	seen := map[string]bool{}
	var out []string
	buf := make([]byte, 8192)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return out
		}
		resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buf[:n])), nil)
		if err != nil {
			continue
		}
		loc := resp.Header.Get("Location")
		if loc != "" && !seen[loc] {
			seen[loc] = true
			out = append(out, loc)
		}
	}
}

type upnpService struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

type upnpDevice struct {
	FriendlyName string        `xml:"friendlyName"`
	Services     []upnpService `xml:"serviceList>service"`
	Devices      []upnpDevice  `xml:"deviceList>device"`
}

type upnpRoot struct {
	URLBase string     `xml:"URLBase"`
	Device  upnpDevice `xml:"device"`
}

// findWAN walks the device tree for the WAN connection service.
func findWAN(d upnpDevice) (upnpService, bool) {
	for _, s := range d.Services {
		if strings.Contains(s.ServiceType, ":WANIPConnection:") || strings.Contains(s.ServiceType, ":WANPPPConnection:") {
			return s, true
		}
	}
	for _, c := range d.Devices {
		if s, ok := findWAN(c); ok {
			return s, true
		}
	}
	return upnpService{}, false
}

// ParseGatewayDescription finds the WAN service's control URL.
func ParseGatewayDescription(data []byte, location string) (Router, error) {
	var root upnpRoot
	if err := xml.Unmarshal(data, &root); err != nil {
		return Router{}, err
	}
	svc, ok := findWAN(root.Device)
	if !ok {
		return Router{}, errors.New("the router has no WAN connection service")
	}
	base := location
	if root.URLBase != "" {
		base = root.URLBase
	}
	bu, err := url.Parse(base)
	if err != nil {
		return Router{}, err
	}
	cu, err := bu.Parse(svc.ControlURL)
	if err != nil {
		return Router{}, err
	}
	return Router{Location: location, Name: root.Device.FriendlyName, ControlURL: cu.String(), ServiceType: svc.ServiceType}, nil
}

// FindRouter looks for a UPnP internet gateway on the network.
func FindRouter(ctx context.Context) (*Router, error) {
	cl := &http.Client{Timeout: 5 * time.Second}
	for _, loc := range ssdpSearch(ctx, 3*time.Second) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
		if err != nil {
			continue
		}
		resp, err := cl.Do(req)
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		r, err := ParseGatewayDescription(data, loc)
		if err != nil {
			continue
		}
		if u, err := url.Parse(r.ControlURL); err == nil {
			if c, err := net.DialTimeout("udp4", net.JoinHostPort(u.Hostname(), "1900"), time.Second); err == nil {
				r.LocalIP = c.LocalAddr().(*net.UDPAddr).IP.String()
				c.Close()
			}
		}
		return &r, nil
	}
	return nil, ErrNoRouter
}

func (r *Router) soap(ctx context.Context, action string, args [][2]string) ([]byte, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	b.WriteString(`<u:` + action + ` xmlns:u="` + r.ServiceType + `">`)
	for _, a := range args {
		b.WriteString("<" + a[0] + ">" + xmlEscape(a[1]) + "</" + a[0] + ">")
	}
	b.WriteString(`</u:` + action + `></s:Body></s:Envelope>`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.ControlURL, strings.NewReader(b.String()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+r.ServiceType+"#"+action+`"`)
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		var f struct {
			Code string `xml:"Body>Fault>detail>UPnPError>errorCode"`
			Desc string `xml:"Body>Fault>detail>UPnPError>errorDescription"`
		}
		_ = xml.Unmarshal(data, &f)
		if f.Code != "" {
			return nil, fmt.Errorf("router refused %s: %s %s", action, f.Code, f.Desc)
		}
		return nil, fmt.Errorf("router answered HTTP %d to %s", resp.StatusCode, action)
	}
	return data, nil
}

// ExternalIP is the router's internet address.
func (r *Router) ExternalIP(ctx context.Context) (string, error) {
	data, err := r.soap(ctx, "GetExternalIPAddress", nil)
	if err != nil {
		return "", err
	}
	var v struct {
		IP string `xml:"Body>GetExternalIPAddressResponse>NewExternalIPAddress"`
	}
	if err := xml.Unmarshal(data, &v); err != nil {
		return "", err
	}
	return strings.TrimSpace(v.IP), nil
}

// PortMapDescription names the mappings this program makes.
const PortMapDescription = "VantageCam Live"

// AddPortMapping forwards TCP port on the router to this PC (no expiry).
func (r *Router) AddPortMapping(ctx context.Context, port int) error {
	if r.LocalIP == "" {
		return errors.New("could not tell this PC's address on the router's network")
	}
	p := strconv.Itoa(port)
	_, err := r.soap(ctx, "AddPortMapping", [][2]string{
		{"NewRemoteHost", ""}, {"NewExternalPort", p}, {"NewProtocol", "TCP"},
		{"NewInternalPort", p}, {"NewInternalClient", r.LocalIP}, {"NewEnabled", "1"},
		{"NewPortMappingDescription", PortMapDescription}, {"NewLeaseDuration", "0"},
	})
	return err
}

// DeletePortMapping removes the forward.
func (r *Router) DeletePortMapping(ctx context.Context, port int) error {
	_, err := r.soap(ctx, "DeletePortMapping", [][2]string{
		{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(port)}, {"NewProtocol", "TCP"},
	})
	return err
}

// IsPrivateIPv4 is true for addresses that cannot be reached from the
// internet (the router itself sits behind another router or the provider's
// carrier-grade NAT), where a port forward cannot work.
func IsPrivateIPv4(s string) bool {
	ip := net.ParseIP(s).To4()
	if ip == nil {
		return false
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return true
	}
	return ip[0] == 100 && ip[1]&0xc0 == 64 // 100.64.0.0/10 carrier-grade NAT
}
