// Package homeassistant is the Home Assistant connector, a port of ha_bridge.py.
//
// Reads: it subscribes to Home Assistant's websocket for state_changed events
// and keeps a small cache of the entities that matter (people, trackers,
// helpers, binary sensors) in ha_state.json for the presence rules and the
// admin page. If the websocket cannot be used, it polls the REST API instead.
//
// Writes: it fires <prefix>_<type> and <prefix>_event into Home Assistant's
// event bus for everything the event timeline records. Nothing is replayed on
// start. The files and their shapes are the same as the Python version's.
package homeassistant

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

// Cadences, the same as the Python connector's.
const (
	TickSeconds     = 30 * time.Second // presence re-evaluation with no HA traffic
	RestPoll        = 10 * time.Second // fallback cadence without the websocket
	EventPoll       = 2 * time.Second  // how often new timeline events are forwarded
	RequestTimeout  = 10 * time.Second
	DefaultPrefix   = "vantagecam"
	defaultDomains  = "person,device_tracker,zone,input_boolean,binary_sensor,calendar,schedule,switch,input_select"
	maxMessageBytes = 16 * 1024 * 1024
)

// Config is the connector's settings.
type Config struct {
	URL         string
	Token       string
	VerifyTLS   bool
	Events      bool
	EventPrefix string
	Domains     []string
}

// ConfigFromEnv reads HA_URL, HA_VERIFY_TLS, HA_EVENTS, HA_EVENT_PREFIX and
// HA_DOMAINS; the token comes from the secrets store.
func ConfigFromEnv(token string) Config { return configFrom(os.LookupEnv, token) }

func configFrom(lookup func(string) (string, bool), token string) Config {
	or := func(k, def string) string {
		if v, ok := lookup(k); ok {
			return v
		}
		return def
	}
	c := Config{
		URL:         strings.TrimRight(strings.TrimSpace(or("HA_URL", "")), "/"),
		Token:       strings.TrimSpace(token),
		VerifyTLS:   strings.ToLower(or("HA_VERIFY_TLS", "true")) != "false",
		Events:      strings.ToLower(or("HA_EVENTS", "true")) != "false",
		EventPrefix: strings.TrimSpace(or("HA_EVENT_PREFIX", DefaultPrefix)),
	}
	if c.EventPrefix == "" {
		c.EventPrefix = DefaultPrefix
	}
	for _, d := range strings.Split(or("HA_DOMAINS", defaultDomains), ",") {
		if d = strings.TrimSpace(d); d != "" {
			c.Domains = append(c.Domains, d)
		}
	}
	return c
}

// Configured is true when both the URL and the token are set.
func (c Config) Configured() bool { return c.URL != "" && c.Token != "" }

// Entity is one cached entity in ha_state.json.
type Entity struct {
	State   any `json:"state"`
	Name    any `json:"name"`
	Changed any `json:"changed"`
}

// Status is ha_status.json.
type Status struct {
	Configured  bool     `json:"configured"`
	Connected   bool     `json:"connected"`
	Mode        *string  `json:"mode"`
	HAVersion   any      `json:"ha_version"`
	Error       string   `json:"error"`
	LastEvent   *float64 `json:"last_event"`
	EntityCount int      `json:"entity_count"`
	EventsSent  int      `json:"events_sent"`
	Since       *float64 `json:"since"`
}

func unix(t time.Time) *float64 {
	v := float64(t.UnixNano()) / 1e9
	return &v
}

// Bridge is the running connector.
type Bridge struct {
	Cfg    Config
	Dir    string
	Events *events.Log
	// Tick re-evaluates the presence rules; a panic is logged, never fatal.
	Tick func()
	Logf func(string)
	Now  func() time.Time
	// HTTP is used for REST calls; nil builds one from Cfg.
	HTTP *http.Client

	mu       sync.Mutex
	entities map[string]Entity
	status   Status
	dirty    bool

	lastTS float64
	seen   map[[3]string]bool
	order  [][3]string
}

