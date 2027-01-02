//go:build !windows && !linux && !darwin

package ownedserver

import (
	"context"
	"errors"
	"net"
	"os/exec"
)

func Start(context.Context, *exec.Cmd) (int, func(), error) {
	return 0, nil, errors.New("dedicated local runtimes unsupported on this operating system")
}

func owns(context.Context, int, *net.TCPAddr, *net.TCPAddr) bool { return false }
