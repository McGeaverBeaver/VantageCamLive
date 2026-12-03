// Package secrets is the VantageCam Live secrets store, a port of
// secrets_store.py that reads and writes the same secrets.json, so an
// existing Docker install carries over unchanged.
//
// Every credential is read through this package, never straight from the
// environment. Lookup order for each secret:
//
//  1. <ENV>_FILE          path to a file holding the value (Docker/Compose
//     secrets convention, e.g. YOUTUBE_KEY_FILE)
//  2. /run/secrets/<name> Docker secret with the store name
//  3. secrets.json        the app's own store (owner-only), written by the
//     migration below and by the WebUI "Replace" button
//  4. <ENV>               plain environment variable, legacy fallback only
//
// Values are never printed. Only names and masked forms leave this package
// through Describe.
package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
)

// Kind says how a secret is validated and masked.
type Kind string

const (
	KindRTSPURL  Kind = "rtsp_url"
	KindKey      Kind = "key"
	KindRTMPList Kind = "rtmp_list"
	KindPassword Kind = "password"
	KindToken    Kind = "token"
	KindURL      Kind = "url"
)

// Spec describes one secret.
type Spec struct {
	Name    string // key in secrets.json
	Env     string // legacy environment variable
	Label   string // shown in the WebUI
	Kind    Kind
	Applies string // encoder | immediate | container: when a change takes effect
}

// Specs lists every secret, in WebUI order. Same names as secrets_store.py.
var Specs = []Spec{
	{"rtsp_source", "RTSP_SOURCE", "Camera RTSP URL", KindRTSPURL, "encoder"},
	{"youtube_key", "YOUTUBE_KEY", "YouTube stream key", KindKey, "encoder"},
	{"youtube_vertical_key", "YOUTUBE_VERTICAL_KEY", "Vertical (9:16) stream key", KindKey, "encoder"},
	{"simulcast_urls", "SIMULCAST_URLS", "Simulcast URLs (with keys)", KindRTMPList, "encoder"},
	{"admin_pass", "ADMIN_PASS", "Admin WebUI / RTSP output password", KindPassword, "immediate"},
	{"youtube_client_secret", "YOUTUBE_CLIENT_SECRET", "YouTube OAuth client secret", KindToken, "container"},
	{"youtube_refresh_token", "YOUTUBE_REFRESH_TOKEN", "YouTube OAuth refresh token", KindToken, "container"},
	{"ha_token", "HA_TOKEN", "Home Assistant token", KindToken, "container"},
	{"mqtt_pass", "MQTT_PASS", "MQTT password", KindPassword, "container"},
	{"audio_api_key", "AUDIO_API_KEY", "Audio API key", KindToken, "container"},
	{"discord_webhook_url", "DISCORD_WEBHOOK_URL", "Discord webhook URL", KindURL, "container"},
	{"gemini_api_key", "GEMINI_API_KEY", "Google Gemini API key (Lake Facts)", KindKey, "immediate"},
}

func specFor(name string) (Spec, bool) {
	for _, s := range Specs {
		if s.Name == name {
			return s, true
		}
	}
	return Spec{}, false
}

// ErrUnknown is returned for a name that is not in Specs.
var ErrUnknown = errors.New("unknown secret")

type fileData struct {
	Version         int               `json:"version"`
	Secrets         map[string]string `json:"secrets"`
	EnvFingerprints map[string]string `json:"env_fingerprints"`
}

// Store reads and writes one secrets.json.
type Store struct {
	File      string // path of secrets.json
	DockerDir string // /run/secrets, or "" for none
	Getenv    func(string) string
	LookupEnv func(string) (string, bool)
	// NoGeneratedPassword leaves admin_pass empty on a fresh install, for
	// the Windows setup wizard, which asks for one instead.
	NoGeneratedPassword bool

	mu    sync.Mutex
	stamp string
	data  *fileData
}

// Default is the store at the standard location, honouring
// VANTAGECAM_SECRETS_FILE and VANTAGECAM_DOCKER_SECRETS_DIR like the Python.
func Default() *Store {
	file := os.Getenv("VANTAGECAM_SECRETS_FILE")
	if file == "" {
		file = paths.Config("secrets.json")
	}
	return &Store{File: file, DockerDir: paths.DockerSecretsDir()}
}

