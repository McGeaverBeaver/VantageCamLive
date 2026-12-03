package setup

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

const probeMatch = `<?xml version="1.0" encoding="UTF-8"?>
<SOAP-ENV:Envelope xmlns:SOAP-ENV="http://www.w3.org/2003/05/soap-envelope" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery">
<SOAP-ENV:Body><d:ProbeMatches><d:ProbeMatch>
<d:Scopes>onvif://www.onvif.org/type/video_encoder onvif://www.onvif.org/name/Lake%20Cam onvif://www.onvif.org/hardware/DS-2CD2387G2</d:Scopes>
<d:XAddrs>http://192.168.1.64/onvif/device_service http://[fe80::1]/onvif/device_service</d:XAddrs>
</d:ProbeMatch></d:ProbeMatches></SOAP-ENV:Body></SOAP-ENV:Envelope>`

func TestParseProbeMatch(t *testing.T) {
	got := ParseProbeMatch([]byte(probeMatch), "192.168.1.64")
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	c := got[0]
	if c.Name != "Lake Cam" || c.Hardware != "DS-2CD2387G2" || len(c.XAddrs) != 2 || c.XAddrs[0] != "http://192.168.1.64/onvif/device_service" {
		t.Fatalf("camera %+v", c)
	}
	if ParseProbeMatch([]byte("not xml"), "x") != nil {
		t.Fatal("garbage parsed")
	}
}

var digestRE = regexp.MustCompile(`PasswordDigest">([^<]+)</Password><Nonce[^>]*>([^<]+)</Nonce><Created[^>]*>([^<]+)</Created>`)

// fakeCamera answers the ONVIF calls the wizard makes and checks the digest.
func fakeCamera(t *testing.T, user, pass string) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b := string(body)
		reply := func(inner string) {
			_, _ = io.WriteString(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tt="http://www.onvif.org/ver10/schema" xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Body>`+inner+`</s:Body></s:Envelope>`)
		}
		if strings.Contains(b, "GetSystemDateAndTime") {
			reply(`<tds:GetSystemDateAndTimeResponse><tds:SystemDateAndTime><tt:UTCDateTime><tt:Time><tt:Hour>10</tt:Hour><tt:Minute>0</tt:Minute><tt:Second>0</tt:Second></tt:Time><tt:Date><tt:Year>2026</tt:Year><tt:Month>12</tt:Month><tt:Day>3</tt:Day></tt:Date></tt:UTCDateTime></tds:SystemDateAndTime></tds:GetSystemDateAndTimeResponse>`)
			return
		}
		m := digestRE.FindStringSubmatch(b)
		ok := false
		if m != nil && strings.Contains(b, "<Username>"+user+"</Username>") {
			nonce, _ := base64.StdEncoding.DecodeString(m[2])
			h := sha1.New()
			h.Write(nonce)
			h.Write([]byte(m[3]))
			h.Write([]byte(pass))
			ok = base64.StdEncoding.EncodeToString(h.Sum(nil)) == m[1]
		}
		if !ok {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:ter="http://www.onvif.org/ver10/error"><s:Body><s:Fault><s:Code><s:Value>s:Sender</s:Value><s:Subcode><s:Value>ter:NotAuthorized</s:Value></s:Subcode></s:Code><s:Reason><s:Text>Sender not Authorized</s:Text></s:Reason></s:Fault></s:Body></s:Envelope>`)
			return
		}
		switch {
		case strings.Contains(b, "GetDeviceInformation"):
			reply(`<tds:GetDeviceInformationResponse><tds:Manufacturer>HIKVISION</tds:Manufacturer><tds:Model>DS-2CD2387G2</tds:Model><tds:FirmwareVersion>V5.7</tds:FirmwareVersion></tds:GetDeviceInformationResponse>`)
		case strings.Contains(b, "GetCapabilities"):
			// The camera reports a wrong internal address; the wizard keeps
			// the host it actually reached.
			reply(`<tds:GetCapabilitiesResponse><tds:Capabilities><tt:Media><tt:XAddr>http://10.9.9.9:` + srv.URL[strings.LastIndex(srv.URL, ":")+1:] + `/onvif/Media</tt:XAddr></tt:Media></tds:Capabilities></tds:GetCapabilitiesResponse>`)
		case strings.Contains(b, "GetProfiles"):
			reply(`<trt:GetProfilesResponse><trt:Profiles token="sub"><tt:Name>Sub</tt:Name><tt:VideoEncoderConfiguration><tt:Encoding>H264</tt:Encoding><tt:Resolution><tt:Width>640</tt:Width><tt:Height>360</tt:Height></tt:Resolution><tt:RateControl><tt:FrameRateLimit>15</tt:FrameRateLimit></tt:RateControl></tt:VideoEncoderConfiguration></trt:Profiles><trt:Profiles token="main"><tt:Name>Main</tt:Name><tt:VideoEncoderConfiguration><tt:Encoding>H264</tt:Encoding><tt:Resolution><tt:Width>3840</tt:Width><tt:Height>2160</tt:Height></tt:Resolution><tt:RateControl><tt:FrameRateLimit>30</tt:FrameRateLimit></tt:RateControl></tt:VideoEncoderConfiguration></trt:Profiles></trt:GetProfilesResponse>`)
		case strings.Contains(b, "GetStreamUri"):
			tok := "main"
			if strings.Contains(b, "<ProfileToken>sub</ProfileToken>") {
				tok = "sub"
			}
			reply(`<trt:GetStreamUriResponse><trt:MediaUri><tt:Uri>rtsp://10.9.9.9:554/Streaming/` + tok + `</tt:Uri></trt:MediaUri></trt:GetStreamUriResponse>`)
		default:
			w.WriteHeader(500)
		}
	}))
	return srv
}

