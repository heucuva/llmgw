//go:build unix

package cmd

import (
	"os"
	"syscall"
)

func singleDeviceFile(file *os.File) bool {
	info, err := file.Stat()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

func deviceSecretAllowed(_ string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1 && int(st.Uid) == os.Geteuid() && info.Mode().Perm()&0077 == 0
}
