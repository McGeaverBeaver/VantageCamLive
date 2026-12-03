package winfw

import (
	"strings"
	"testing"
)

func TestPlanModes(t *testing.T) {
	p := Ports{Admin: 9999, Audio: 9998, RTSP: 8554}
	if got := Plan("local", p, `C:\x.exe`); len(got) != 0 {
		t.Fatalf("local planned %v", got)
	}
	lan := Plan("lan", p, `C:\x.exe`)
	if len(lan) != 1 || lan[0].Port != 9999 || lan[0].Remote != "LocalSubnet" || lan[0].Profile != "Domain,Private" {
		t.Fatalf("lan %+v", lan)
	}
	p.AudioOpen, p.RTSPOpen = true, true
	inet := Plan("internet", p, "")
	if len(inet) != 3 || inet[2].Port != 8554 || inet[0].Remote != "Any" {
		t.Fatalf("internet %+v", inet)
	}
}

func TestScriptQuotesAndReplacesGroup(t *testing.T) {
	s := Script(Plan("lan", Ports{Admin: 9999}, `C:\Program Files\Bob's\vantagecam.exe`))
	if !strings.Contains(s, "Remove-NetFirewallRule") {
		t.Fatal("does not clear the group first")
	}
	if !strings.Contains(s, `-Program 'C:\Program Files\Bob''s\vantagecam.exe'`) {
		t.Fatalf("program not quoted: %s", s)
	}
	if !strings.Contains(s, "-LocalPort 9999 -RemoteAddress LocalSubnet -Profile Domain,Private") {
		t.Fatalf("rule: %s", s)
	}
}

func TestHasPublic(t *testing.T) {
	if !HasPublic([]string{"Home: Private", "Cafe: Public"}) || HasPublic([]string{"Home: Private"}) {
		t.Fatal("HasPublic wrong")
	}
}
