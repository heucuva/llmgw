package cmd

import (
	"context"
	"errors"
	"math"
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"golang.org/x/sys/windows"
)

var (
	synthesizerIID = ole.NewGUID("{CE9F7C76-97F4-4CED-AD68-D51C458E45C6}")
	asyncInfoIID   = ole.NewGUID("{00000036-0000-0000-C000-000000000046}")
	streamIID      = ole.NewGUID("{0000000C-0000-0000-C000-000000000046}")
	createString   = speechRuntime.NewProc("WindowsCreateString")
	createStream   = windows.NewLazySystemDLL("shcore.dll").NewProc("CreateStreamOverRandomAccessStream")
	streamLibrary  = windows.NewLazySystemDLL("shlwapi.dll")
	streamSize     = streamLibrary.NewProc("IStream_Size")
	streamRead     = streamLibrary.NewProc("IStream_Read")
)

type synthesizerTable struct {
	ole.IInspectableVtbl
	synthesize, synthesizeMarkup, setVoice, voice uintptr
}

type speechOperationTable struct {
	ole.IInspectableVtbl
	setCompleted, completed, results uintptr
}

type speechStatusTable struct {
	ole.IInspectableVtbl
	id, status, errorCode, cancel, close uintptr
}

func speechString(text string) (ole.HString, error) {
	data, err := windows.UTF16FromString(text)
	if err != nil || len(data)-1 > math.MaxInt32 {
		return 0, errors.New("invalid speech input")
	}

	defer clear(data)
	var value ole.HString
	status, _, _ := createString.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)-1), uintptr(unsafe.Pointer(&value)))
	if int32(status) < 0 {
		return 0, ole.NewError(status)
	}

	return value, nil
}

func speechWave(stream *ole.IInspectable, limit int64) ([]byte, error) {
	var reader *ole.IUnknown
	status, _, _ := createStream.Call(uintptr(unsafe.Pointer(stream)), uintptr(unsafe.Pointer(streamIID)), uintptr(unsafe.Pointer(&reader)))
	if int32(status) < 0 {
		return nil, ole.NewError(status)
	}

	defer reader.Release()
	var size uint64
	status, _, _ = streamSize.Call(uintptr(unsafe.Pointer(reader)), uintptr(unsafe.Pointer(&size)))
	if int32(status) < 0 {
		return nil, ole.NewError(status)
	}

	const waveHeader = 12
	if size < waveHeader || size > uint64(limit) || size > math.MaxInt32 {
		return nil, errors.New("speech output outside configured audio size limit")
	}

	data := make([]byte, size)
	status, _, _ = streamRead.Call(uintptr(unsafe.Pointer(reader)), uintptr(unsafe.Pointer(&data[0])), uintptr(size))
	if status != 0 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		clear(data)
		return nil, errors.New("invalid Windows speech stream")
	}

	return data, nil
}

func (engine nativeSpeech) awaitSpeech(ctx context.Context, operation *ole.IInspectable) ([]byte, error) {
	var info *ole.IInspectable
	if err := operation.PutQueryInterface(asyncInfoIID, &info); err != nil {
		return nil, err
	}

	defer info.Release()
	table := speechTable[speechStatusTable](info)
	defer syscall.SyscallN(table.close, uintptr(unsafe.Pointer(info)))
	ticker := time.NewTicker(engine.interval)
	defer ticker.Stop()
	const started = 0
	for {
		state, err := speechValue[int32](info, table.status)
		if err != nil {
			return nil, err
		}

		if state != started {
			break
		}

		select {
		case <-ctx.Done():
			syscall.SyscallN(table.cancel, uintptr(unsafe.Pointer(info)))
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	stream, err := speechValue[*ole.IInspectable](operation, speechTable[speechOperationTable](operation).results)
	if err != nil {
		return nil, err
	}

	defer stream.Release()
	return speechWave(stream, engine.audioBytes)
}

func (engine nativeSpeech) synthesize(ctx context.Context, voice *ole.IInspectable, text string) ([]byte, error) {
	instance, err := ole.RoActivateInstance(speechClass)
	if err != nil {
		return nil, err
	}

	defer instance.Release()
	var synth *ole.IInspectable
	if err := instance.PutQueryInterface(synthesizerIID, &synth); err != nil {
		return nil, err
	}

	defer synth.Release()
	table := speechTable[synthesizerTable](synth)
	status, _, _ := syscall.SyscallN(table.setVoice, uintptr(unsafe.Pointer(synth)), uintptr(unsafe.Pointer(voice)))
	if int32(status) < 0 {
		return nil, ole.NewError(status)
	}

	value, err := speechString(text)
	if err != nil {
		return nil, err
	}

	defer ole.DeleteHString(value)
	var operation *ole.IInspectable
	status, _, _ = syscall.SyscallN(table.synthesize, uintptr(unsafe.Pointer(synth)), uintptr(value), uintptr(unsafe.Pointer(&operation)))
	if int32(status) < 0 {
		return nil, ole.NewError(status)
	}

	defer operation.Release()
	return engine.awaitSpeech(ctx, operation)
}

func (engine nativeSpeech) audio(ctx context.Context, id string, data []byte) ([]byte, error) {
	if engine.interval <= 0 || engine.audioBytes < 1 || engine.audioBytes > math.MaxInt32 {
		return nil, errors.New("invalid synthesis interval or audio byte limit")
	}

	if createString.Find() != nil || createStream.Find() != nil || streamSize.Find() != nil || streamRead.Find() != nil {
		return nil, errors.New("Windows speech streaming is unavailable")
	}

	var audio []byte
	err := visitWindowsVoices(ctx, func(voice speechVoice, info *ole.IInspectable) (bool, error) {
		if voice.ID != id {
			return false, nil
		}

		var err error
		audio, err = engine.synthesize(ctx, info, string(data))
		return true, err
	})
	if err != nil {
		return nil, err
	}

	if audio == nil {
		return nil, errors.New("selected Windows voice is no longer installed")
	}

	return audio, nil
}
