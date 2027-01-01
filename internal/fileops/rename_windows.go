//go:build windows

package fileops

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func PublishNew(source, destination string) error {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}

	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}

	if err := windows.MoveFileEx(from, to, 0); err != nil {
		return &os.LinkError{Op: "rename", Old: source, New: destination, Err: err}
	}

	return nil
}

func (retry Retry) Rename(source, destination string) error {
	retry = retry.WithDefaults()
	if !retry.Valid() {
		return os.ErrInvalid
	}

	deadline := time.Now().Add(retry.Window)
	for delay := retry.FirstDelay; ; delay += min(delay, retry.MaxDelay-delay) {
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
