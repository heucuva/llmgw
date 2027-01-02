package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

type supervisor struct {
	ctx context.Context
	run Run
}

func (h supervisor) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	ready, done := make(chan struct{}), make(chan error, 1)
	started := ready
	state := svc.Status{State: svc.StartPending, WaitHint: 30000}
	changes <- state
	go func() { done <- h.run(ctx, func() { close(started) }) }()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ready:
			ready = nil
			if ctx.Err() == nil {
				state = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
				changes <- state
			}
		case req := <-requests:
			if req.Cmd == svc.Stop || req.Cmd == svc.Shutdown {
				state = svc.Status{State: svc.StopPending, WaitHint: 30000}
				cancel()
			}
			changes <- state
		case <-tick.C:
			if state.State != svc.Running {
				state.CheckPoint++
				changes <- state
			}
		case err := <-done:
			if err != nil {
				return true, 1
			}
			return false, 0
		}
	}
}

func (s Spec) manage(ctx context.Context, action string, run Run, verify bool) (string, error) {
	if action == "run" {
		return "", svc.Run(s.Name, supervisor{ctx, run})
	}
	m, err := mgr.Connect()
	if err != nil {
		return "", err
	}
	defer m.Disconnect()
	if action == "install" {
		service, err := m.CreateService(s.Name, s.Executable, mgr.Config{StartType: mgr.StartAutomatic, ServiceStartName: `NT AUTHORITY\LocalService`, Description: "llmgw profile gateway"}, s.args()...)
		if err != nil {
			return "", err
		}
		defer service.Close()
		err = service.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 10 * time.Second}, {Type: mgr.ServiceRestart, Delay: time.Minute}, {Type: mgr.NoAction}}, 86400)
		if err == nil {
			err = service.SetRecoveryActionsOnNonCrashFailures(true)
		}
		if err != nil {
			return "", errors.Join(err, service.Delete())
		}
		return "installed", nil
	}
	service, err := m.OpenService(s.Name)
	if err != nil {
		return "", err
	}
	defer service.Close()
	state, err := service.Query()
	if err != nil {
		return "", err
	}
	if verify {
		config, err := service.Config()
		if err != nil {
			return "", err
		}

		argv, err := windows.DecomposeCommandLine(config.BinaryPathName)
		if err != nil || len(argv) != 4 || !strings.EqualFold(argv[0], s.Executable) ||
			argv[1] != "service" || argv[2] != "run" || !strings.EqualFold(argv[3], s.Profile) ||
			action == "restart" && state.State != svc.Running || action == "start" && state.State != svc.Stopped {
			return "", errors.New("service registration or state does not match")
		}
	}
	switch action {
	case "status":
		return fmt.Sprintf("SCM state=%d pid=%d", state.State, state.ProcessId), nil
	case "uninstall":
		if state.State != svc.Stopped {
			return "", errors.New("stop the service first")
		}
		return "", service.Delete()
	case "stop", "restart":
		if state.State != svc.Stopped && state.State != svc.StopPending {
			if _, err = service.Control(svc.Stop); err != nil {
				return "", err
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		for state.State != svc.Stopped {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(300 * time.Millisecond):
				if state, err = service.Query(); err != nil {
					return "", err
				}
			}
		}
		if action == "stop" {
			return "stopped", nil
		}
		fallthrough
	case "start":
		return "", service.Start()
	}
	return "", errors.New("invalid service action")
}
