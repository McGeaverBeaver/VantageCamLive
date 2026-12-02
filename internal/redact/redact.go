// Package redact is the one redaction helper for VantageCam Live, a port of
// redact.py.
//
// Everything that can reach a person (logs, FFmpeg's stderr, events, state
// files, API responses, error text) goes through Redact before it is written
// or sent. Two layers:
//
//  1. Pattern masking, which works for values the app has never seen:
//     rtsp://user:pass@host/path       -> rtsp://***:***@host/path
//     rtmps://host/live2/KEY           -> rtmps://host/live2/****
//     .../api/webhooks/ID/TOKEN        -> .../api/webhooks/****
//     Authorization: Bearer TOKEN      -> Authorization: Bearer ****
//     ?refresh_token=X&client_secret=Y -> ?refresh_token=****&client_secret=****
//  2. Literal masking of every secret currently in the secrets store, so a
//     bare stream key or token in a message is caught too.
package redact

import (
	"bufio"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Mask replaces every hidden value.
const Mask = "****"

// MinLiteral: literal secrets shorter than this are not masked word for word
// (a 3-character password would turn every "abc" in a log into ****). The
// patterns still cover them wherever they appear in context.
const MinLiteral = 6

var (
	userinfoRE = regexp.MustCompile(`\b([a-zA-Z][a-zA-Z0-9+.-]{1,15}://)[^\s/@'"<>]*(?:@[^\s/@'"<>]*)*@`)
	rtmpKeyRE  = regexp.MustCompile(`(?i)\b(rtmp[ste]?s?://[^\s/'"<>]+/[^\s/'"<>?]+/)([^\s'"<>|\]]+)`)
	webhookRE  = regexp.MustCompile(`(?i)(/api/webhooks/)[^\s'"<>]+`)
	bearerRE   = regexp.MustCompile(`(?i)(\b(?:Bearer|Basic)\s+)[A-Za-z0-9._~+/=-]{8,}`)
	paramRE    = regexp.MustCompile(`(?i)(\b(?:refresh_token|access_token|client_secret|id_token|api_key|apikey|` +
		`stream_key|streamkey|password|passwd|token|secret)\b["']?\s*[=:]\s*["']?)` +
		`([^\s&"',}<>]{3,})`)
)

// LiteralSource returns a change stamp and the secret values to mask.
// The secrets store registers itself here; the stamp lets the cache skip
// rebuilding the list when the store has not changed.
type LiteralSource func() (stamp string, values []string)

var lit struct {
	sync.Mutex
	source   LiteralSource
	loadedAt time.Time
	stamp    string
	values   []string
}

const literalTTL = 5 * time.Second

// SetLiteralSource installs the function that lists current secret values.
func SetLiteralSource(src LiteralSource) {
	lit.Lock()
	defer lit.Unlock()
	lit.source = src
	lit.loadedAt = time.Time{}
	lit.stamp = ""
	lit.values = nil
}

func literals() []string {
	lit.Lock()
	defer lit.Unlock()
	if lit.source == nil {
		return nil
	}
	if time.Since(lit.loadedAt) < literalTTL {
		return lit.values
	}
	lit.loadedAt = time.Now()
	stamp, values := safeSource(lit.source)
	if stamp != "" && stamp == lit.stamp && lit.values != nil {
		return lit.values
	}
	lit.stamp = stamp
	lit.values = prepareLiterals(values)
	return lit.values
}

func safeSource(src LiteralSource) (stamp string, values []string) {
	defer func() {
		if recover() != nil {
			stamp, values = "", nil
		}
	}()
	return src()
}

func prepareLiterals(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range values {
		if len(v) >= MinLiteral && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	// Longest first, so a key is masked before a shorter part of it.
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// Redact masks every credential in text using the current secrets store.
func Redact(text string) string {
	return RedactWith(text, literals())
}

// RedactWith masks credentials using the given literal values only.
func RedactWith(text string, literalValues []string) (out string) {
	defer func() {
		if recover() != nil {
			out = "<redaction failed - line suppressed>"
		}
	}()
	for _, v := range prepareLiterals(literalValues) {
		text = strings.ReplaceAll(text, v, Mask)
	}
	text = userinfoRE.ReplaceAllString(text, "${1}***:***@")
	text = rtmpKeyRE.ReplaceAllString(text, "${1}"+Mask)
	text = webhookRE.ReplaceAllString(text, "${1}"+Mask)
	text = bearerRE.ReplaceAllString(text, "${1}"+Mask)
	text = paramRE.ReplaceAllString(text, "${1}"+Mask)
	return text
}

// Object redacts every string inside a JSON-like value (API responses).
func Object(v any) any {
	switch t := v.(type) {
	case string:
		return Redact(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = Object(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = Object(x)
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = Redact(x)
		}
		return out
	default:
		return v
	}
}

// MaskRTSPURL turns rtsp://user:pass@host:port/path into rtsp://***:***@host:port/path.
func MaskRTSPURL(u string) string {
	if u == "" {
		return ""
	}
	return userinfoRE.ReplaceAllString(u, "${1}***:***@")
}

// MaskRTMPURL turns rtmps://host/live2/KEY into rtmps://host/live2/****.
func MaskRTMPURL(u string) string {
	if u == "" {
		return ""
	}
	return rtmpKeyRE.ReplaceAllString(MaskRTSPURL(u), "${1}"+Mask)
}

// Writer wraps w so every complete line written through it is redacted.
// Use it for log output and for child-process stderr. Close flushes a final
// partial line.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	buf []byte
}

// NewWriter returns a line-redacting writer in front of w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

func (r *Writer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	for {
		i := strings.IndexByte(string(r.buf), '\n')
		if i < 0 {
			break
		}
		line := string(r.buf[:i+1])
		r.buf = r.buf[i+1:]
		if _, err := io.WriteString(r.w, Redact(line)); err != nil {
			return len(p), err
		}
	}
	// A child that never prints a newline must not grow the buffer forever.
	if len(r.buf) > 64*1024 {
		_, _ = io.WriteString(r.w, Redact(string(r.buf))+"\n")
		r.buf = r.buf[:0]
	}
	return len(p), nil
}

// Close writes out any final partial line.
func (r *Writer) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) > 0 {
		_, err := io.WriteString(r.w, Redact(string(r.buf)))
		r.buf = nil
		return err
	}
	return nil
}

// Filter copies in to out line by line, redacting each line. It never stops
// on bad input; it returns when in ends or out fails.
func Filter(in io.Reader, out io.Writer) error {
	br := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			if _, werr := io.WriteString(out, Redact(strings.ToValidUTF8(line, "\uFFFD"))); werr != nil {
				return werr
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// ScrubFile rewrites a text file in place with every credential masked and
// reports whether it changed. Files over maxBytes are left alone. Used once
// per boot on old logs and state files so leaked secrets go away.
func ScrubFile(path string, maxBytes int64) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	original := string(data)
	var b strings.Builder
	for _, line := range strings.SplitAfter(original, "\n") {
		if line != "" {
			b.WriteString(Redact(line))
		}
	}
	cleaned := b.String()
	if cleaned == original {
		return false
	}
	tmp := path + ".redact.tmp"
	if err := os.WriteFile(tmp, []byte(cleaned), st.Mode().Perm()); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	_ = os.Chmod(tmp, st.Mode().Perm())
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}