func TestONVIFStreams(t *testing.T) {
	srv := fakeCamera(t, "admin", "p@ss:w/rd")
	defer srv.Close()
	o := &ONVIF{XAddr: srv.URL + "/onvif/device_service", User: "admin", Password: "p@ss:w/rd"}
	info, profiles, err := o.Streams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Manufacturer != "HIKVISION" || len(profiles) != 2 {
		t.Fatalf("info %+v profiles %+v", info, profiles)
	}
	main := profiles[0]
	if main.Token != "main" || main.Width != 3840 || main.FPS != 30 {
		t.Fatalf("main first: %+v", main)
	}
	if main.RTSP != "rtsp://admin:p%40ss%3Aw%2Frd@127.0.0.1:554/Streaming/main" {
		t.Fatalf("rtsp %q", main.RTSP)
	}
	bad := &ONVIF{XAddr: srv.URL + "/onvif/device_service", User: "admin", Password: "wrong"}
	if _, _, err := bad.Streams(context.Background()); err != ErrONVIFAuth {
		t.Fatalf("wrong password: %v", err)
	}
}

const gatewayXML = `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">
<device><friendlyName>Home Router</friendlyName><deviceList><device><deviceList><device>
<serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType>
<controlURL>/ctl/IPConn</controlURL></service></serviceList></device></deviceList></device></deviceList></device></root>`

func TestRouterMapping(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Header.Get("SOAPAction"))
		if r.URL.Path != "/ctl/IPConn" {
			w.WriteHeader(404)
			return
		}
		if strings.Contains(r.Header.Get("SOAPAction"), "GetExternalIPAddress") {
			_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetExternalIPAddressResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"><NewExternalIPAddress>203.0.113.7</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`)
			return
		}
		if !strings.Contains(string(body), "<NewInternalClient>192.168.1.50</NewInternalClient>") ||
			!strings.Contains(string(body), "<NewExternalPort>9999</NewExternalPort>") {
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail><UPnPError><errorCode>718</errorCode><errorDescription>ConflictInMappingEntry</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`)
			return
		}
	}))
	defer srv.Close()
	r, err := ParseGatewayDescription([]byte(gatewayXML), srv.URL+"/desc.xml")
	if err != nil {
		t.Fatal(err)
	}
	if r.ControlURL != srv.URL+"/ctl/IPConn" || r.Name != "Home Router" {
		t.Fatalf("router %+v", r)
	}
	r.LocalIP = "192.168.1.50"
	ip, err := r.ExternalIP(context.Background())
	if err != nil || ip != "203.0.113.7" {
		t.Fatalf("ip %q %v", ip, err)
	}
	if err := r.AddPortMapping(context.Background(), 9999); err != nil {
		t.Fatal(err)
	}
	err = r.AddPortMapping(context.Background(), 1234)
	if err == nil || !strings.Contains(err.Error(), "718") {
		t.Fatalf("conflict: %v", err)
	}
	if calls[0] != `"urn:schemas-upnp-org:service:WANIPConnection:1#GetExternalIPAddress"` {
		t.Fatalf("soap action %q", calls[0])
	}
}

func TestIsPrivateIPv4(t *testing.T) {
	for ip, want := range map[string]bool{"192.168.1.1": true, "10.0.0.1": true, "100.72.1.1": true, "203.0.113.7": false, "8.8.8.8": false} {
		if IsPrivateIPv4(ip) != want {
			t.Errorf("%s: want %v", ip, want)
		}
	}
}

func TestRecommendAndArgs(t *testing.T) {
	got := Recommend([]EncoderResult{{Backend: "nvenc"}, {Backend: "qsv", OK: true}, {Backend: "x264", OK: true}})
	if got != "qsv,x264" {
		t.Fatalf("recommend %q", got)
	}
	if Recommend(nil) != "x264" {
		t.Fatal("empty should be x264")
	}
	args := strings.Join(TestArgs(pipeline.Settings{Backend: pipeline.X264}, 2560, 1440, 30, 4), " ")
	if !strings.Contains(args, "testsrc2=s=2560x1440:r=30 -t 4") || !strings.Contains(args, "libx264") {
		t.Fatalf("args %s", args)
	}
}

func TestParseProbe(t *testing.T) {
	var c CameraTest
	ok := ParseProbe([]byte(`{"streams":[{"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"avg_frame_rate":"0/0","r_frame_rate":"30000/1001"},{"codec_type":"audio","codec_name":"aac"}]}`), &c)
	if !ok || c.Codec != "hevc" || c.Width != 3840 || c.FPS != 29.97 || !c.Audio {
		t.Fatalf("%+v", c)
	}
}

func TestVendorAndAbbrev(t *testing.T) {
	if VendorOf("NVIDIA GeForce RTX 3060") != "nvidia" || VendorOf("Intel(R) UHD Graphics 770") != "intel" || VendorOf("0x1002") != "amd" {
		t.Fatal("vendor")
	}
	if !abbrevMatch("Ontario", "on") || !abbrevMatch("New York", "ny") || abbrevMatch("Quebec", "on") {
		t.Fatal("abbrev")
	}
}
