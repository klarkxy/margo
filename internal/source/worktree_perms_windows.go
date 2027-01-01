//go:build windows

package source

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("worktree directory %s must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree path %s is not a directory", dir)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("resolve current user SID: %w", err)
	}
	userSID := user.User.Sid
	defaultOwnerSID, err := currentTokenDefaultOwner()
	if err != nil {
		return fmt.Errorf("resolve current token default owner SID: %w", err)
	}
	entries := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(userSID),
			},
		},
	}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("build private worktree DACL: %w", err)
	}
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, secInfo, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("set private worktree DACL on %s: %w", dir, err)
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("verify worktree security descriptor on %s: %w", dir, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("read worktree security control on %s: %w", dir, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("worktree directory %s DACL is not protected against inheritance", dir)
	}
	gotDACL, defaulted, err := sd.DACL()
	if err != nil || defaulted || gotDACL == nil {
		return fmt.Errorf("worktree directory %s has no explicit private DACL", dir)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read worktree directory %s owner: %w", dir, err)
	}
	if owner != nil && !owner.Equals(userSID) && !owner.Equals(defaultOwnerSID) {
		return fmt.Errorf("worktree directory %s is owned by %s, want %s or %s", dir, owner.String(), userSID.String(), defaultOwnerSID.String())
	}
	if err := verifyDACLOwnerOnly(gotDACL, userSID); err != nil {
		return fmt.Errorf("worktree directory %s permissions not restricted to current user: %w", dir, err)
	}
	return nil
}

// currentTokenDefaultOwner returns the process token's default owner SID, which
// Windows assigns to newly created objects (BUILTIN\Administrators for an
// elevated token).
func currentTokenDefaultOwner() (*windows.SID, error) {
	token := windows.GetCurrentProcessToken()
	n := uint32(64)
	for {
		buf := make([]byte, n)
		err := windows.GetTokenInformation(token, windows.TokenOwner, &buf[0], uint32(len(buf)), &n)
		if err == nil {
			owner := (*tokenOwner)(unsafe.Pointer(&buf[0])).Owner
			if owner == nil {
				return nil, fmt.Errorf("token has no default owner")
			}
			return owner.Copy()
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER {
			return nil, err
		}
		if n <= uint32(len(buf)) {
			return nil, err
		}
	}
}

type tokenOwner struct {
	Owner *windows.SID
}

func verifyDACLOwnerOnly(dacl *windows.ACL, userSID *windows.SID) error {
	if dacl.AceCount == 0 {
		return fmt.Errorf("empty DACL")
	}
	userAllowed := false
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("unexpected ACE type %d", ace.Header.AceType)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(userSID) {
			return fmt.Errorf("unexpected allow ACE for SID %s", sid.String())
		}
		userAllowed = true
	}
	if !userAllowed {
		return fmt.Errorf("no allow ACE for current user SID %s", userSID.String())
	}
	return nil
}

const windowsStillActive = 259

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if pid == os.Getpid() {
		return true
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false
		}
		// Access denied or other OS error: assume alive to avoid deleting an active worktree.
		return true
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	return code == windowsStillActive
}
