//go:build !windows

package apikey

import "os"

func restrictFile(path string) error {
	return os.Chmod(path, 0600)
}
