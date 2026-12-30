package apikey

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func (config Config) replaceFile(source, destination string) error {
	deadline := time.Now().Add(time.Duration(config.RetryWindow))
	maximum := time.Duration(config.MaxDelay)
	for delay := time.Duration(config.FirstDelay); ; delay += min(delay, maximum-delay) {
		err := os.Rename(source, destination)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}

		time.Sleep(min(delay, remaining))
	}
}

func restrictFile(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}

	security, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}

	acl, _, err := security.DACL()
	if err != nil {
		return err
	}

	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
