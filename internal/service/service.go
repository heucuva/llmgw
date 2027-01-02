// Package service owns per-profile native supervisor registrations.
package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type Spec struct {
	Name       string `json:"name"`
	Executable string `json:"executable"`
	Profile    string `json:"profile"`
}

func New(executable, profile string) (Spec, error) {
	for _, path := range []string{executable, profile} {
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") {
			return Spec{}, errors.New("service requires absolute executable and profile paths")
		}
	}
	profile = filepath.Clean(profile)
	key := profile
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return Spec{fmt.Sprintf("llmgw-%x", sha256.Sum256([]byte(key)))[:27], filepath.Clean(executable), profile}, nil
}

func (s Spec) args() []string {
	return []string{"service", "run", s.Profile}
}

func (s Spec) Unit(platform string) (string, error) {
	args := append([]string{s.Executable}, s.args()...)
	switch platform {
	case "linux":
		for i, arg := range args {
			args[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(arg) + `"`
		}
		return "[Unit]\nDescription=llmgw gateway\n[Service]\nType=simple\nExecStart=" + strings.Join(args, " ") +
			"\nRestart=on-failure\nRestartSec=5\nTimeoutStopSec=300\nUMask=0077\nNoNewPrivileges=yes\n[Install]\nWantedBy=default.target\n", nil
	case "darwin":
		for i, arg := range args {
			args[i] = "<string>" + html.EscapeString(arg) + "</string>"
		}
		return `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>` + s.Name +
			`</string><key>ProgramArguments</key><array>` + strings.Join(args, "") +
			`</array><key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict><key>ExitTimeOut</key><integer>300</integer><key>Umask</key><integer>63</integer></dict></plist>`, nil
	}
	return "", errors.New("no unit file for this supervisor")
}

func (s Spec) Register(path, unit string, remove bool) error {
	if remove {
		existing, err := os.ReadFile(path)
		if err != nil || string(existing) != unit {
			return errors.New("service file does not match; refusing removal")
		}
		return os.Remove(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(unit)
	return errors.Join(err, f.Sync(), f.Close())
}

type Run func(context.Context, func()) error

// Activate only accepts an existing registration for this binary and profile.
func (s Spec) Activate(ctx context.Context, restart bool) error {
	action := "start"
	if restart {
		action = "restart"
	}

	_, err := s.manage(ctx, action, nil, true)
	return err
}

func (s Spec) Manage(ctx context.Context, action string, run Run) (string, error) {
	return s.manage(ctx, action, run, false)
}
