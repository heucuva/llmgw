//go:build !windows

package fileops

import "os"

func PublishNew(source, destination string) error {
	return os.Link(source, destination)
}

func (Retry) Rename(source, destination string) error {
	return os.Rename(source, destination)
}
