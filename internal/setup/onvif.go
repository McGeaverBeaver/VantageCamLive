// Package setup holds the setup wizard's helpers: ONVIF camera discovery and
// stream lookup, router port mapping (UPnP), encoder and GPU detection,
// network interfaces and place lookup. The wizard page and its routes live in
// internal/admin; everything here is plain functions that can be tested.
package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Camera is one ONVIF device that answered the discovery probe.
type Camera struct {
	Address  string   `json:"address"`  // IP
	XAddrs   []string `json:"xaddrs"`   // device service URLs
	Name     string   `json:"name"`     // from the onvif://.../name/ scope
	Hardware string   `json:"hardware"` // from the .../hardware/ scope
}

const probeTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns:w="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:dn="http://www.onvif.org/ver10/network/wsdl">
<e:Header><w:MessageID>uuid:%s</w:MessageID><w:To e:mustUnderstand="true">urn:schemas-xmlsoap-org:ws:2005:04:discovery</w:To><w:Action e:mustUnderstand="true">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</w:Action></e:Header>
<e:Body><d:Probe><d:Types>dn:NetworkVideoTransmitter</d:Types></d:Probe></e:Body></e:Envelope>`

func uuid4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

type probeMatches struct {
	Matches []struct {
		XAddrs string `xml:"XAddrs"`
		Scopes string `xml:"Scopes"`
	} `xml:"Body>ProbeMatches>ProbeMatch"`
}

// ParseProbeMatch reads one WS-Discovery answer.
func ParseProbeMatch(data []byte, from string) []Camera {
	var pm probeMatches
	if xml.Unmarshal(data, &pm) != nil {
		return nil
	}
	var out []Camera
	for _, m := range pm.Matches {
		c := Camera{Address: from}
		for _, x := range strings.Fields(m.XAddrs) {
			if u, err := url.Parse(x); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
				c.XAddrs = append(c.XAddrs, x)
			}
		}
		for _, s := range strings.Fields(m.Scopes) {
			low := strings.ToLower(s)
			val := func(prefix string) string {
				v, _ := url.PathUnescape(s[len(prefix):])
				return v
			}
			switch {
			case strings.HasPrefix(low, "onvif://www.onvif.org/name/"):
				c.Name = val("onvif://www.onvif.org/name/")
			case strings.HasPrefix(low, "onvif://www.onvif.org/hardware/"):
				c.Hardware = val("onvif://www.onvif.org/hardware/")
			}
		}
		if len(c.XAddrs) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// localIPv4s lists this machine's usable IPv4 addresses.
func localIPv4s() []net.IP {
	var out []net.IP
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
				out = append(out, n.IP.To4())
			}
		}
	}
	return out
}

// Discover sends the ONVIF probe from every network interface and collects
// answers for wait (3 s is plenty on a home network).
func Discover(ctx context.Context, wait time.Duration) ([]Camera, error) {
	dst := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 3702}
	ips := localIPv4s()
	if len(ips) == 0 {
		ips = []net.IP{nil}
	}
	var (
		mu    sync.Mutex
		found = map[string]Camera{}
		wg    sync.WaitGroup
		sent  int
	)
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	for _, ip := range ips {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
		if err != nil {
			continue
		}
		msg := fmt.Sprintf(probeTemplate, uuid4())
		if _, err := conn.WriteToUDP([]byte(msg), dst); err != nil {
			conn.Close()
			continue
		}
		sent++
		_ = conn.SetReadDeadline(deadline)
		wg.Add(1)
		go func(conn *net.UDPConn) {
			defer wg.Done()
			defer conn.Close()
			buf := make([]byte, 65535)
			for {
				n, from, err := conn.ReadFromUDP(buf)
				if err != nil {
					return
				}
				for _, c := range ParseProbeMatch(buf[:n], from.IP.String()) {
					mu.Lock()
					key := c.Address
					if old, ok := found[key]; ok {
						c.XAddrs = mergeStrings(old.XAddrs, c.XAddrs)
					}
					found[key] = c
					mu.Unlock()
				}
			}
		}(conn)
	}
	if sent == 0 {
		return nil, errors.New("could not send the discovery probe on any network")
	}
	wg.Wait()
	out := make([]Camera, 0, len(found))
	for _, c := range found {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

func mergeStrings(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------- SOAP

// ONVIF talks to one camera's device service.
type ONVIF struct {
	XAddr    string // device service URL, e.g. http://192.168.1.20/onvif/device_service
	User     string
	Password string
	HTTP     *http.Client

	offset time.Duration // camera clock minus ours, for the digest timestamp
}

func (o *ONVIF) client() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return &http.Client{Timeout: 8 * time.Second}
}

// securityHeader is the WS-Security UsernameToken with a password digest:
// Base64(SHA1(nonce + created + password)).
func securityHeader(user, pass string, now time.Time) string {
	if user == "" {
		return ""
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	created := now.UTC().Format("2006-01-02T15:04:05.000Z")
	h := sha1.New()
	h.Write(nonce)
	h.Write([]byte(created))
	h.Write([]byte(pass))
	digest := base64.StdEncoding.EncodeToString(h.Sum(nil))
	var b bytes.Buffer
	b.WriteString(`<Security s:mustUnderstand="1" xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"><UsernameToken><Username>`)
	_ = xml.EscapeText(&b, []byte(user))
	b.WriteString(`</Username><Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">`)
	b.WriteString(digest)
	b.WriteString(`</Password><Nonce EncodingType="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary">`)
	b.WriteString(base64.StdEncoding.EncodeToString(nonce))
	b.WriteString(`</Nonce><Created xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">`)
	b.WriteString(created)
	b.WriteString(`</Created></UsernameToken></Security>`)
	return b.String()
}

