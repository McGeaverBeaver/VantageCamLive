// Package settings reads and writes settings.env, the plain settings file the
// Windows install uses in place of Docker's environment variables.
//
// It holds the same variable names the Docker template sets (RTSP_URL is a
// secret and never lives here; YOUTUBE_WIDTH, ENCODER_PRIORITY, ADMIN_BIND
// and so on do). At start-up Load copies each line into the process
// environment unless that variable is already set, so a real environment
// variable always wins, exactly as on Docker. Docker installs normally have
// no settings.env, which leaves them unchanged.
package settings

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

// FileName is the settings file inside the config folder.
const FileName = "settings.env"

var keyRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// ValidKey says whether k is an acceptable variable name.
func ValidKey(k string) bool { return keyRE.MatchString(k) }

// Path is settings.env inside dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// parseLine returns the key and value of one KEY=value line.
func parseLine(line string) (string, string, bool) {
	line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "export ")
	k, v, ok := strings.Cut(line, "=")
	if !ok {
		return "", "", false
	}
	k = strings.TrimSpace(k)
	if !ValidKey(k) {
		return "", "", false
	}
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		v = v[1 : len(v)-1]
	}
	return k, v, true
}

// Read returns the values in dir's settings.env (empty when there is none).
func Read(dir string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(Path(dir))
	if err != nil {
		return out
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if k, v, ok := parseLine(sc.Text()); ok {
			out[k] = v
		}
	}
	return out
}

// fromFile are the variables this process took from settings.env (rather
// than from the real environment).
var (
	fromFileMu sync.Mutex
	fromFile   = map[string]bool{}
)

// FromEnvironment reports whether k is set in the real environment (a Docker
// variable, a system variable) and not by settings.env. Such a value wins at
// every start, so writing k to settings.env would not last.
func FromEnvironment(k string) bool {
	if _, ok := os.LookupEnv(k); !ok {
		return false
	}
	fromFileMu.Lock()
	defer fromFileMu.Unlock()
	return !fromFile[k]
}

// Remember is Update for settings that are applied without a restart: it
// also puts the new values into this process's environment, so everything
// that reads the environment later sees them. Variables set in the real
// environment are written to the file but left alone in the process.
func Remember(dir string, changes map[string]string) error {
	if err := Update(dir, changes); err != nil {
		return err
	}
	for k, v := range changes {
		if FromEnvironment(k) {
			continue
		}
		fromFileMu.Lock()
		if v == "" {
			_ = os.Unsetenv(k)
			delete(fromFile, k)
		} else if os.Setenv(k, v) == nil {
			fromFile[k] = true
		}
		fromFileMu.Unlock()
	}
	return nil
}

// Load copies settings.env into the environment, leaving variables that are
// already set alone. It returns the names it set.
func Load(dir string) []string {
	var set []string
	vals := Read(dir)
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := os.LookupEnv(k); ok {
			continue
		}
		if os.Setenv(k, vals[k]) == nil {
			set = append(set, k)
			fromFileMu.Lock()
			fromFile[k] = true
			fromFileMu.Unlock()
		}
	}
	return set
}

func quote(v string) string {
	if v == "" || strings.ContainsAny(v, " #\"'\t") {
		return `"` + strings.ReplaceAll(v, `"`, ``) + `"`
	}
	return v
}

// Update writes changes into settings.env, keeping comments, order and the
// lines it does not touch. An empty value removes the line, so the program
// default applies again. Values may not contain line breaks.
func Update(dir string, changes map[string]string) error {
	for k, v := range changes {
		if !ValidKey(k) {
			return fmt.Errorf("invalid setting name %q", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("%s: value may not contain line breaks", k)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	old, _ := os.ReadFile(Path(dir))
	done := map[string]bool{}
	var out []string
	if len(old) == 0 {
		out = append(out, "# VantageCam Live settings, one NAME=value per line. The setup wizard",
			"# writes this file; edit it by hand if you like, then restart the service.",
			"# Secrets (keys, passwords, the camera address) live in secrets.json, never here.")
	}
	sc := bufio.NewScanner(bytes.NewReader(old))
	for sc.Scan() {
		line := sc.Text()
		k, _, ok := parseLine(line)
		if !ok {
			out = append(out, line)
			continue
		}
		v, changed := changes[k]
		if !changed {
			out = append(out, line)
			continue
		}
		if done[k] {
			continue // drop duplicates of a key being written
		}
		done[k] = true
		if v != "" {
			out = append(out, k+"="+quote(v))
		}
	}
	keys := make([]string, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !done[k] && changes[k] != "" {
			out = append(out, k+"="+quote(changes[k]))
		}
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.WriteString(strings.Join(out, "\n") + "\n")
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp.Name())
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := atomicfile.Replace(tmp.Name(), Path(dir)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
