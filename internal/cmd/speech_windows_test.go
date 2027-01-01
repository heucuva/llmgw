package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-ole/go-ole"
)

func TestWindowsSpeechVoices(t *testing.T) {
	engine := nativeSpeech{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := engine.voices(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation before accessing speech", err)
	}

	voices, err := engine.voices(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(voices) == 0 {
		t.Skip("no installed Windows voices")
	}

	seen := make(map[string]bool)
	defaults := 0
	for _, voice := range voices {
		if voice.ID == "" || seen[voice.ID] || voice.Language == "" || voice.Name == "" {
			t.Fatal("incomplete or duplicate voice")
		}

		seen[voice.ID] = true
		if voice.Default {
			defaults++
		}
	}

	if defaults != 1 {
		t.Fatal("expected one system default voice")
	}
}

func TestWindowsSpeechSynthesis(t *testing.T) {
	if os.Getenv("LLMGW_TEST_WINDOWS_SPEECH") != "1" {
		t.Skip("set LLMGW_TEST_WINDOWS_SPEECH=1 to synthesize synthetic text in memory without playback")
	}

	const sample = "sample \U0001d11e text"
	value, err := speechString(sample)
	if err != nil {
		t.Fatal(err)
	}

	defer ole.DeleteHString(value)
	if value.String() != sample {
		t.Fatal("lost text after non-BMP character")
	}

	engine := nativeSpeech{audioBytes: 4 << 20, interval: 10 * time.Millisecond}
	voices, err := engine.voices(t.Context())
	if err != nil || len(voices) == 0 {
		t.Fatal("missing local speech runtime", err)
	}

	if _, err := engine.audio(t.Context(), "absent-id", []byte("test")); err == nil {
		t.Fatal("used another voice in place of missing voice")
	}

	audio, err := engine.audio(t.Context(), voices[0].ID, []byte(sample))
	if err != nil || len(audio) <= 44 {
		t.Fatal("missing synthesized WAVE data", err)
	}

	clear(audio)
	engine.audioBytes = 1
	if _, err := engine.audio(t.Context(), voices[0].ID, []byte("test")); err == nil {
		t.Fatal("ignored audio limit")
	}
}

func TestWindowsSpeechInterrupt(t *testing.T) {
	engine := nativeSpeech{interval: time.Millisecond}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopped) })
	output := func(data []byte) error {
		if data == nil {
			stop()
			return nil
		}

		cancel()
		<-stopped
		return nil
	}
	if err := engine.playWave(ctx, []byte("simulated"), output); !errors.Is(err, context.Canceled) {
		t.Fatal("failed to stop on cancellation", err)
	}

	if err := engine.playWave(ctx, []byte("sample"), func([]byte) error {
		t.Error("started canceled playback")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatal("incorrect canceled playback result", err)
	}
}

func TestWindowsSpeechCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.txt")
	if err := os.WriteFile(path, []byte("synthetic-private"), 0600); err != nil {
		t.Fatal(err)
	}

	invoke := func(success bool, args ...string) string {
		t.Helper()
		application := new(app)
		command := application.root()
		var out strings.Builder
		command.SetOut(&out)
		command.SetArgs(append([]string{"speech"}, args...))
		err := command.ExecuteContext(t.Context())
		if (err == nil) != success || success && application.path != "" || !success && out.Len() != 0 || strings.Contains(out.String(), "synthetic-private") {
			t.Fatal("unexpected speech CLI result", err)
		}

		return out.String()
	}
	invoke(false, "read", path, "--admin-browser")
	invoke(false, "read", path, "--config", "unused")
	invoke(false, "read", path, "--audio-bytes", "0")
	invoke(false, "read", path, "--poll-interval", "0s")
	var voices []speechVoice
	if err := json.Unmarshal([]byte(invoke(true, "voices")), &voices); err != nil {
		t.Fatal(err)
	}

	if len(voices) == 0 {
		t.Skip("no installed Windows voices")
	}

	data := invoke(true, "read", path, "--voice", voices[0].ID)
	if !strings.Contains(data, `"played":false`) {
		t.Fatal("validation did not report silent mode")
	}
}
