//go:build !windows

package apikey

import "os"

func (config Config) replaceFile(source, destination string) error {
	return os.Rename(source, destination)
}

func restrictFile(path string) error {
	return os.Chmod(path, 0600)
}
