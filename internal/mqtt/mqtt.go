// Package mqtt drives the program bus from Home Assistant, Node-RED or anything
// else that speaks MQTT. It is a port of mqtt_bridge.py.
//
// It publishes Home Assistant discovery, so the install appears as a device
// with an "Away" switch, a "Scene" selector, an "On Air" sensor, health binary
// sensors and a timeline event entity. Topics, payloads and the node id are the
// same as the Python bridge's, so an existing Home Assistant setup keeps its
// entities. With MQTT_HOST unset the bridge never starts.
package mqtt

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
)

// Cadences, the same as the Python bridge's.
const (
	PollEvery         = time.Second
	HealthEvery       = 5 * time.Second
	CameraProbeEvery  = 30 * time.Second
	connackWait       = 10 * time.Second
	keepAlive         = 45 * time.Second
	maxConnectBackoff = 60 * time.Second
)

// TimelineTypes is every type the timeline can record; HA's event entity
// needs the list up front.
var TimelineTypes = []string{"boot", "encoder_start", "encoder_fail", "camera_down", "camera_up",
	"fallback_enter", "fallback_exit", "operator_stop", "operator_start",
	"audio", "program", "visibility", "sponsor", "schedule", "presence"}

// HealthKeys are the health binary sensors, in publishing order.
var HealthKeys = []string{"camera_reachable", "encoder_running", "broadcasting", "fallback_active"}

// Config is the bridge's settings.
type Config struct {
	Host, User, Pass string
	Port             int
	Prefix           string
	DiscoveryPrefix  string
	Discovery        bool
	TLS              bool
	DeviceName       string
	NodeID           string
}

// ConfigFromEnv reads the MQTT_* variables; the password comes from secrets.
func ConfigFromEnv(pass string) Config {
	host, _ := os.Hostname()
	return configFrom(os.LookupEnv, pass, host)
}

var nonID = regexp.MustCompile(`[^a-z0-9_]`)

func configFrom(lookup func(string) (string, bool), pass, hostname string) Config {
	or := func(k, def string) string {
		if v, ok := lookup(k); ok {
			return v
		}
		return def
	}
	c := Config{
		Host:            strings.TrimSpace(or("MQTT_HOST", "")),
		User:            strings.TrimSpace(or("MQTT_USER", "")),
		Pass:            pass,
		Port:            1883,
		Prefix:          strings.Trim(strings.TrimSpace(or("MQTT_PREFIX", "vantagecam")), "/"),
		DiscoveryPrefix: strings.Trim(strings.TrimSpace(or("MQTT_DISCOVERY_PREFIX", "homeassistant")), "/"),
		Discovery:       strings.ToLower(or("MQTT_DISCOVERY", "true")) != "false",
		TLS:             strings.ToLower(or("MQTT_TLS", "false")) == "true",
		DeviceName:      strings.TrimSpace(or("MQTT_DEVICE_NAME", "")),
	}
	if p, err := strconv.Atoi(strings.TrimSpace(or("MQTT_PORT", ""))); err == nil && p > 0 {
		c.Port = p
	}
	if c.Prefix == "" {
		c.Prefix = "vantagecam"
	}
	if c.DiscoveryPrefix == "" {
		c.DiscoveryPrefix = "homeassistant"
	}
	if c.DeviceName == "" {
		loc := strings.TrimSpace(or("WEATHER_LOCATION", ""))
		if loc == "" {
			loc = "VantageCam"
		}
		c.DeviceName = loc + " Live"
	}
	// A stable per-install id so Home Assistant keeps the same device.
	id := []rune(nonID.ReplaceAllString(strings.ToLower(c.Prefix+"_"+hostname), "_"))
	if len(id) > 48 {
		id = id[:48]
	}
	c.NodeID = string(id)
	return c
}

// Configured is true when a broker host is set.
func (c Config) Configured() bool { return c.Host != "" }

// Topics.
func (c Config) Availability() string { return c.Prefix + "/availability" }
func (c Config) ProgramState() string { return c.Prefix + "/program/state" }
func (c Config) ProgramSet() string   { return c.Prefix + "/program/set" }
func (c Config) SceneState() string   { return c.Prefix + "/scene/state" }
func (c Config) SceneSet() string     { return c.Prefix + "/scene/set" }
func (c Config) OnAirState() string   { return c.Prefix + "/on_air/state" }
func (c Config) Timeline() string     { return c.Prefix + "/timeline/event" }
func (c Config) HealthTopic(k string) string {
	return c.Prefix + "/" + k + "/state"
}

// Message is one (topic, payload) pair.
type Message struct {
	Topic   string
	Payload map[string]any
}

