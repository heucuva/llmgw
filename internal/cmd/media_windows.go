package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"
	"unsafe"

	"github.com/heucuva/llmgw/internal/gateway"
	"golang.org/x/sys/windows"
)

func init() {
	localTalk = talkDevice{capture: windowsCapture, play: func(ctx context.Context, data []byte) error {
		return (nativeSpeech{interval: 10 * time.Millisecond}).playWave(ctx, data, windowsSound)
	}}
}

type waveHeader struct {
	data           *byte
	size, recorded uint32
	user           uintptr
	flags, loops   uint32
	next, reserved uintptr
}

func windowsCapture(ctx context.Context, status io.Writer, limit time.Duration) ([]byte, error) {
	console := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if windows.GetConsoleMode(console, &mode) != nil {
		return nil, errors.New("microphone requires an interactive Windows console")
	}
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	read := kernel.NewProc("ReadConsoleInputW")
	flush := kernel.NewProc("FlushConsoleInputBuffer")
	if ok, _, err := flush.Call(uintptr(console)); ok == 0 {
		return nil, err
	}
	next := func() (uint16, bool, error) {
		ready, err := windows.WaitForSingleObject(console, 20)
		if err != nil || ready != windows.WAIT_OBJECT_0 {
			return 0, false, err
		}
		var record struct {
			kind, padding           uint16
			down                    uint32
			repeat, key, scan, char uint16
			control                 uint32
		}
		var count uint32
		if ok, _, err := read.Call(uintptr(console), uintptr(unsafe.Pointer(&record)), 1, uintptr(unsafe.Pointer(&count))); ok == 0 {
			return 0, false, err
		}
		if record.kind == 16 && record.down == 0 {
			return 0, false, errors.New("console lost focus; discarded audio")
		}
		if record.kind != 1 {
			return 0, false, nil
		}
		return record.key, record.down != 0, nil
	}

	const space, escape, mute = 32, 27, 77
	fmt.Fprintln(status, "Mic off. Hold Space to record; release to send. M or Escape discards.")
	for {
		key, down, err := next()
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil || down && (key == mute || key == escape) {
			return nil, context.Canceled
		}
		if down && key == space {
			break
		}
	}

	winmm := windows.NewLazySystemDLL("winmm.dll")
	call := func(name string, args ...uintptr) error {
		result, _, _ := winmm.NewProc(name).Call(args...)
		if result != 0 {
			return fmt.Errorf("%s failed (WinMM %d)", name, result)
		}
		return nil
	}
	var device uintptr
	format := [9]uint16{1, 1, 24000, 0, 48000, 0, 2, 16, 0}
	var pin runtime.Pinner
	pin.Pin(&device)
	pin.Pin(&format)
	defer pin.Unpin()

	if err := call("waveInOpen", uintptr(unsafe.Pointer(&device)), 0xffffffff, uintptr(unsafe.Pointer(&format)), 0, 0, 0); err != nil {
		return nil, err
	}
	defer fmt.Fprintln(status, "Mic off.")

	pcm := make([]byte, int(limit.Seconds()*48000)&^1)
	defer clear(pcm)
	if len(pcm) < 2 {
		return nil, errors.Join(errors.New("recording interval too short"), call("waveInClose", device))
	}
	header := waveHeader{data: &pcm[0], size: uint32(len(pcm))}
	pin.Pin(&pcm[0])
	pin.Pin(&header)
	args := []uintptr{device, uintptr(unsafe.Pointer(&header)), unsafe.Sizeof(header)}
	if err := call("waveInPrepareHeader", args...); err != nil {
		return nil, errors.Join(err, call("waveInClose", device))
	}
	err := call("waveInAddBuffer", args...)
	if err == nil {
		err = call("waveInStart", device)
	}
	if err == nil {
		fmt.Fprintln(status, "Recording. M or Escape discards.")
		deadline := time.Now().Add(limit)
		for {
			key, down, readErr := next()
			if readErr != nil || ctx.Err() != nil || time.Now().After(deadline) || down && (key == mute || key == escape) {
				err = errors.Join(readErr, errors.New("recording stopped; discarded audio"))
				break
			}
			if key == space && !down {
				break
			}
		}
	}

	err = errors.Join(err, call("waveInReset", device), call("waveInUnprepareHeader", args...), call("waveInClose", device))
	if err != nil {
		return nil, err
	}
	if header.recorded == 0 || header.recorded > header.size {
		return nil, errors.New("no microphone samples")
	}
	return gateway.MediaWAV(pcm[:header.recorded]), nil
}
