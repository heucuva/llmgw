package cmd

import (
	"context"
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func init() {
	nodeNotify = windowsNotification
}

func singleDeviceFile(file *os.File) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info) == nil &&
		info.NumberOfLinks == 1 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func deviceSecretAllowed(path string, _ os.FileInfo) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	if !singleDeviceFile(file) {
		return false
	}

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	for i := range acl.AceCount {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, uint32(i), &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user.User.Sid) && !sid.IsWellKnown(windows.WinLocalSystemSid) && !sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return false
		}
	}
	return true
}

func windowsNotification(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	title, err := windows.UTF16FromString("llmgw notification")
	if err != nil {
		return err
	}
	message, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}
	const currentSession = 0xffffffff
	var response uint32
	send := windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSSendMessageW")
	ok, _, err := send.Call(0, currentSession, uintptr(unsafe.Pointer(&title[0])), uintptr(2*(len(title)-1)),
		uintptr(unsafe.Pointer(&message[0])), uintptr(2*(len(message)-1)), 0, 15, uintptr(unsafe.Pointer(&response)), 0)
	if ok == 0 {
		return errors.Join(errors.New("Windows notification unavailable"), err)
	}
	return nil
}
