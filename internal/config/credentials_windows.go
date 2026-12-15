package config

import (
	"errors"

	"golang.org/x/sys/windows"
)

func platformUnavailable(err error) bool {
	return errors.Is(err, windows.ERROR_NO_SUCH_LOGON_SESSION) ||
		errors.Is(err, windows.ERROR_SERVICE_DISABLED) || errors.Is(err, windows.ERROR_NOT_SUPPORTED)
}

// Windows ignores Unix mode bits. Restrict the empty temporary file before
// writing data, keeping the protected DACL when the file is renamed.
func restrictFile(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
