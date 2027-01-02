package ownedserver

import (
	"context"
	"encoding/binary"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

var tcpTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

func owns(_ context.Context, pid int, server, client *net.TCPAddr) bool {
	const (
		ownerPIDConnections = 4
		rowSize             = 24 // MIB_TCPROW_OWNER_PID
	)
	var size uint32
	tcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, ownerPIDConnections, 0)
	if size < 4 || size > 32<<20 {
		return false
	}

	buf := make([]byte, size)
	result, _, _ := tcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, ownerPIDConnections, 0)
	if result != 0 {
		return false
	}

	for rows := buf[4:]; len(rows) >= rowSize; rows = rows[rowSize:] {
		if binary.LittleEndian.Uint32(rows[20:]) == uint32(pid) &&
			int(binary.BigEndian.Uint16(rows[8:])) == server.Port && int(binary.BigEndian.Uint16(rows[16:])) == client.Port &&
			server.IP.Equal(net.IP(rows[4:8])) && client.IP.Equal(net.IP(rows[12:16])) {
			return true
		}
	}

	return false
}
