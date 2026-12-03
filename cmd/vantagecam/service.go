package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/admin"
	"github.com/McGeaverBeaver/VantageCamLive/internal/logfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winfw"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winsvc"
)

// runService is what the Windows service starts. With no console, the log
// goes to vantagecam.log in the config folder (10 MB, 3 old files kept).
func runService(store *secrets.Store, stderr io.Writer) int {
	lf, err := logfile.Open(paths.Config("vantagecam.log"), 10<<20, 3)
	if err != nil {
		fmt.Fprintln(stderr, "log file:", err)
		return 1
	}
	defer lf.Close()
	if !winsvc.IsService() {
		// Started by hand: behave like `run`, logging to the file.
		return runEngine(store, lf)
	}
	code := 0
	err = winsvc.Run(func(ctx context.Context) int {
		code = runEngineCtx(ctx, store, lf)
		return code
	})
	if err != nil {
		fmt.Fprintf(lf, "[%s] service error: %v\n", time.Now().Format("2006-01-02 15:04:05"), err)
		return 1
	}
	return code
}

func runServiceCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "install":
		exe, xerr := os.Executable()
		if xerr != nil {
			err = xerr
			break
		}
		if err = winsvc.Install(exe, "service-run"); err == nil {
			fmt.Fprintln(stdout, "Service installed:", winsvc.DisplayName)
		}
	case "uninstall":
		if err = winsvc.Uninstall(); err == nil {
			fmt.Fprintln(stdout, "Service removed")
		}
	case "start":
		err = winsvc.Start()
	case "stop":
		err = winsvc.Stop()
	case "restart":
		if err = winsvc.Stop(); err == nil {
			err = winsvc.Start()
		}
	case "status":
		var st string
		if st, err = winsvc.State(); err == nil {
			fmt.Fprintln(stdout, st)
		}
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

// firewallPorts reads the ports from the same settings the programs use.
func firewallPorts() winfw.Ports {
	cfg := admin.ConfigFromEnv("")
	audioPort := 9998
	if _, p, err := splitHostPort(admin.DefaultAudioAddr()); err == nil {
		audioPort = p
	}
	return winfw.Ports{
		Admin:     cfg.Port,
		Audio:     audioPort,
		RTSP:      8554,
		AudioOpen: os.Getenv("FIREWALL_OPEN_AUDIO") == "true",
		RTSPOpen:  os.Getenv("FIREWALL_OPEN_RTSP") == "true",
	}
}

func splitHostPort(addr string) (string, int, error) {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			p, err := strconv.Atoi(addr[i+1:])
			return addr[:i], p, err
		}
	}
	return "", 0, fmt.Errorf("no port in %q", addr)
}

func runFirewallCmd(args []string, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "apply":
		mode := "local"
		if len(args) > 1 {
			mode = args[1]
		}
		valid := false
		for _, m := range winfw.Modes {
			valid = valid || m == mode
		}
		if !valid {
			fmt.Fprintln(stderr, "error: mode must be local, lan or internet")
			return 2
		}
		exe, _ := os.Executable()
		rules := winfw.Plan(mode, firewallPorts(), exe)
		if err = winfw.Apply(ctx, rules); err == nil {
			fmt.Fprintf(stdout, "Firewall: %d rule(s) for %q\n", len(rules), mode)
		}
	case "remove":
		if err = winfw.Remove(ctx); err == nil {
			fmt.Fprintln(stdout, "Firewall rules removed")
		}
	case "status":
		var names []string
		if names, err = winfw.Current(ctx); err == nil {
			if len(names) == 0 {
				fmt.Fprintln(stdout, "No VantageCam Live firewall rules (this PC only)")
			}
			for _, n := range names {
				fmt.Fprintln(stdout, n)
			}
		}
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}
