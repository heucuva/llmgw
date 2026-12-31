//go:build windows

package gateway

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestProfileReadDuringRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	const original = "listen: 127.0.0.1:8080\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	reader, err := openProfileFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if err := os.Rename(path, path+".offline"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("listen: 127.0.0.1:8081\n"), 0600); err != nil {
		t.Fatal(err)
	}

	data, err := io.ReadAll(reader)
	if err != nil || string(data) != original {
		t.Fatalf("read spanning a profile rename: %q, %v", data, err)
	}
}