// ErrONVIFAuth means the camera refused the user name or password.
var ErrONVIFAuth = errors.New("the camera refused the user name or password")

type soapFault struct {
	Reason string `xml:"Body>Fault>Reason>Text"`
	Code   string `xml:"Body>Fault>Code>Subcode>Value"`
}

func (o *ONVIF) call(ctx context.Context, endpoint, body string, auth bool, out any) error {
	header := ""
	if auth {
		header = securityHeader(o.User, o.Password, time.Now().Add(o.offset))
	}
	env := `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Header>` +
		header + `</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(env))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", `application/soap+xml; charset=utf-8`)
	resp, err := o.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != 200 {
		var f soapFault
		_ = xml.Unmarshal(data, &f)
		low := strings.ToLower(f.Code + " " + f.Reason)
		if resp.StatusCode == 401 || strings.Contains(low, "notauthorized") || strings.Contains(low, "auth") || strings.Contains(low, "sender not authorized") {
			return ErrONVIFAuth
		}
		if f.Reason != "" {
			return fmt.Errorf("camera answered: %s", strings.TrimSpace(f.Reason))
		}
		return fmt.Errorf("camera answered HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return xml.Unmarshal(data, out)
}

type dateTimeResp struct {
	UTC struct {
		Date struct{ Year, Month, Day int }     `xml:"Date"`
		Time struct{ Hour, Minute, Second int } `xml:"Time"`
	} `xml:"Body>GetSystemDateAndTimeResponse>SystemDateAndTime>UTCDateTime"`
}

// syncClock reads the camera's clock so the digest timestamp matches it
// (cameras with a wrong clock reject a correct password otherwise).
func (o *ONVIF) syncClock(ctx context.Context) {
	var r dateTimeResp
	if o.call(ctx, o.XAddr, `<GetSystemDateAndTime xmlns="http://www.onvif.org/ver10/device/wsdl"/>`, false, &r) != nil {
		return
	}
	d, t := r.UTC.Date, r.UTC.Time
	if d.Year < 2000 {
		return
	}
	cam := time.Date(d.Year, time.Month(d.Month), d.Day, t.Hour, t.Minute, t.Second, 0, time.UTC)
	o.offset = time.Until(cam)
}

// DeviceInfo is the camera's maker and model.
type DeviceInfo struct {
	Manufacturer string `xml:"Manufacturer" json:"manufacturer"`
	Model        string `xml:"Model" json:"model"`
	Firmware     string `xml:"FirmwareVersion" json:"firmware"`
}

// Profile is one media profile with its stream address.
type Profile struct {
	Token    string `json:"token"`
	Name     string `json:"name"`
	Encoding string `json:"encoding"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FPS      int    `json:"fps"`
	RTSP     string `json:"rtsp"` // with the credentials inserted
}

