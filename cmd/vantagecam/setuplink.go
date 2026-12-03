package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/McGeaverBeaver/VantageCamLive/internal/admin"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/setup"
)

// runSetupLink is `vantagecam setup-link`: the addresses to open from a
// phone or laptop. Before the admin login exists (and with the wizard on) it
// creates the one-time setup code and puts it in the link; the Linux
// installer prints this at the end.
func runSetupLink(store *secrets.Store, stdout, stderr io.Writer) int {
	cfg := admin.ConfigFromEnv("")
	hosts := linkHosts(cfg.Bind)
	base := func(h string) string {
		if cfg.Port == 80 {
			return "http://" + h
		}
		return "http://" + net.JoinHostPort(h, strconv.Itoa(cfg.Port))
	}
	firstRun := admin.KnownDefaultPasswords[store.Get("admin_pass")]
	if !firstRun || !admin.WizardDefault() {
		fmt.Fprintln(stdout, "Open VantageCam Live at:")
		for _, h := range hosts {
			fmt.Fprintln(stdout, "  "+base(h)+"/")
		}
		if firstRun {
			fmt.Fprintln(stdout, "No admin login is set yet: set admin_pass (vantagecam secrets set admin_pass).")
		}
		return 0
	}
	code, err := admin.EnsureSetupCode(paths.ConfigDir())
	if err != nil {
		fmt.Fprintln(stderr, "error: could not create the setup code:", err)
		return 1
	}
	shown := admin.FormatSetupCode(code)
	fmt.Fprintln(stdout, "Finish setup from a phone or laptop on the same network. Open:")
	for _, h := range hosts {
		fmt.Fprintln(stdout, "  "+base(h)+"/setup?code="+shown)
	}
	fmt.Fprintln(stdout, "Setup code: "+shown+" (works until you create the admin login)")
	return 0
}

// linkHosts lists the addresses people can type: the bind address when it
// is a specific one, else every network address, plus <hostname>.local when
// mDNS (avahi) is running.
func linkHosts(bind string) []string {
	if bind == "127.0.0.1" || bind == "localhost" || bind == "::1" {
		return []string{"127.0.0.1"}
	}
	if ip := net.ParseIP(bind); ip != nil && !ip.IsUnspecified() {
		return []string{bind}
	}
	var out []string
	for _, ifc := range setup.Interfaces() {
		if strings.HasPrefix(ifc.Name, "docker") || strings.HasPrefix(ifc.Name, "br-") || strings.HasPrefix(ifc.Name, "veth") {
			continue
		}
		out = append(out, ifc.Addrs...)
	}
	if _, err := os.Stat("/run/avahi-daemon/socket"); err == nil {
		if h, err := os.Hostname(); err == nil && h != "" && !strings.Contains(h, ".") {
			out = append(out, h+".local")
		}
	}
	if len(out) == 0 {
		out = []string{"127.0.0.1"}
	}
	return out
}
