//go:build !windows

package cmd

import "syscall"

const connectionRefused = syscall.ECONNREFUSED