// Discovery describes the entities to Home Assistant.
func (c Config) DiscoveryMessages(v scenes.View) []Message {
	names := make([]string, 0, len(v.Scenes))
	for _, s := range v.Scenes {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	avail := []map[string]any{{"topic": c.Availability(), "payload_available": "online",
		"payload_not_available": "offline"}}
	device := map[string]any{"identifiers": []string{c.NodeID}, "name": c.DeviceName,
		"manufacturer": "VantageCam", "model": "VantageCam Live"}
	d := c.DiscoveryPrefix
	msgs := []Message{
		{d + "/switch/" + c.NodeID + "/away/config", map[string]any{
			"name": "Away", "unique_id": c.NodeID + "_away",
			"command_topic": c.ProgramSet(), "state_topic": c.ProgramState(),
			// program/state carries "live" or a scene id; anything but live is away
			"value_template": "{{ 'OFF' if value == 'live' else 'ON' }}",
			"payload_on":     "away", "payload_off": "live", "state_on": "ON", "state_off": "OFF",
			"icon": "mdi:television-pause", "availability": avail, "device": device}},
		{d + "/select/" + c.NodeID + "/scene/config", map[string]any{
			"name": "Scene", "unique_id": c.NodeID + "_scene",
			"command_topic": c.SceneSet(), "state_topic": c.SceneState(),
			"options": append([]string{"Camera"}, names...),
			"icon":    "mdi:playlist-play", "availability": avail, "device": device}},
		{d + "/sensor/" + c.NodeID + "/on_air/config", map[string]any{
			"name": "On Air", "unique_id": c.NodeID + "_on_air", "state_topic": c.OnAirState(),
			"icon": "mdi:broadcast", "availability": avail, "device": device}},
	}
	for _, h := range []struct{ key, name, class, icon string }{
		{"camera_reachable", "Camera reachable", "connectivity", "mdi:cctv"},
		{"encoder_running", "Encoder running", "running", "mdi:video-input-component"},
		{"broadcasting", "Broadcasting", "running", "mdi:broadcast"},
		{"fallback_active", "Technical difficulties card", "problem", "mdi:alert"},
	} {
		msgs = append(msgs, Message{d + "/binary_sensor/" + c.NodeID + "/" + h.key + "/config", map[string]any{
			"name": h.name, "unique_id": c.NodeID + "_" + h.key,
			"state_topic": c.HealthTopic(h.key), "payload_on": "ON", "payload_off": "OFF",
			"device_class": h.class, "icon": h.icon, "availability": avail, "device": device}})
	}
	msgs = append(msgs, Message{d + "/event/" + c.NodeID + "/timeline/config", map[string]any{
		"name": "Timeline", "unique_id": c.NodeID + "_timeline",
		"state_topic": c.Timeline(), "event_types": TimelineTypes,
		"icon": "mdi:timeline-clock", "availability": avail, "device": device}})
	return msgs
}

// SceneIDForName maps a display name from the HA select back to a scene id.
func SceneIDForName(name string, v scenes.View) string {
	name = strings.TrimSpace(name)
	low := strings.ToLower(name)
	if low == "camera" || low == "live" {
		return "live"
	}
	ids := make([]string, 0, len(v.Scenes))
	for id := range v.Scenes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if strings.ToLower(v.Scenes[id].Name) == low {
			return id
		}
	}
	return low // allow raw ids too
}

// ---------------------------------------------------------------- health

// Health is the four binary sensors; nil means "say nothing".
type Health map[string]*bool

// RTSPHostPort pulls host and port out of an RTSP URL (554 by default).
func RTSPHostPort(u string) (string, int) {
	if u == "" {
		return "", 0
	}
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if i := strings.LastIndex(u, "@"); i >= 0 {
		u = u[i+1:]
	}
	hp, _, _ := strings.Cut(u, "/")
	if strings.Contains(hp, ":") && !strings.HasPrefix(hp, "[") {
		i := strings.LastIndex(hp, ":")
		host, port := hp[:i], hp[i+1:]
		if p, err := strconv.Atoi(port); err == nil && isDigits(port) {
			return host, p
		}
		return host, 554
	}
	return hp, 554
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// CameraProbe checks TCP reachability of the camera at most every 30 seconds.
type CameraProbe struct {
	URL  func() string
	Dial func(addr string) error
	mu   sync.Mutex
	at   time.Time
	ok   *bool
}

// Reachable is nil when no camera is configured.
func (p *CameraProbe) Reachable(now time.Time) *bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ok != nil && now.Sub(p.at) < CameraProbeEvery {
		return p.ok
	}
	host, port := "", 0
	if p.URL != nil {
		host, port = RTSPHostPort(p.URL())
	}
	var ok *bool
	if host != "" {
		dial := p.Dial
		if dial == nil {
			dial = func(addr string) error {
				c, err := net.DialTimeout("tcp", addr, 3*time.Second)
				if err == nil {
					c.Close()
				}
				return err
			}
		}
		v := dial(net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))) == nil
		ok = &v
	}
	p.at, p.ok = now, ok
	return ok
}

