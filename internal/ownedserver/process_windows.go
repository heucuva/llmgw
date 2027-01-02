package ownedserver

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const procThreadAttributeJobList = 0x0002000D

func Start(ctx context.Context, cmd *exec.Cmd) (int, func(), error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	if cmd.Err != nil {
		return 0, nil, cmd.Err
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, nil, err
	}

	child, err := startInJob(cmd, job)
	if err != nil {
		windows.CloseHandle(job)
		return 0, nil, err
	}

	windows.CloseHandle(child.Thread)
	closeJob := sync.OnceFunc(func() { windows.CloseHandle(job) })
	stop := context.AfterFunc(ctx, closeJob)
	wait := func() {
		windows.WaitForSingleObject(child.Process, windows.INFINITE)
		stop()
		closeJob()
		windows.CloseHandle(child.Process)
	}
	return int(child.ProcessId), wait, nil
}

func startInJob(cmd *exec.Cmd, job windows.Handle) (windows.ProcessInformation, error) {
	var child windows.ProcessInformation
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err != nil {
		return child, err
	}

	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return child, err
	}

	defer attributes.Delete()
	if err := attributes.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return child, err
	}

	executable, err := windows.UTF16PtrFromString(cmd.Path)
	if err != nil {
		return child, err
	}

	args, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(cmd.Args))
	if err != nil {
		return child, err
	}

	env := utf16.Encode([]rune(strings.Join(cmd.Environ(), "\x00") + "\x00\x00"))
	var startup windows.StartupInfoEx
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.ProcThreadAttributeList = attributes.List()
	const flags = windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW
	var dir *uint16
	if cmd.Dir != "" {
		dir, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return child, err
		}
	}

	err = windows.CreateProcess(executable, args, nil, nil, false, flags, &env[0], dir, &startup.StartupInfo, &child)
	return child, err
}
