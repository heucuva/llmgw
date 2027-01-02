package ownedserver

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strings"
)

func owns(ctx context.Context, pid int, server, client *net.TCPAddr) bool {
	path := fmt.Sprintf("/proc/%d/", pid)
	table, err := os.Open(path + "net/tcp")
	if err != nil {
		return false
	}

	defer table.Close()
	socket := func(a *net.TCPAddr) string {
		return fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(a.IP.To4()), a.Port)
	}
	local, remote := socket(server), socket(client)
	lines := bufio.NewScanner(table)
	for lines.Scan() && ctx.Err() == nil {
		row := strings.Fields(lines.Text())
		if len(row) < 10 || row[1] != local || row[2] != remote || row[3] != "01" {
			continue
		}

		files, err := os.ReadDir(path + "fd")
		if err != nil {
			return false
		}

		for _, file := range files {
			if target, err := os.Readlink(path + "fd/" + file.Name()); err == nil && target == "socket:["+row[9]+"]" {
				return true
			}
		}
	}

	return false
}