// RegisterRedaction makes redact.Redact mask this store's current values.
func (s *Store) RegisterRedaction() {
	redact.SetLiteralSource(func() (string, []string) { return s.Stamp(), s.LiteralValues() })
}

func (s *Store) getenv(k string) string {
	if s.Getenv != nil {
		return s.Getenv(k)
	}
	return os.Getenv(k)
}

// Stamp changes whenever secrets.json changes ("" when it does not exist).
func (s *Store) Stamp() string {
	st, err := os.Stat(s.File)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(st.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(st.Size(), 10)
}

func empty() *fileData {
	return &fileData{Version: 1, Secrets: map[string]string{}, EnvFingerprints: map[string]string{}}
}

func (s *Store) load() *fileData {
	s.mu.Lock()
	defer s.mu.Unlock()
	stamp := s.Stamp()
	if stamp != "" && stamp == s.stamp && s.data != nil {
		return s.data
	}
	data := empty()
	if stamp != "" {
		if raw, err := os.ReadFile(s.File); err == nil {
			var parsed struct {
				Secrets         map[string]any `json:"secrets"`
				EnvFingerprints map[string]any `json:"env_fingerprints"`
			}
			if json.Unmarshal(raw, &parsed) == nil {
				for k, v := range parsed.Secrets {
					if str, ok := v.(string); ok {
						if _, known := specFor(k); known {
							data.Secrets[k] = str
						}
					}
				}
				for k, v := range parsed.EnvFingerprints {
					if str, ok := v.(string); ok {
						data.EnvFingerprints[k] = str
					}
				}
			}
		}
	}
	s.stamp, s.data = stamp, data
	return data
}

func (s *Store) copyData() *fileData {
	d := s.load()
	out := empty()
	for k, v := range d.Secrets {
		out.Secrets[k] = v
	}
	for k, v := range d.EnvFingerprints {
		out.EnvFingerprints[k] = v
	}
	return out
}

// save writes atomically, owner-only from the first byte.
func (s *Store) save(d *fileData) error {
	dir := filepath.Dir(s.File)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	f, err := os.CreateTemp(dir, ".secrets.*.tmp") // 0600 on Unix from creation
	if err != nil {
		return err
	}
	tmp := f.Name()
	fail := func(e error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return e
	}
	if err := restrictFile(f); err != nil {
		return fail(err)
	}
	if _, err := f.Write(body); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, s.File); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.mu.Lock()
	s.stamp, s.data = "", nil
	s.mu.Unlock()
	return nil
}

// EnsurePermissions re-tightens the store if someone loosened it. It reports
// whether it changed anything.
func (s *Store) EnsurePermissions() bool { return tightenPath(s.File) }