func (b *Bridge) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bridge) log(msg string) {
	if b.Logf != nil {
		b.Logf("[HA] " + msg)
	}
}

// StateFile and StatusFile are the cache files the admin page and presence read.
func (b *Bridge) StateFile() string  { return filepath.Join(b.Dir, "ha_state.json") }
func (b *Bridge) StatusFile() string { return filepath.Join(b.Dir, "ha_status.json") }

func (b *Bridge) init() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entities == nil {
		b.entities = map[string]Entity{}
		b.status = Status{Configured: b.Cfg.Configured()}
		b.seen = map[[3]string]bool{}
		b.lastTS = float64(b.now().UnixNano()) / 1e9 // do not replay history
	}
}

func (b *Bridge) wanted(eid string) bool {
	dom, _, _ := strings.Cut(eid, ".")
	for _, d := range b.Cfg.Domains {
		if d == dom {
			return true
		}
	}
	return false
}

func slim(s map[string]any) Entity {
	attrs, _ := s["attributes"].(map[string]any)
	name := attrs["friendly_name"]
	if !truthy(name) {
		name = s["entity_id"]
	}
	return Entity{State: s["state"], Name: name, Changed: s["last_changed"]}
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case float64:
		return x != 0
	case json.Number:
		return x.String() != "0" && x.String() != "0.0"
	}
	return true
}

// LoadAll replaces the cache with a full state dump.
func (b *Bridge) LoadAll(states []map[string]any) {
	b.init()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entities = map[string]Entity{}
	for _, s := range states {
		eid, _ := s["entity_id"].(string)
		if b.wanted(eid) {
			b.entities[eid] = slim(s)
		}
	}
	b.status.EntityCount = len(b.entities)
	b.dirty = true
}

// Update applies one new_state; false when it is not an entity worth caching.
func (b *Bridge) Update(newState map[string]any) bool {
	if len(newState) == 0 {
		return false
	}
	eid, _ := newState["entity_id"].(string)
	if !b.wanted(eid) {
		return false
	}
	b.init()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entities[eid] = slim(newState)
	b.status.EntityCount = len(b.entities)
	b.status.LastEvent = unix(b.now())
	b.dirty = true
	return true
}

func (b *Bridge) setStatus(f func(*Status)) {
	b.init()
	b.mu.Lock()
	f(&b.status)
	b.dirty = true
	b.mu.Unlock()
}

// Status returns a copy of the current status.
func (b *Bridge) Status() Status {
	b.init()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}

// Flush writes both cache files when anything changed, or always with force.
func (b *Bridge) Flush(force bool) {
	b.init()
	b.mu.Lock()
	if !b.dirty && !force {
		b.mu.Unlock()
		return
	}
	ents := make(map[string]Entity, len(b.entities))
	for k, v := range b.entities {
		ents[k] = v
	}
	st := b.status
	b.dirty = false
	b.mu.Unlock()
	state, _ := json.Marshal(map[string]any{"updated": *unix(b.now()), "entities": ents})
	status, _ := json.Marshal(st)
	if err := render.WriteFileAtomic(b.StateFile(), state); err != nil {
		b.log("cannot write cache: " + err.Error())
		return
	}
	if err := render.WriteFileAtomic(b.StatusFile(), status); err != nil {
		b.log("cannot write cache: " + err.Error())
	}
}

func (b *Bridge) tickSafely(reason string) {
	if b.Tick == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			b.log(fmt.Sprintf("presence tick failed (%s): %v", reason, r))
		}
	}()
	b.Tick()
}

// ---------------------------------------------------------------- REST

// HTTPError is a non-2xx answer from Home Assistant.
type HTTPError struct{ Code int }

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP Error %d", e.Code) }

func (b *Bridge) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return clientFor(b.Cfg)
}

func clientFor(c Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if strings.HasPrefix(c.URL, "https") && !c.VerifyTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // the user asked for it
	}
	return &http.Client{Timeout: RequestTimeout, Transport: tr}
}

