//go:build windows

package profile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/fileops"
	"golang.org/x/sys/windows"
)

func TestProfileReplacementDuringRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(path, []byte(`"original"`), 0600); err != nil {
		t.Fatal(err)
	}

	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	synctest.Test(t, func(t *testing.T) {
		written := make(chan error, 1)
		go func() {
			written <- (Document{Settings: "updated"}).Write(path, false)
		}()

		synctest.Wait()
		select {
		case err := <-written:
			t.Fatalf("replacement finished while the profile was locked: %v", err)
		default:
		}

		var value string
		if err := Read(path, &value); err != nil || value != "original" {
			t.Fatalf("original profile unavailable during replacement: %q, %v", value, err)
		}

		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}

		if err := <-written; err != nil {
			t.Fatal(err)
		}
	})

	var value string
	if err := Read(path, &value); err != nil || value != "updated" {
		t.Fatalf("expected updated profile: %q, %v", value, err)
	}
}

func TestProfileReplacementTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.json")
	if err := os.WriteFile(path, []byte(`"original"`), 0600); err != nil {
		t.Fatal(err)
	}

	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	const window = 35 * time.Millisecond
	document := Document{Settings: "updated", ReplaceRetry: fileops.Retry{Window: window}}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := document.Write(path, false)
		var failure *os.LinkError
		if !errors.As(err, &failure) || failure.Op != "rename" || failure.New != path ||
			!errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Fatalf("expected Windows rename failure, got %v", err)
		}

		if elapsed := time.Since(start); elapsed != window {
			t.Fatalf("replacement retry time = %s, want %s", elapsed, window)
		}
	})

	var value string
	if err := Read(path, &value); err != nil || value != "original" {
		t.Fatalf("failed replacement changed the original: %q, %v", value, err)
	}

	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != filepath.Base(path) {
		t.Fatalf("unexpected files after timeout: %v, %v", files, err)
	}
}
