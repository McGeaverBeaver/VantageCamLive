package engine

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
)

// Proc is a running encoder.
type Proc interface {
	PID() int
	Done() <-chan struct{}
	ExitCode() int // valid after Done; -1 when killed by a signal
	// Stop asks politely (so FFmpeg sends the RTMP unpublish and the ingest
	// closes the session cleanly), then kills after grace.
	Stop(grace time.Duration)
	Progress() Progress
}

// Progress is what FFmpeg's -progress output last said.
type Progress struct {
	Updated   time.Time // when the last progress block arrived
	Frame     string    // frame=
	TotalSize int64     // total_size=
}

// Runner starts encoder processes.
type Runner interface {
	Start(args []string) (Proc, error)
}

// ExecRunner runs FFmpeg for real. Progress (stdout) is parsed and mirrored
// into ProgressFile for the WebUI and watchdog; stderr is redacted into
// LogFile and the supervisor log.
type ExecRunner struct {
	Binary       string
	ProgressFile string
	LogFile      string
	Logf         func(string)
}

type execProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
	code  int

	mu   sync.Mutex
	prog Progress
}

// Start launches FFmpeg with args.
func (r *ExecRunner) Start(args []string) (Proc, error) {
	cmd := exec.Command(r.Binary, args...)
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	p := &execProc{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	// A fresh progress file per encoder, so the healthcheck never sees the
	// previous encoder's frames.
	if r.ProgressFile != "" {
		_ = os.WriteFile(r.ProgressFile, nil, 0o644)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.readProgress(stdout, r.ProgressFile) }()
	go func() { defer wg.Done(); r.copyStderr(stderr) }()
	go func() {
		wg.Wait()
		err := cmd.Wait()
		p.code = 0
		if err != nil {
			p.code = -1
			if ee, ok := err.(*exec.ExitError); ok {
				p.code = ee.ExitCode()
			}
		}
		close(p.done)
	}()
	return p, nil
}

func (r *ExecRunner) copyStderr(rd io.Reader) {
	var f *os.File
	if r.LogFile != "" {
		f, _ = os.OpenFile(r.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	}
	if f != nil {
		defer f.Close()
	}
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := redact.Redact(strings.ToValidUTF8(sc.Text(), "�"))
		if f != nil {
			_, _ = f.WriteString(line + "\n")
		}
		if r.Logf != nil && strings.TrimSpace(line) != "" {
			r.Logf(line)
		}
	}
}

// readProgress parses key=value blocks ending in progress=continue|end.
func (p *execProc) readProgress(rd io.Reader, file string) {
	var f *os.File
	if file != "" {
		f, _ = os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	}
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	var written int64
	sc := bufio.NewScanner(rd)
	var frame string
	var size int64
	for sc.Scan() {
		line := sc.Text()
		if f != nil {
			n, _ := f.WriteString(line + "\n")
			written += int64(n)
			// Keep the mirror bounded on long runs
			if written > 10<<20 {
				_ = f.Truncate(0)
				_, _ = f.Seek(0, io.SeekStart)
				written = 0
			}
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "frame":
			frame = strings.TrimSpace(v)
		case "total_size":
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				size = n
			}
		case "progress":
			p.mu.Lock()
			p.prog = Progress{Updated: time.Now(), Frame: frame, TotalSize: size}
			p.mu.Unlock()
		}
	}
}

func (p *execProc) PID() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *execProc) Done() <-chan struct{} { return p.done }
func (p *execProc) ExitCode() int         { return p.code }

func (p *execProc) Progress() Progress {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.prog
}

func (p *execProc) Stop(grace time.Duration) {
	select {
	case <-p.done:
		return
	default:
	}
	politeStop(p.cmd, p.stdin)
	select {
	case <-p.done:
		return
	case <-time.After(grace):
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
	}
}

// RunCapture runs a short command (a probe) and returns its combined output.
func RunCapture(ctx context.Context, timeout time.Duration, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