// REST makes one authenticated call; data != nil makes it a POST.
func REST(ctx context.Context, hc *http.Client, c Config, path string, data any) (map[string]any, []any, error) {
	var body io.Reader
	method := http.MethodGet
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return nil, nil, err
		}
		body, method = bytes.NewReader(raw), http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMessageBytes))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, nil, &HTTPError{resp.StatusCode}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, nil, err
	}
	switch x := v.(type) {
	case map[string]any:
		return x, nil, nil
	case []any:
		return nil, x, nil
	}
	return map[string]any{}, nil, nil
}

func (b *Bridge) rest(ctx context.Context, path string, data any) (map[string]any, []any, error) {
	return REST(ctx, b.client(), b.Cfg, path, data)
}

// TestResult is what the admin page's Test button shows.
type TestResult struct {
	OK      bool
	Message string
	Version string
}

// TestConnection checks the URL and token, the same way the Python one does.
func TestConnection(ctx context.Context, c Config, hc *http.Client) TestResult {
	if !c.Configured() {
		return TestResult{Message: "HA_URL and HA_TOKEN are not both set"}
	}
	if hc == nil {
		hc = clientFor(c)
	}
	info, _, err := REST(ctx, hc, c, "/api/", nil)
	var cfg map[string]any
	if err == nil {
		cfg, _, err = REST(ctx, hc, c, "/api/config", nil)
	}
	var he *HTTPError
	switch {
	case errors.As(err, &he) && he.Code == 401:
		return TestResult{Message: "Home Assistant rejected the token (401). Create a new long-lived token."}
	case errors.As(err, &he):
		return TestResult{Message: fmt.Sprintf("Home Assistant answered HTTP %d", he.Code)}
	case err != nil:
		return TestResult{Message: fmt.Sprintf("cannot reach %s: %s", c.URL, reason(err))}
	}
	msg, _ := info["message"].(string)
	if msg == "" {
		msg = "API running."
	}
	ver, _ := cfg["version"].(string)
	return TestResult{OK: true, Message: msg, Version: ver}
}

func reason(err error) string {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Err != nil {
		return oe.Err.Error()
	}
	return err.Error()
}

// ---------------------------------------------------------------- events out

