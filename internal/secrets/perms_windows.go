//go:build windows

package secrets

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// On Windows, file mode bits do not control who can read a file. The data
// folder (%ProgramData%\VantageCamLive) lets ordinary users read settings and
// logs, so secrets.json gets its own protected access list: SYSTEM (the
// service), Administrators and the file's owner, nobody else, and nothing
// inherited from the folder.
const secretsSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)"

func secretsDACL() (*windows.ACL, error) {
	sd, err := windows.SecurityDescriptorFromString(secretsSDDL)
	if err != nil {
		return nil, err
	}
	dacl, _, err := sd.DACL()
	return dacl, err
}

const daclInfo = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION

// restrictFile locks the temporary file before any secret is written to it;
// the rename keeps the access list. It goes by name: the open handle has no
// right to change the access list, the file's owner does.
func restrictFile(f *os.File) error {
	dacl, err := secretsDACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(f.Name(), windows.SE_FILE_OBJECT, daclInfo, nil, nil, dacl, nil)
}

// tightenPath re-applies the access list when someone loosened it.
func tightenPath(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	cur, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err == nil {
		if ctl, _, cerr := cur.Control(); cerr == nil && ctl&windows.SE_DACL_PROTECTED != 0 {
			if s := cur.String(); s != "" && sameDACL(s) {
				return false
			}
		}
	}
	dacl, err := secretsDACL()
	if err != nil {
		return false
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, daclInfo, nil, nil, dacl, nil) == nil
}

// sameDACL compares the SDDL of the current access list with ours. Windows
// expands OW to the owner's SID on the file, so only a protected list with
// SYSTEM and Administrators and nothing granting Users or Everyone counts.
func sameDACL(sddl string) bool {
	for _, bad := range []string{";;;BU)", ";;;WD)", ";;;AU)", ";;;IU)"} {
		if strings.Contains(sddl, bad) {
			return false
		}
	}
	return strings.Contains(sddl, ";;;SY)") && strings.Contains(sddl, ";;;BA)")
}
