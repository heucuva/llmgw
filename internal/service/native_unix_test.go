//go:build linux || darwin

package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestServiceUserManager(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PATH", dir)
	manager := "systemctl"
	if runtime.GOOS == "darwin" {
		manager = "launchctl"
	}

	// No calls to the host supervisor, even on CI.
	const stub = `#!/bin/sh
echo "$@" >> "$HOME/actions"
case "$1" in
  bootstrap) echo loaded > "$HOME/loaded" ;;
  bootout) : > "$HOME/loaded" ;;
  print) test -s "$HOME/loaded" || exit 1; echo "path = $HOME/Library/LaunchAgents/${2##*/}.plist" ;;
  --user) if test "$2" = show && test "$3" = --all; then
    echo "FragmentPath=$HOME/systemd/user/$5"
    echo "ActiveState=active"
    echo "DropInPaths="
    echo "NeedDaemonReload=no"
  fi ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, manager), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}

	spec, err := New(filepath.Join(dir, "llmgw"), filepath.Join(dir, "user profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"install", "start", "status", "restart", "stop", "uninstall"} {
		if _, err := spec.Manage(t.Context(), action, nil); err != nil {
			t.Fatal(action, err)
		}
		if action == "start" {
			other := spec
			other.Executable += ".other"
			if other.Activate(t.Context(), true) == nil || spec.Activate(t.Context(), false) == nil {
				t.Fatal("accepted different registration or stale start")
			}

			if err := spec.Activate(t.Context(), true); err != nil {
				t.Fatal("verified restart", err)
			}
		}
	}
	log, err := os.ReadFile(filepath.Join(dir, "actions"))
	if err != nil || !strings.Contains(string(log), spec.Name) ||
		runtime.GOOS == "linux" && !strings.Contains(string(log), "--user restart "+spec.Name+".service") ||
		runtime.GOOS == "darwin" && strings.Count(string(log), "bootstrap ") != 3 {
		t.Fatal("incorrect user service restart", string(log), err)
	}
}
