package ownedserver

import (
	"bytes"
	"context"
	"net"
	"os/exec"
	"strconv"
)

func owns(ctx context.Context, pid int, server, client *net.TCPAddr) bool {
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-i4TCP", "-sTCP:ESTABLISHED", "-Fn")
	cmd.Env = []string{"LC_ALL=C"}
	data, err := cmd.Output()
	return err == nil && bytes.Contains(data, []byte("\nn"+server.String()+"->"+client.String()+"\n"))
}