func fingerprint(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func readSecretFile(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimRight(string(b), "\r\n"), true
}

func (s *Store) dockerSecret(sp Spec) (string, string, bool) {
	if p := strings.TrimSpace(s.getenv(sp.Env + "_FILE")); p != "" {
		if v, ok := readSecretFile(p); ok {
			return v, "file:" + sp.Env + "_FILE", true
		}
	}
	if s.DockerDir != "" {
		if v, ok := readSecretFile(filepath.Join(s.DockerDir, sp.Name)); ok {
			return v, "docker_secret", true
		}
	}
	return "", "", false
}

// Lookup returns a secret's value ("" when unset) and where it came from:
// docker_secret | file:<ENV>_FILE | store | environment | unset.
func (s *Store) Lookup(name string) (string, string) {
	sp, ok := specFor(name)
	if !ok {
		return "", "unset"
	}
	if v, src, ok := s.dockerSecret(sp); ok {
		return v, src
	}
	if v, ok := s.load().Secrets[name]; ok {
		return v, "store"
	}
	if v := s.getenv(sp.Env); v != "" {
		return v, "environment"
	}
	return "", "unset"
}

// Get returns a secret's value, or "" when unset.
func (s *Store) Get(name string) string {
	v, _ := s.Lookup(name)
	return v
}

// LiteralValues lists every secret string worth masking verbatim in logs,
// including the password inside a camera URL and each simulcast key.
func (s *Store) LiteralValues() []string {
	var out []string
	for _, sp := range Specs {
		v := s.Get(sp.Name)
		if v == "" {
			continue
		}
		out = append(out, v)
		switch sp.Kind {
		case KindRTSPURL:
			if _, pw := URLCredentials(v); pw != "" {
				out = append(out, pw)
			}
		case KindRTMPList:
			for _, u := range SplitURLList(v) {
				out = append(out, u)
				if p, ok := RTMPSplit(u); ok && p.Playpath != "" {
					out = append(out, p.Playpath)
				}
			}
		case KindURL:
			if strings.Contains(v, "/") {
				t := strings.TrimRight(v, "/")
				if tail := t[strings.LastIndex(t, "/")+1:]; tail != "" {
					out = append(out, tail)
				}
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// URL helpers (no values are ever logged)
// ---------------------------------------------------------------------------

// SplitURLList splits a comma-separated list, dropping blanks.
func SplitURLList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// URLCredentials returns (user, password) from scheme://user:pass@host/...,
// splitting on the LAST '@' so an '@' inside the password is kept.
func URLCredentials(u string) (string, string) {
	i := strings.Index(u, "://")
	if u == "" || i < 0 {
		return "", ""
	}
	rest := u[i+3:]
	authority := rest
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		authority = rest[:j]
	}
	if !strings.Contains(authority, "@") {
		// A password containing '/' puts the '@' after the first '/'.
		k := strings.LastIndex(rest, "@")
		if k <= 0 {
			return "", ""
		}
		authority = rest[:k] + "@"
	}
	userinfo := authority[:strings.LastIndex(authority, "@")]
	user, pw, _ := strings.Cut(userinfo, ":")
	return user, pw
}

// RTSPHostPort returns the camera host and port for TCP health checks.
func RTSPHostPort(u string) (string, int) {
	i := strings.Index(u, "://")
	if u == "" || i < 0 {
		return "", 554
	}
	hostport := u[i+3:]
	if k := strings.LastIndex(hostport, "@"); k >= 0 {
		hostport = hostport[k+1:]
	}
	if k := strings.IndexByte(hostport, '/'); k >= 0 {
		hostport = hostport[:k]
	}
	var host, port string
	switch {
	case strings.HasPrefix(hostport, "["):
		h, rest, _ := strings.Cut(hostport[1:], "]")
		host = h
		if strings.HasPrefix(rest, ":") {
			port = rest[1:]
		}
	case strings.Contains(hostport, ":"):
		k := strings.LastIndex(hostport, ":")
		host, port = hostport[:k], hostport[k+1:]
	default:
		host = hostport
	}
	if n, err := strconv.Atoi(port); err == nil && isDigits(port) {
		return host, n
	}
	return host, 554
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// RTMPParts is an RTMP(S) publish URL split the way FFmpeg splits it.
type RTMPParts struct {
	Scheme, Host string
	Port         int
	App          string
	Playpath     string // the stream key, with any query string
}

// RTMPSplit splits an rtmp:// or rtmps:// URL. ok is false unless it has a
// host, an application and a stream name.
func RTMPSplit(raw string) (RTMPParts, bool) {
	raw = strings.TrimSpace(raw)
	i := strings.Index(raw, "://")
	if i < 0 {
		return RTMPParts{}, false
	}
	scheme := strings.ToLower(raw[:i])
	if scheme != "rtmp" && scheme != "rtmps" {
		return RTMPParts{}, false
	}
	rest := raw[i+3:]
	netloc, path := rest, ""
	if k := strings.IndexAny(rest, "/?#"); k >= 0 {
		netloc, path = rest[:k], rest[k:]
	}
	path = strings.SplitN(path, "#", 2)[0]
	if k := strings.LastIndex(netloc, "@"); k >= 0 {
		netloc = netloc[k+1:]
	}
	host, portStr := netloc, ""
	if strings.HasPrefix(netloc, "[") {
		h, r, _ := strings.Cut(netloc[1:], "]")
		host = h
		if strings.HasPrefix(r, ":") {
			portStr = r[1:]
		}
	} else if k := strings.LastIndex(netloc, ":"); k >= 0 {
		host, portStr = netloc[:k], netloc[k+1:]
	}
	host = strings.ToLower(host)
	port := 1935
	if scheme == "rtmps" {
		port = 443
	}
	if portStr != "" {
		n, err := strconv.Atoi(portStr)
		if err != nil || !isDigits(portStr) || n < 0 || n > 65535 {
			return RTMPParts{}, false
		}
		if n != 0 {
			port = n
		}
	}
	path = strings.TrimLeft(path, "/")
	app, playpath, _ := strings.Cut(path, "/")
	if q := strings.Index(app, "?"); q >= 0 {
		// "rtmp://h/app?x" has no stream name at all
		return RTMPParts{}, false
	}
	if host == "" || app == "" || playpath == "" {
		return RTMPParts{}, false
	}
	return RTMPParts{scheme, host, port, app, playpath}, true
}

// YouTubeTarget joins the ingest URL and the stream key.
func YouTubeTarget(youtubeURL, key string) string {
	if youtubeURL == "" {
		youtubeURL = "rtmp://a.rtmp.youtube.com/live2"
	}
	return strings.TrimRight(youtubeURL, "/") + "/" + key
}

// ---------------------------------------------------------------------------
// Masked view (the only form the WebUI and API ever see)
// ---------------------------------------------------------------------------

// Masked returns the display form of a value for the named secret.
func Masked(name, value string) string {
	if value == "" {
		return ""
	}
	sp, _ := specFor(name)
	switch sp.Kind {
	case KindRTSPURL:
		if strings.Contains(value, "@") {
			return redact.MaskRTSPURL(value)
		}
		return value
	case KindRTMPList:
		parts := []string{}
		for _, u := range SplitURLList(value) {
			parts = append(parts, redact.MaskRTMPURL(u))
		}
		return strings.Join(parts, ", ")
	case KindURL:
		i := strings.Index(value, "://")
		if i < 0 {
			return "://" + "/••••"
		}
		host := value[i+3:]
		if k := strings.IndexAny(host, "/?#"); k >= 0 {
			host = host[:k]
		}
		if k := strings.LastIndex(host, "@"); k >= 0 {
			host = host[k+1:]
		}
		if k := strings.LastIndex(host, ":"); k >= 0 && !strings.HasSuffix(host, "]") {
			host = host[:k]
		}
		return strings.ToLower(value[:i]) + "://" + strings.ToLower(host) + "/••••"
	}
	return fmt.Sprintf("•••••••• (%d chars)", len([]rune(value)))
}

// Status is the public view of one secret.
type Status struct {
	Name        string `json:"name"`
	Env         string `json:"env"`
	Label       string `json:"label"`
	Kind        Kind   `json:"kind"`
	Applies     string `json:"applies"`
	Set         bool   `json:"set"`
	Masked      string `json:"masked"`
	Source      string `json:"source"`
	Editable    bool   `json:"editable"`
	EnvStillSet bool   `json:"env_still_set"`
}

// Describe returns every secret's status. It never contains a value.
func (s *Store) Describe() []Status {
	out := make([]Status, 0, len(Specs))
	for _, sp := range Specs {
		v, src := s.Lookup(sp.Name)
		out = append(out, Status{
			Name: sp.Name, Env: sp.Env, Label: sp.Label, Kind: sp.Kind, Applies: sp.Applies,
			Set: v != "", Masked: Masked(sp.Name, v), Source: src,
			Editable:    src == "store" || src == "environment" || src == "unset",
			EnvStillSet: s.getenv(sp.Env) != "",
		})
	}
	return out
}

// Validate returns an error message, or "" when the value is acceptable.
// It never echoes the value.
func Validate(name, value string) string {
	sp, ok := specFor(name)
	if !ok {
		return "unknown secret"
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return "contains a line break or NUL character"
	}
	if value != strings.TrimSpace(value) {
		return "has leading or trailing whitespace"
	}
	if value == "" {
		return ""
	}
	low := strings.ToLower(value)
	switch sp.Kind {
	case KindRTSPURL:
		if !strings.HasPrefix(low, "rtsp://") && !strings.HasPrefix(low, "rtsps://") {
			return "must start with rtsp:// or rtsps://"
		}
		if h, _ := RTSPHostPort(value); h == "" {
			return "has no host"
		}
	case KindRTMPList:
		for _, u := range SplitURLList(value) {
			if _, ok := RTMPSplit(u); !ok {
				return "every entry must be a complete rtmp:// or rtmps:// URL including its stream key"
			}
		}
	case KindKey:
		if strings.IndexFunc(value, unicode.IsSpace) >= 0 {
			return "contains whitespace"
		}
	case KindURL:
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return "must start with https://"
		}
	}
	return ""
}

// Set replaces (or clears, with "") one secret in secrets.json.
func (s *Store) Set(name, value string) error {
	if _, ok := specFor(name); !ok {
		return ErrUnknown
	}
	if msg := Validate(name, value); msg != "" {
		return errors.New(msg)
	}
	d := s.copyData()
	d.Secrets[name] = value
	return s.save(d)
}

// ---------------------------------------------------------------------------
// Migration
// ---------------------------------------------------------------------------

// needsStore: a camera URL without credentials is not a secret.
func needsStore(sp Spec, value string) bool {
	if sp.Kind == KindRTSPURL {
		u, p := URLCredentials(value)
		return u != "" || p != ""
	}
	return true
}

// Migrate copies secrets still passed as plain environment variables into
// secrets.json and generates an admin password on a fresh install. It returns
// the environment variables the caller should clear before starting child
// processes. ok is false when the store could not be written; callers then
// keep the environment as the fallback.
func (s *Store) Migrate(log func(string)) (ok bool, unset []string) {
	if log == nil {
		log = func(string) {}
	}
	d := s.copyData()
	changed := false
	toUnset := map[string]bool{}
	for _, sp := range Specs {
		envVal := s.getenv(sp.Env)
		if envVal == "" {
			continue
		}
		if _, _, found := s.dockerSecret(sp); found {
			toUnset[sp.Env] = true
			continue
		}
		if !needsStore(sp, envVal) {
			continue
		}
		fp := fingerprint(envVal)
		toUnset[sp.Env] = true
		stored, have := d.Secrets[sp.Name]
		switch {
		case !have:
			d.Secrets[sp.Name] = envVal
			d.EnvFingerprints[sp.Name] = fp
			changed = true
			log(fmt.Sprintf("[Secrets] Migrated %s from the container environment into the secrets store.", sp.Env))
		case d.EnvFingerprints[sp.Name] != fp:
			if stored != envVal {
				log(fmt.Sprintf("[Secrets] %s changed in the container environment - taking the new value into the secrets store.", sp.Env))
			}
			d.Secrets[sp.Name] = envVal
			d.EnvFingerprints[sp.Name] = fp
			changed = true
		}
	}
	if changed {
		if err := s.save(d); err != nil {
			log(fmt.Sprintf("[Secrets] ERROR: could not write %s (%v). Secrets stay in the environment for now.", s.File, err))
			return false, nil
		}
	}
	if s.Get("admin_pass") == "" && !s.NoGeneratedPassword {
		// Fresh install with no password anywhere: generate one rather than
		// asking for it somewhere visible. The log says where, never what.
		pw, err := RandomPassword()
		if err == nil {
			err = s.Set("admin_pass", pw)
		}
		if err != nil {
			log(fmt.Sprintf("[Secrets] Could not generate an admin password (%v).", err))
		} else {
			log(fmt.Sprintf("[Secrets] No admin password was set - generated one into %s (\"admin_pass\"). "+
				"Read it on the host, log in to the WebUI as ADMIN_USER, and change it under Settings -> Secrets.", s.File))
		}
	}
	s.EnsurePermissions()
	for k := range toUnset {
		unset = append(unset, k)
	}
	sort.Strings(unset)
	if len(unset) > 0 {
		log("[Secrets] WARNING: these secrets are still set as container variables and stay " +
			"visible in 'docker inspect' and the Unraid template until you remove them: " + strings.Join(unset, ", "))
		log("[Secrets] They are now kept in " + s.File + " (owner-only); delete the " +
			"variables from the template (or compose file) and restart the container.")
	}
	return true, unset
}

// RandomPassword returns 24 URL-safe characters (like Python's token_urlsafe(18)).
func RandomPassword() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// SummaryLines is the CLI status listing.
func (s *Store) SummaryLines() []string {
	var out []string
	for _, st := range s.Describe() {
		state := "(not set)"
		if st.Set {
			state = st.Masked
		}
		out = append(out, fmt.Sprintf("  %-24s %-14s %s", st.Name, st.Source, state))
	}
	return out
}