// ForwardNew fires every timeline event newer than the last one sent.
func (b *Bridge) ForwardNew(ctx context.Context) {
	b.init()
	if !b.Cfg.Events || b.Events == nil || !b.Status().Connected {
		return
	}
	recent := b.Events.Read(50, int64(b.lastTS), nil)
	for i := len(recent) - 1; i >= 0; i-- { // oldest first
		ev := recent[i]
		key := [3]string{fmt.Sprint(ev.TS), ev.Type, ev.Msg}
		if b.seen[key] {
			continue
		}
		etype := ev.Type
		if etype == "" {
			etype = "event"
		}
		payload := map[string]any{"type": etype, "level": ev.Level, "message": ev.Msg, "ts": ev.TS}
		_, _, err := b.rest(ctx, "/api/events/"+b.Cfg.EventPrefix+"_"+etype, payload)
		if err == nil {
			_, _, err = b.rest(ctx, "/api/events/"+b.Cfg.EventPrefix+"_event", payload)
		}
		if err != nil {
			b.log(fmt.Sprintf("could not fire %s_%s: %v", b.Cfg.EventPrefix, etype, err))
			return // try again next pass
		}
		b.setStatus(func(s *Status) { s.EventsSent++ })
		b.Flush(false) // the counter is shown in the admin page
		b.seen[key] = true
		b.order = append(b.order, key)
		if ts := float64(ev.TS); ts > b.lastTS {
			b.lastTS = ts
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

func (b *Bridge) runForwarder(ctx context.Context) {
	t := time.NewTicker(EventPoll)
	defer t.Stop()
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					b.log(fmt.Sprintf("event forward error: %v", r))
				}
			}()
			b.ForwardNew(ctx)
		}()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---------------------------------------------------------------- websocket

// ErrRejected means Home Assistant refused the token.
var ErrRejected = errors.New("Home Assistant rejected the token - create a new long-lived token")

func wsURL(u string) string {
	if strings.HasPrefix(u, "https://") {
		u = "wss://" + strings.TrimPrefix(u, "https://")
	} else if strings.HasPrefix(u, "http://") {
		u = "ws://" + strings.TrimPrefix(u, "http://")
	}
	return u + "/api/websocket"
}

type wsMsg struct {
	ID        int             `json:"id"`
	Type      string          `json:"type"`
	Success   *bool           `json:"success"`
	Result    json.RawMessage `json:"result"`
	Error     any             `json:"error"`
	HAVersion any             `json:"ha_version"`
	Event     struct {
		Data struct {
			NewState map[string]any `json:"new_state"`
		} `json:"data"`
	} `json:"event"`
}

func (b *Bridge) websocketSession(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hc := *b.client()
	hc.Timeout = 0 // the dial context bounds the handshake; the session runs on
	dctx, dcancel := context.WithTimeout(ctx, RequestTimeout)
	conn, _, err := websocket.Dial(dctx, wsURL(b.Cfg.URL), &websocket.DialOptions{HTTPClient: &hc})
	dcancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxMessageBytes)

	read := func() (wsMsg, error) {
		var m wsMsg
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return m, err
		}
		return m, json.Unmarshal(raw, &m)
	}
	send := func(v any) error {
		raw, _ := json.Marshal(v)
		wctx, wcancel := context.WithTimeout(ctx, RequestTimeout)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, raw)
	}

	hello, err := read()
	if err != nil {
		return err
	}
	if hello.Type != "auth_required" {
		return fmt.Errorf("unexpected greeting: %s", hello.Type)
	}
	if err := send(map[string]any{"type": "auth", "access_token": b.Cfg.Token}); err != nil {
		return err
	}
	reply, err := read()
	if err != nil {
		return err
	}
	if reply.Type != "auth_ok" {
		return ErrRejected
	}
	mode := "websocket"
	b.setStatus(func(s *Status) {
		s.Connected, s.Mode, s.Error, s.HAVersion, s.Since = true, &mode, "", reply.HAVersion, unix(b.now())
	})
	b.Flush(false)
	b.log(fmt.Sprintf("connected to %s (HA %v), websocket", b.Cfg.URL, reply.HAVersion))

	if err := send(map[string]any{"id": 1, "type": "get_states"}); err != nil {
		return err
	}
	if err := send(map[string]any{"id": 2, "type": "subscribe_events", "event_type": "state_changed"}); err != nil {
		return err
	}

	// Pings keep a half-open connection from hanging forever.
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 20*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil && ctx.Err() == nil {
					cancel()
					return
				}
			}
		}
	}()

	msgs := make(chan wsMsg)
	errc := make(chan error, 1)
	go func() {
		for {
			m, err := read()
			if err != nil {
				errc <- err
				return
			}
			select {
			case msgs <- m:
			case <-ctx.Done():
				return
			}
		}
	}()

	lastTick := b.now()
	timer := time.NewTimer(TickSeconds)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			return err
		case m := <-msgs:
			switch {
			case m.ID == 1 && m.Type == "result":
				var states []map[string]any
				_ = json.Unmarshal(m.Result, &states)
				b.LoadAll(states)
				b.Flush(false)
				b.log(fmt.Sprintf("cached %d entities", b.Status().EntityCount))
				b.tickSafely("initial states")
			case m.Type == "event":
				if b.Update(m.Event.Data.NewState) {
					b.Flush(false)
					b.tickSafely("state change")
				}
			case m.Type == "result" && m.Success != nil && !*m.Success:
				b.log(fmt.Sprintf("HA refused request %d: %v", m.ID, m.Error))
			}
		case <-timer.C:
		}
		if b.now().Sub(lastTick) >= TickSeconds {
			lastTick = b.now()
			b.tickSafely("periodic")
			b.Flush(false)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(TickSeconds - b.now().Sub(lastTick))
	}
}

