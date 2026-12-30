package profile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProfileWrites(t *testing.T) {
	for _, name := range []string{"profile.json", "profile.YML"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			original := Document{Settings: map[string]int{"capacity": 1}}
			if err := original.Write(path, true); err != nil {
				t.Fatal(err)
			}

			updated := Document{Settings: map[string]int{"capacity": 2}}
			if err := updated.Write(path, true); !errors.Is(err, os.ErrExist) {
				t.Fatalf("expected file already exists, got %v", err)
			}

			invalid := Document{Settings: make(chan int)}
			if err := invalid.Write(path, false); err == nil {
				t.Fatal("unsupported data was written")
			}

			var loaded map[string]int
			if err := Read(path, &loaded); err != nil || loaded["capacity"] != 1 {
				t.Fatalf("failed writes changed the original: %v", err)
			}

			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
				t.Fatalf("unexpected files after failed writes: %v", files)
			}
		})
	}
}
