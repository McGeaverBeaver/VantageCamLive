// Command vantagecam is the Go version of VantageCam Live.
//
// It is being built up piece by piece (see docs/go-rewrite.md). Today it
// offers the foundation tools as subcommands; the supervisor that replaces
// start.sh comes next.
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/settings"
)

// Version is set at build time with -ldflags "-X main.Version=x.y.z".
var Version = "dev"

const usage = `usage: vantagecam <command>

  run                           run the broadcast (replaces start.sh)
  service install|uninstall|start|stop|status
                                manage the Windows service (needs administrator)
  firewall apply local|lan|internet | remove | status
                                manage the Windows Firewall rules
  window                        open the admin page in an app window (Windows)
  tray                          tray icon with Open and status (Windows)
  version                       print the version
  setup-link                    print the address to open the admin page (with the
                                setup code before the first login exists)
  secrets status                list secrets (masked) and where each comes from
  secrets migrate               move secrets from environment variables into the store
  secrets has NAME              exit 0 when the secret is set
  secrets set NAME < value      replace a secret (value read from stdin only)
  redact                        copy stdin to stdout with credentials masked
  redact scrub FILE...          mask credentials inside files, in place
  events [N]                    show the newest N timeline events
  events record TYPE MESSAGE    add a timeline event
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// settings.env (the Windows install's settings) fills in variables that
	// the environment does not set; Docker normally has no such file.
	settings.Load(paths.ConfigDir())
	store := secrets.Default()
	store.RegisterRedaction()
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "run":
		return runEngine(store, stdout)
	case "service-run":
		return runService(store, stderr)
	case "service":
		return runServiceCmd(args[1:], stdout, stderr)
	case "firewall":
		return runFirewallCmd(args[1:], stdout, stderr)
	case "window":
		return runWindow(args[1:], stderr)
	case "tray":
		return runTray(args[1:], stderr)
	case "setup-link":
		return runSetupLink(store, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "VantageCam Live", Version)
		return 0
	case "secrets":
		return runSecrets(store, args[1:], stdin, stdout, stderr)
	case "redact":
		if len(args) > 1 && args[1] == "scrub" {
			for _, p := range args[2:] {
				if redact.ScrubFile(p, 50<<20) {
					fmt.Fprintf(stdout, "[Secrets] Removed credentials from %s\n", p)
				}
			}
			return 0
		}
		_ = redact.Filter(stdin, stdout)
		return 0
	case "events":
		log := events.Default()
		if len(args) >= 3 && args[1] == "record" {
			log.Record(args[2], strings.Join(args[3:], " "), "")
			return 0
		}
		n := 40
		if len(args) > 1 {
			if v, err := strconv.Atoi(args[1]); err == nil {
				n = v
			}
		}
		for _, e := range log.Read(n, 0, nil) {
			fmt.Fprintf(stdout, "%s [%-7s] %-15s %s\n",
				time.Unix(e.TS, 0).Format("2006-01-02 15:04:05"), e.Level, e.Type, e.Msg)
		}
		return 0
	}
	fmt.Fprint(stderr, usage)
	return 2
}

func runSecrets(store *secrets.Store, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := "status"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "status":
		for _, l := range store.SummaryLines() {
			fmt.Fprintln(stdout, l)
		}
		return 0
	case "migrate":
		ok, unset := store.Migrate(func(l string) { fmt.Fprintln(stdout, l) })
		if !ok {
			return 1
		}
		// Machine-readable last line: the variables the caller may clear.
		fmt.Fprintln(stdout, "UNSET "+strings.Join(unset, " "))
		return 0
	case "has":
		if len(args) > 1 && store.Get(args[1]) != "" {
			return 0
		}
		return 1
	case "set":
		if len(args) < 2 {
			break
		}
		// The value comes from stdin only, never from the command line.
		raw, _ := io.ReadAll(bufio.NewReader(stdin))
		value := strings.TrimRight(string(raw), "\r\n")
		if err := store.Set(args[1], value); err != nil {
			fmt.Fprintf(stderr, "error: %s: %v\n", args[1], err)
			return 2
		}
		m := secrets.Masked(args[1], value)
		if m == "" {
			m = "cleared"
		}
		fmt.Fprintf(stdout, "%s saved (%s)\n", args[1], m)
		return 0
	}
	fmt.Fprint(stderr, usage)
	return 2
}
