//go:build !windows

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func (s Spec) manage(ctx context.Context, action string, run Run, verify bool) (string, error) {
	if action == "run" {
		return "", run(ctx, func() {})
	}
	unit, err := s.Unit(runtime.GOOS)
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	execute := func(program string, args ...string) (string, error) {
		data, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
		return string(data), err
	}
	if runtime.GOOS == "darwin" {
		path := filepath.Join(home, "Library", "LaunchAgents", s.Name+".plist")
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		target := domain + "/" + s.Name
		if verify {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != unit {
				return "", errors.New("LaunchAgent registration does not match")
			}

			status, err := execute("launchctl", "print", target)
			if action == "start" && err == nil || action == "restart" && (err != nil || !strings.Contains(status, "path = "+path+"\n")) {
				return "", errors.New("LaunchAgent state does not match")
			}
		}

		switch action {
		case "install":
			return path, s.Register(path, unit, false)
		case "start":
			return execute("launchctl", "bootstrap", domain, path)
		case "status":
			_, err := execute("launchctl", "print", target)
			if err != nil {
				return "not loaded", err
			}
			return "loaded", nil
		case "stop":
			return execute("launchctl", "bootout", target)
		case "restart":
			if msg, err := s.Manage(ctx, "stop", nil); err != nil {
				return msg, err
			}
			return s.Manage(ctx, "start", nil)
		case "uninstall":
			if _, err := execute("launchctl", "print", target); err == nil {
				return "", errors.New("stop the service first")
			}
			return path, s.Register(path, unit, true)
		}
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	name := s.Name + ".service"
	path := filepath.Join(dir, "systemd", "user", name)
	systemctl := func(args ...string) (string, error) {
		return execute("systemctl", append([]string{"--user"}, args...)...)
	}
	if verify {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != unit {
			return "", errors.New("systemd registration does not match")
		}

		active := "inactive"
		if action == "restart" {
			active = "active"
		}

		status, err := systemctl("show", "--all", "--property=ActiveState,FragmentPath,DropInPaths,NeedDaemonReload", name)
		state := "\n" + status
		if err != nil || !strings.Contains(state, "\nActiveState="+active+"\n") || !strings.Contains(state, "\nFragmentPath="+path+"\n") ||
			!strings.Contains(state, "\nDropInPaths=\n") || !strings.Contains(state, "\nNeedDaemonReload=no\n") {
			return "", errors.New("systemd unit or state does not match")
		}
	}

	switch action {
	case "install":
		if err := s.Register(path, unit, false); err != nil {
			return "", err
		}
		if msg, err := systemctl("daemon-reload"); err != nil {
			return msg, err
		}
		return systemctl("enable", name)
	case "uninstall":
		if msg, err := systemctl("disable", "--now", name); err != nil {
			return msg, err
		}
		if err := s.Register(path, unit, true); err != nil {
			return "", err
		}
		return systemctl("daemon-reload")
	case "status":
		return systemctl("show", "--property=ActiveState,SubState,Result", name)
	case "start", "restart", "stop":
		return systemctl(action, name)
	}
	return "", errors.New("invalid service action")
}