// ---------------------------------------------------------------- the bridge

// Publisher is the broker connection as the bridge sees it.
type Publisher interface {
	Publish(topic string, qos byte, retain bool, payload string)
}

// Bridge mirrors the program bus to MQTT and takes commands from it.
type Bridge struct {
	Cfg    Config
	Scenes *scenes.Library
	Events *events.Log
	// Health reports the encoder and camera; nil publishes no health.
	Health func() Health
	Logf   func(string)
	Now    func() time.Time

	mu            sync.Mutex
	pub           Publisher
	connected     bool
	lastPublished *[2]string
	lastSceneSig  string
	lastHealth    Health
	lastHealthAt  time.Time
	timelineSince float64
	seen          map[[3]string]bool
	order         [][3]string
	started       bool
}

func (b *Bridge) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bridge) log(msg string) {
	if b.Logf != nil {
		b.Logf("[MQTT] " + msg)
	}
}

func (b *Bridge) start() {
	if !b.started {
		b.started = true
		b.timelineSince = float64(b.now().UnixNano()) / 1e9 // only what happens from now on
		b.seen = map[[3]string]bool{}
	}
}

func (b *Bridge) publishJSON(topic string, v any, retain bool) {
	raw, _ := json.Marshal(v)
	b.pub.Publish(topic, 1, retain, string(raw))
}

// OnConnect is called on every (re)connect.
func (b *Bridge) OnConnect(p Publisher) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.start()
	b.pub = p
	b.log(fmt.Sprintf("connected to %s:%d as '%s'", b.Cfg.Host, b.Cfg.Port, b.Cfg.Prefix))
	p.Publish(b.Cfg.Availability(), 1, true, "online")
	b.lastSceneSig, b.lastPublished, b.lastHealth = "", nil, Health{} // force a full republish
	b.connected = true
}

// OnDisconnect marks the link down until the next OnConnect.
func (b *Bridge) OnDisconnect(err error) {
	b.mu.Lock()
	b.connected = false
	b.mu.Unlock()
	b.log(fmt.Sprintf("disconnected from broker (%v) - reconnecting", err))
}

// OnMessage handles program/set and scene/set. Broker payloads are untrusted:
// Take only ever accepts "live" or a known scene id.
func (b *Bridge) OnMessage(topic, payload string) {
	payload = strings.TrimSpace(strings.ToValidUTF8(payload, "\uFFFD"))
	if payload == "" {
		return
	}
	target := payload
	if topic == b.Cfg.SceneSet() {
		target = SceneIDForName(payload, b.Scenes.View())
	}
	src := fmt.Sprintf("%s <- '%s'", topic, truncRunes(payload, 40))
	v := b.applyTarget(target, src)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pub != nil {
		b.publishState(v, true)
	}
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func (b *Bridge) applyTarget(target, source string) scenes.View {
	resolved := b.Scenes.Resolve(target)
	ok, msg, v := b.Scenes.Take(resolved)
	if !ok {
		b.log(fmt.Sprintf("%s: ignored '%s' - %s", source, target, msg))
		return v
	}
	b.log(source + ": " + msg)
	if b.Events != nil {
		level := "warn"
		if v.Program == "live" {
			level = "info"
		}
		b.Events.Record("program", fmt.Sprintf("On air: %s (MQTT)", v.ProgramName), level)
	}
	return v
}

func (b *Bridge) publishState(v scenes.View, force bool) {
	sig := [2]string{v.Program, v.ProgramName}
	if !force && b.lastPublished != nil && *b.lastPublished == sig {
		return
	}
	shown := v.ProgramName
	if v.Program == "live" {
		shown = "Camera"
	}
	b.pub.Publish(b.Cfg.ProgramState(), 1, true, v.Program)
	b.pub.Publish(b.Cfg.SceneState(), 1, true, shown)
	b.pub.Publish(b.Cfg.OnAirState(), 1, true, shown)
	b.lastPublished = &sig
}

func (b *Bridge) maybeRepublishDiscovery(v scenes.View) {
	ids := make([]string, 0, len(v.Scenes))
	for id, s := range v.Scenes {
		ids = append(ids, id+"\x00"+s.Name)
	}
	sort.Strings(ids)
	sig := strings.Join(ids, "\x01") + "\x02"
	if sig == b.lastSceneSig {
		return
	}
	b.lastSceneSig = sig
	if !b.Cfg.Discovery {
		return
	}
	for _, m := range b.Cfg.DiscoveryMessages(v) {
		b.publishJSON(m.Topic, m.Payload, true)
	}
	b.log(fmt.Sprintf("published Home Assistant discovery for '%s' (%d scenes)", b.Cfg.DeviceName, len(v.Scenes)))
}

func (b *Bridge) publishHealth() {
	if b.Health == nil || b.now().Sub(b.lastHealthAt) < HealthEvery {
		return
	}
	b.lastHealthAt = b.now()
	h := b.Health()
	for _, k := range HealthKeys {
		v := h[k]
		if v == nil {
			continue // camera not configured: say nothing
		}
		if old := b.lastHealth[k]; old == nil || *old != *v {
			s := "OFF"
			if *v {
				s = "ON"
			}
			b.pub.Publish(b.Cfg.HealthTopic(k), 1, true, s)
		}
	}
	b.lastHealth = h
}

func (b *Bridge) publishTimeline() {
	if b.Events == nil {
		return
	}
	recent := b.Events.Read(50, int64(b.timelineSince), nil)
	for i := len(recent) - 1; i >= 0; i-- {
		ev := recent[i]
		key := [3]string{strconv.FormatInt(ev.TS, 10), ev.Type, ev.Msg}
		if b.seen[key] {
			continue
		}
		etype := "boot"
		for _, t := range TimelineTypes {
			if t == ev.Type {
				etype = t
			}
		}
		b.publishJSON(b.Cfg.Timeline(), map[string]any{"event_type": etype, "level": ev.Level,
			"message": ev.Msg, "ts": ev.TS}, false)
		b.seen[key] = true
		b.order = append(b.order, key)
		if ts := float64(ev.TS); ts > b.timelineSince {
			b.timelineSince = ts
		}
	}
	if len(b.order) > 500 {
		b.order = append([][3]string(nil), b.order[len(b.order)-200:]...)
		b.seen = map[[3]string]bool{}
		for _, k := range b.order {
			b.seen[k] = true
		}
	}
}

// Poll is one pass of the main loop; a panic is logged, never fatal.
func (b *Bridge) Poll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			b.log(fmt.Sprintf("poll error: %v", r))
		}
	}()
	if !b.connected || b.pub == nil {
		return
	}
	v := b.Scenes.View()
	b.maybeRepublishDiscovery(v)
	b.publishState(v, false)
	b.publishHealth()
	b.publishTimeline()
}

