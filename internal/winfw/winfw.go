// Package winfw manages the Windows Firewall rules for VantageCam Live.
//
// Every rule lives in the "VantageCam Live" group, so applying a new choice
// first removes the group and uninstalling removes it completely. Rules are
// tied to vantagecam.exe and a single TCP port. The three network choices are:
//
//	local     this PC only: no inbound rules at all (the default)
//	lan       home network: rules limited to the local subnet, on Private and
//	          Domain networks only
//	internet  rules open to any address, on every network profile
package winfw

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// Group is the firewall rule group.
const Group = "VantageCam Live"

// Modes are the accepted network choices.
var Modes = []string{"local", "lan", "internet"}

// ErrNotWindows is returned when firewall changes are asked for elsewhere.
var ErrNotWindows = errors.New("firewall rules are only managed on Windows")

// Ports are the listening ports and which optional ones to open.
type Ports struct {
	Admin int  // admin page (9999)
	Audio int  // audio API (9998)
	RTSP  int  // MediaMTX RTSP (8554)
	// AudioOpen and RTSPOpen add those ports too; by default only the admin
	// page is reachable from other machines.
	AudioOpen bool
	RTSPOpen  bool
}

// Rule is one inbound allow rule.
type Rule struct {
	Name    string
	Port    int
	Remote  string // "LocalSubnet" or "Any"
	Profile string // "Domain,Private" or "Any"
	Program string
}

// Plan lists the rules for mode. Unknown modes plan nothing, like "local".
func Plan(mode string, p Ports, program string) []Rule {
	remote, profile := "", ""
	switch mode {
	case "lan":
		remote, profile = "LocalSubnet", "Domain,Private"
	case "internet":
		remote, profile = "Any", "Any"
	default:
		return nil
	}
	add := func(out []Rule, label string, port int) []Rule {
		if port <= 0 || port > 65535 {
			return out
		}
		return append(out, Rule{
			Name:    fmt.Sprintf("VantageCam Live - %s (TCP %d)", label, port),
			Port:    port,
			Remote:  remote,
			Profile: profile,
			Program: program,
		})
	}
	var out []Rule
	out = add(out, "admin page", p.Admin)
	if p.AudioOpen {
		out = add(out, "audio API", p.Audio)
	}
	if p.RTSPOpen {
		out = add(out, "RTSP", p.RTSP)
	}
	return out
}

// psQuote quotes s as a PowerShell single-quoted string.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// RemoveScript is the PowerShell that deletes every rule in the group.
func RemoveScript() string {
	return "Get-NetFirewallRule -Group " + psQuote(Group) +
		" -ErrorAction SilentlyContinue | Remove-NetFirewallRule -ErrorAction SilentlyContinue\n"
}

// Script is the PowerShell that replaces the group with rules.
func Script(rules []Rule) string {
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	b.WriteString(RemoveScript())
	for _, r := range rules {
		fmt.Fprintf(&b, "New-NetFirewallRule -DisplayName %s -Group %s -Direction Inbound -Action Allow "+
			"-Protocol TCP -LocalPort %d -RemoteAddress %s -Profile %s",
			psQuote(r.Name), psQuote(Group), r.Port, r.Remote, r.Profile)
		if r.Program != "" {
			b.WriteString(" -Program " + psQuote(r.Program))
		}
		b.WriteString(" | Out-Null\n")
	}
	return b.String()
}

func powershell(ctx context.Context, script string) (string, error) {
	if runtime.GOOS != "windows" {
		return "", ErrNotWindows
	}
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive",
		"-ExecutionPolicy", "Bypass", "-Command", "-")
	cmd.Stdin = strings.NewReader(script)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return string(out), fmt.Errorf("%v: %s", err, msg)
	}
	return string(out), nil
}

// Apply replaces the group's rules (needs administrator rights; the service
// runs as LocalSystem, which has them).
func Apply(ctx context.Context, rules []Rule) error {
	_, err := powershell(ctx, Script(rules))
	return err
}

// Remove deletes every VantageCam Live rule.
func Remove(ctx context.Context) error {
	_, err := powershell(ctx, RemoveScript())
	return err
}

// Current lists the group's rule names.
func Current(ctx context.Context) ([]string, error) {
	out, err := powershell(ctx, "Get-NetFirewallRule -Group "+psQuote(Group)+
		" -ErrorAction SilentlyContinue | ForEach-Object { $_.DisplayName }\n")
	if err != nil {
		return nil, err
	}
	return lines(out), nil
}

// NetworkCategories lists each connected network as "Name: Category"
// (Category is Public, Private or DomainAuthenticated). Home-network rules
// do not apply on a Public network, so the wizard warns about one.
func NetworkCategories(ctx context.Context) ([]string, error) {
	out, err := powershell(ctx, "Get-NetConnectionProfile | ForEach-Object { \"$($_.Name): $($_.NetworkCategory)\" }\n")
	if err != nil {
		return nil, err
	}
	return lines(out), nil
}

// HasPublic says whether any listed network is Public.
func HasPublic(categories []string) bool {
	for _, c := range categories {
		if strings.HasSuffix(strings.TrimSpace(c), ": Public") {
			return true
		}
	}
	return false
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}
