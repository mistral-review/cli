//go:build windows

package state

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fullFileAccess is FILE_ALL_ACCESS: STANDARD_RIGHTS_ALL plus the nine
// file-specific rights (0x1ff), including FILE_DELETE_CHILD on directories.
const fullFileAccess = windows.ACCESS_MASK(windows.STANDARD_RIGHTS_ALL | 0x000001ff)

func secureDir(path string) error {
	return setUserOnlyACL(path, true)
}

func secureFile(path string) error {
	return setUserOnlyACL(path, false)
}

// CheckDirPermissions verifies that path is a directory whose protected DACL
// grants full control only to the current user and inherits that ACE to children.
func CheckDirPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return checkUserOnlyACL(path, true)
}

// CheckFilePermissions verifies that path is a regular file whose protected
// DACL contains exactly one full-control ACE for the current user.
func CheckFilePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return checkUserOnlyACL(path, false)
}

func currentUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("get current user SID: %w", err)
	}
	sid, err := user.User.Sid.Copy()
	if err != nil {
		return nil, fmt.Errorf("copy current user SID: %w", err)
	}
	return sid, nil
}

func setUserOnlyACL(path string, directory bool) error {
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	inheritance := uint32(windows.NO_INHERITANCE)
	if directory {
		inheritance = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: fullFileAccess,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       inheritance,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}, nil)
	if err != nil {
		return fmt.Errorf("build user-only ACL for %s: %w", path, err)
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		acl,
		nil,
	); err != nil {
		return fmt.Errorf("set user-only ACL on %s: %w", path, err)
	}
	// Owners retain implicit WRITE_DAC rights on Windows. Set the owner to
	// the same SID so no other account keeps implicit control of the object.
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION,
		sid,
		nil,
		nil,
		nil,
	); err != nil {
		return fmt.Errorf("set current user as owner of %s: %w", path, err)
	}
	if err := checkUserOnlyACL(path, directory); err != nil {
		return fmt.Errorf("verify user-only ACL on %s: %w", path, err)
	}
	return nil
}

func checkUserOnlyACL(path string, directory bool) error {
	sd, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("read security descriptor: %w", err)
	}
	control, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("read security descriptor control: %w", err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("DACL is not protected from inherited permissions")
	}
	dacl, defaulted, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read DACL entries: %w", err)
	}
	if dacl == nil || defaulted {
		return fmt.Errorf("DACL is missing or defaulted")
	}
	if dacl.AceCount != 1 {
		return fmt.Errorf("DACL has %d entries, want exactly 1", dacl.AceCount)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return fmt.Errorf("read DACL entry: %w", err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
		return fmt.Errorf("DACL entry type is %d, want an allow ACE", ace.Header.AceType)
	}
	wantFlags := uint8(windows.NO_INHERITANCE)
	if directory {
		wantFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	if ace.Header.AceFlags != wantFlags {
		return fmt.Errorf("DACL entry flags are %#x, want %#x", ace.Header.AceFlags, wantFlags)
	}
	if ace.Mask != fullFileAccess {
		return fmt.Errorf("DACL entry mask is %#x, want full control %#x", ace.Mask, fullFileAccess)
	}
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	//nolint:gosec // G103: GetAce validated the ACE buffer and its type above; the cast only reinterprets the validated ACCESS_ALLOWED_ACE.SidStart as a SID for comparison
	entrySID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.Equals(entrySID) {
		return fmt.Errorf("DACL entry is not restricted to the current user")
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read owner: %w", err)
	}
	if !sid.Equals(owner) {
		return fmt.Errorf("owner is not the current user")
	}
	return nil
}