// ---------------------------------------------------------------- broker link

type pahoPub struct{ c paho.Client }

func (p pahoPub) Publish(topic string, qos byte, retain bool, payload string) {
	p.c.Publish(topic, qos, retain, payload)
}

// Run connects to the broker and blocks until ctx is done.
func (b *Bridge) Run(ctx context.Context) {
	if !b.Cfg.Configured() {
		b.log("MQTT_HOST not set - bridge disabled")
		return
	}
	b.mu.Lock()
	b.start()
	b.mu.Unlock()
	c := b.Cfg
	b.log(fmt.Sprintf("topics: %s (set) / %s (state) / %s (scene) / %s (availability)",
		c.ProgramSet(), c.ProgramState(), c.SceneSet(), c.Availability()))
	scheme := "tcp"
	if c.TLS {
		scheme = "ssl"
	}
	opts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))).
		SetClientID(fmt.Sprintf("%s_%d", c.NodeID, b.now().Unix()%100000)).
		SetKeepAlive(keepAlive).
		SetWill(c.Availability(), "offline", 1, true).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(maxConnectBackoff).
		SetOrderMatters(false)
	if c.User != "" {
		opts.SetUsername(c.User).SetPassword(c.Pass)
	}
	if c.TLS {
		opts.SetTLSConfig(&tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12})
	}
	opts.SetOnConnectHandler(func(cl paho.Client) {
		cl.SubscribeMultiple(map[string]byte{c.ProgramSet(): 1, c.SceneSet(): 1}, func(_ paho.Client, m paho.Message) {
			b.OnMessage(m.Topic(), string(m.Payload()))
		})
		b.OnConnect(pahoPub{cl})
	})
	opts.SetConnectionLostHandler(func(_ paho.Client, err error) { b.OnDisconnect(err) })
	client := paho.NewClient(opts)

	delay := 2 * time.Second
	for {
		tok := client.Connect()
		if tok.WaitTimeout(connackWait) && tok.Error() == nil {
			break
		}
		err := tok.Error()
		if err == nil {
			err = fmt.Errorf("no answer in %s", connackWait)
		}
		b.log(fmt.Sprintf("cannot reach %s:%d (%v) - retrying in %ds", c.Host, c.Port, err, int(delay/time.Second)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, maxConnectBackoff)
	}

	t := time.NewTicker(PollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			client.Publish(c.Availability(), 1, true, "offline").WaitTimeout(2 * time.Second)
			client.Disconnect(250)
			return
		case <-t.C:
			b.Poll()
		}
	}
}