type capsResp struct {
	Media string `xml:"Body>GetCapabilitiesResponse>Capabilities>Media>XAddr"`
}

type profilesResp struct {
	Profiles []struct {
		Token string `xml:"token,attr"`
		Name  string `xml:"Name"`
		Video struct {
			Encoding   string `xml:"Encoding"`
			Resolution struct {
				Width  int `xml:"Width"`
				Height int `xml:"Height"`
			} `xml:"Resolution"`
			Rate struct {
				FPS int `xml:"FrameRateLimit"`
			} `xml:"RateControl"`
		} `xml:"VideoEncoderConfiguration"`
	} `xml:"Body>GetProfilesResponse>Profiles"`
}

type streamResp struct {
	URI string `xml:"Body>GetStreamUriResponse>MediaUri>Uri"`
}

type infoResp struct {
	Info DeviceInfo `xml:"Body>GetDeviceInformationResponse"`
}

// WithCredentials puts user and password into an rtsp:// address.
func WithCredentials(raw, user, pass string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return raw
	}
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	return u.String()
}

// Streams logs in, reads the device information and lists every profile
// with its RTSP address, main stream (largest picture) first.
func (o *ONVIF) Streams(ctx context.Context) (DeviceInfo, []Profile, error) {
	o.syncClock(ctx)
	var info infoResp
	_ = o.call(ctx, o.XAddr, `<GetDeviceInformation xmlns="http://www.onvif.org/ver10/device/wsdl"/>`, true, &info)
	var caps capsResp
	if err := o.call(ctx, o.XAddr, `<GetCapabilities xmlns="http://www.onvif.org/ver10/device/wsdl"><Category>Media</Category></GetCapabilities>`, true, &caps); err != nil {
		return info.Info, nil, err
	}
	media := strings.TrimSpace(caps.Media)
	if media == "" {
		return info.Info, nil, errors.New("the camera did not report a media service")
	}
	media = sameHost(media, o.XAddr)
	var pr profilesResp
	if err := o.call(ctx, media, `<GetProfiles xmlns="http://www.onvif.org/ver10/media/wsdl"/>`, true, &pr); err != nil {
		return info.Info, nil, err
	}
	var out []Profile
	for _, p := range pr.Profiles {
		var sr streamResp
		body := `<GetStreamUri xmlns="http://www.onvif.org/ver10/media/wsdl"><StreamSetup>` +
			`<Stream xmlns="http://www.onvif.org/ver10/schema">RTP-Unicast</Stream>` +
			`<Transport xmlns="http://www.onvif.org/ver10/schema"><Protocol>RTSP</Protocol></Transport>` +
			`</StreamSetup><ProfileToken>` + xmlEscape(p.Token) + `</ProfileToken></GetStreamUri>`
		if err := o.call(ctx, media, body, true, &sr); err != nil || strings.TrimSpace(sr.URI) == "" {
			continue
		}
		out = append(out, Profile{
			Token: p.Token, Name: p.Name, Encoding: p.Video.Encoding,
			Width: p.Video.Resolution.Width, Height: p.Video.Resolution.Height, FPS: p.Video.Rate.FPS,
			RTSP: WithCredentials(sameHost(strings.TrimSpace(sr.URI), o.XAddr), o.User, o.Password),
		})
	}
	if len(out) == 0 {
		return info.Info, nil, errors.New("the camera listed no RTSP streams")
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Width*out[i].Height > out[j].Width*out[j].Height })
	return info.Info, out, nil
}

// sameHost replaces an address the camera reports for itself (often its
// internal or a wrong IP behind NAT) with the host we actually reached.
func sameHost(reported, reached string) string {
	r, err1 := url.Parse(reported)
	h, err2 := url.Parse(reached)
	if err1 != nil || err2 != nil || r.Host == "" {
		return reported
	}
	if r.Hostname() != h.Hostname() {
		port := r.Port()
		if port != "" {
			r.Host = net.JoinHostPort(h.Hostname(), port)
		} else {
			r.Host = h.Hostname()
		}
	}
	return r.String()
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