func short(err error, n int) string {
	s := err.Error()
	if len(s) > n {
		s = s[:n]
	}
	return s
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (b *Bridge) disconnected(err error) {
	b.setStatus(func(s *Status) { s.Connected, s.Error = false, short(err, 200) })
	b.Flush(true)
}

// runWebsocket keeps a websocket session up. It returns true when the
// websocket cannot be used at all and REST polling should take over.
func (b *Bridge) runWebsocket(ctx context.Context) bool {
	delay := 2 * time.Second
	everConnected := false
	failures := 0
	for ctx.Err() == nil {
		err := b.websocketSession(ctx)
		if ctx.Err() != nil {
			return false
		}
		if b.Status().Connected {
			everConnected, failures, delay = true, 0, 2*time.Second
		}
		if errors.Is(err, ErrRejected) {
			b.disconnected(err)
			b.log(err.Error() + " - retrying in 60s")
			if !sleep(ctx, 60*time.Second) {
				return false
			}
			continue
		}
		if err == nil {
			err = errors.New("connection closed")
		}
		b.disconnected(err)
		// A proxy that refuses the upgrade gets REST polling instead, as the
		// Python version does when the websockets library is missing.
		failures++
		if !everConnected && failures >= 3 && restWorks(ctx, b) {
			return true
		}
		b.log(fmt.Sprintf("websocket lost (%s) - reconnecting in %ds", short(err, 120), int(delay/time.Second)))
		if !sleep(ctx, delay) {
			return false
		}
		delay = min(delay*2, 60*time.Second)
	}
	return false
}

func restWorks(ctx context.Context, b *Bridge) bool {
	_, _, err := b.rest(ctx, "/api/", nil)
	return err == nil
}

// ---------------------------------------------------------------- REST fallback

// PollOnce is one REST poll: cache every state, then tick presence.
func (b *Bridge) PollOnce(ctx context.Context) error {
	_, list, err := b.rest(ctx, "/api/states", nil)
	if err != nil {
		return err
	}
	first := !b.Status().Connected
	states := make([]map[string]any, 0, len(list))
	for _, v := range list {
		if m, ok := v.(map[string]any); ok {
			states = append(states, m)
		}
	}
	b.LoadAll(states)
	if first {
		cfg, _, _ := b.rest(ctx, "/api/config", nil)
		mode := "rest"
		ver := cfg["version"]
		b.setStatus(func(s *Status) {
			s.Connected, s.Mode, s.Error, s.HAVersion, s.Since = true, &mode, "", ver, unix(b.now())
		})
		b.log(fmt.Sprintf("connected to %s (HA %v), REST polling", b.Cfg.URL, ver))
	}
	b.setStatus(func(s *Status) { s.LastEvent = unix(b.now()) })
	b.Flush(false)
	b.tickSafely("rest poll")
	return nil
}

func (b *Bridge) runREST(ctx context.Context) {
	b.log(fmt.Sprintf("websocket unavailable - polling the REST API instead (every %ds)", int(RestPoll/time.Second)))
	delay := RestPoll
	for ctx.Err() == nil {
		if err := b.PollOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			b.disconnected(err)
			b.log(fmt.Sprintf("REST poll failed (%s) - retrying in %ds", short(err, 120), int(delay/time.Second)))
			delay = min(delay*2, 120*time.Second)
		} else {
			delay = RestPoll
		}
		if !sleep(ctx, delay) {
			return
		}
	}
}

// ---------------------------------------------------------------- main

// Run starts the connector and blocks until ctx is done. Without a URL and
// token it writes a "not configured" status and returns at once.
func (b *Bridge) Run(ctx context.Context) {
	b.init()
	if !b.Cfg.Configured() {
		b.log("HA_URL / HA_TOKEN not set - connector disabled")
		b.Flush(true)
		return
	}
	b.Flush(true)
	if b.Cfg.Events {
		go b.runForwarder(ctx)
	}
	if b.runWebsocket(ctx) {
		b.setStatus(func(s *Status) { s.Connected = false })
		b.runREST(ctx)
	}
}
