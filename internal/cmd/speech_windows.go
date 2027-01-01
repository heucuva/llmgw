package cmd

import (
	"context"
	"errors"
	"math"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/spf13/cobra"
	"golang.org/x/sys/windows"
)

const speechClass = "Windows.Media.SpeechSynthesis.SpeechSynthesizer"

var (
	speechRuntime = windows.NewLazySystemDLL("combase.dll")
	roInitialize  = speechRuntime.NewProc("RoInitialize")
	roRelease     = speechRuntime.NewProc("RoUninitialize")
	installedIID  = ole.NewGUID("{7D526ECC-7533-4C3F-85BE-888C2BAEEBDC}")
	playSound     = windows.NewLazySystemDLL("winmm.dll").NewProc("PlaySoundW")
)

type nativeSpeech struct {
	interval   time.Duration
	audioBytes int64
}

func init() {
	rootCommands = append(rootCommands, func() *cobra.Command {
		const (
			audioBytes = 64 << 20
			interval   = 25 * time.Millisecond
		)
		engine := new(nativeSpeech)
		command := speechCommand(engine)
		read, _, _ := command.Find([]string{"read"})
		read.Flags().Int64Var(&engine.audioBytes, "audio-bytes", audioBytes, "Maximum synthesized WAVE bytes to load for playback")
		read.Flags().DurationVar(&engine.interval, "poll-interval", interval, "Interval for checking synthesis completion and interrupted playback")
		read.PreRunE = func(cmd *cobra.Command, args []string) error {
			if engine.interval <= 0 || engine.audioBytes <= 0 || engine.audioBytes > math.MaxInt32 {
				return errors.New("expected a positive polling interval and audio size within the Windows limit")
			}

			return nil
		}
		return command
	})
}

type installedVoicesTable struct {
	ole.IInspectableVtbl
	all, defaultVoice uintptr
}

type voiceVectorTable struct {
	ole.IInspectableVtbl
	at, size uintptr
}

type voiceInfoTable struct {
	ole.IInspectableVtbl
	name, id, language uintptr
}

func speechTable[Table any](object *ole.IInspectable) *Table {
	return (*Table)(unsafe.Pointer(object.RawVTable))
}

func speechValue[Value any](object *ole.IInspectable, method uintptr) (Value, error) {
	var result Value
	status, _, _ := syscall.SyscallN(method, uintptr(unsafe.Pointer(object)), uintptr(unsafe.Pointer(&result)))
	if int32(status) < 0 {
		return result, ole.NewError(status)
	}

	return result, nil
}

func voiceString(info *ole.IInspectable, getter uintptr) (string, error) {
	value, err := speechValue[ole.HString](info, getter)
	if err != nil {
		return "", err
	}

	defer ole.DeleteHString(value)
	return value.String(), nil
}

func installedVoice(info *ole.IInspectable, defaultID string) (speechVoice, error) {
	table := speechTable[voiceInfoTable](info)
	id, err := voiceString(info, table.id)
	if err != nil {
		return speechVoice{}, err
	}

	name, err := voiceString(info, table.name)
	if err != nil {
		return speechVoice{}, err
	}

	language, err := voiceString(info, table.language)
	if err != nil {
		return speechVoice{}, err
	}

	return speechVoice{ID: id, Name: name, Language: language, Default: id == defaultID}, nil
}

func visitWindowsVoices(ctx context.Context, visit func(speechVoice, *ole.IInspectable) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if roInitialize.Find() != nil || roRelease.Find() != nil {
		return errors.New("Windows Runtime speech is not supported on this system")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const multithreaded = 1
	status, _, _ := roInitialize.Call(multithreaded)
	if int32(status) < 0 {
		return ole.NewError(status)
	}

	defer roRelease.Call()
	factory, err := ole.RoGetActivationFactory(speechClass, installedIID)
	if err != nil {
		return err
	}

	defer factory.Release()
	catalog := speechTable[installedVoicesTable](factory)
	voices, err := speechValue[*ole.IInspectable](factory, catalog.all)
	if err != nil {
		return err
	}

	defer voices.Release()
	vector := speechTable[voiceVectorTable](voices)
	count, err := speechValue[uint32](voices, vector.size)
	if err != nil || count == 0 {
		return err
	}

	defaultVoice, err := speechValue[*ole.IInspectable](factory, catalog.defaultVoice)
	if err != nil {
		return err
	}

	var defaultID string
	if defaultVoice != nil {
		defer defaultVoice.Release()
		defaultID, err = voiceString(defaultVoice, speechTable[voiceInfoTable](defaultVoice).id)
		if err != nil {
			return err
		}
	}

	for index := range count {
		if err := ctx.Err(); err != nil {
			return err
		}

		var info *ole.IInspectable
		status, _, _ := syscall.SyscallN(vector.at, uintptr(unsafe.Pointer(voices)), uintptr(index), uintptr(unsafe.Pointer(&info)))
		if int32(status) < 0 {
			return ole.NewError(status)
		}

		voice, err := installedVoice(info, defaultID)
		if err != nil {
			info.Release()
			return err
		}

		stop, err := visit(voice, info)
		info.Release()
		if stop || err != nil {
			return err
		}
	}

	return ctx.Err()
}

func (nativeSpeech) voices(ctx context.Context) ([]speechVoice, error) {
	available := make([]speechVoice, 0)
	err := visitWindowsVoices(ctx, func(voice speechVoice, _ *ole.IInspectable) (bool, error) {
		available = append(available, voice)
		return false, nil
	})
	return available, err
}

func windowsSound(audio []byte) error {
	const (
		noDefault = 0x0002
		memory    = 0x0004
	)
	if len(audio) == 0 {
		playSound.Call(0, 0, 0)
		return nil
	}

	ok, _, _ := playSound.Call(uintptr(unsafe.Pointer(&audio[0])), 0, noDefault|memory)
	if ok == 0 {
		return errors.New("Windows audio playback failed")
	}

	return nil
}

func (engine nativeSpeech) playWave(ctx context.Context, audio []byte, output func([]byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	finished := make(chan error, 1)
	go func() {
		if err := ctx.Err(); err != nil {
			finished <- err
			return
		}

		finished <- output(audio)
	}()
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
	}

	ticker := time.NewTicker(engine.interval)
	defer ticker.Stop()
	for {
		_ = output(nil)
		select {
		case <-finished:
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (engine nativeSpeech) play(ctx context.Context, id string, data []byte) error {
	if playSound.Find() != nil {
		return errors.New("Windows audio playback is unavailable")
	}

	audio, err := engine.audio(ctx, id, data)
	if err != nil {
		return err
	}

	defer clear(audio)
	return engine.playWave(ctx, audio, windowsSound)
}
