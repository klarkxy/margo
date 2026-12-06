//go:build windows

package source

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ensurePrivateDir creates dir, applies a protected DACL granting full control
// only to the current user SID, and verifies the resulting security descriptor.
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
	if owner != nil && !owner.Equals(userSID) {
		return fmt.Errorf("worktree directory %s is owned by %s, want %s", dir, owner.String(), userSID.String())
	}
	if err := verifyDACLOwnerOnly(gotDACL, userSID); err != nil {
		return fmt.Errorf("worktree directory %s permissions not restricted to current user: %w", dir, err)
	}
	return nil
}

func verifyDACLOwnerOnly(dacl *windows.ACL, ownerSID *windows.SID) error {
	if dacl.AceCount == 0 {
		return fmt.Errorf("empty DACL")
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(ownerSID) {
			return fmt.Errorf("unexpected allow ACE for SID %s", sid.String())
		}
	}
	return nil
}
