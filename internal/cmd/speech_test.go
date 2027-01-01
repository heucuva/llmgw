package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testSpeech struct {
	plays int
	voice string
	text  string
}

func (engine *testSpeech) voices(ctx context.Context) ([]speechVoice, error) {
	return []speechVoice{{ID: "second"}, {ID: "first", Default: true}}, ctx.Err()
}

func (engine *testSpeech) play(ctx context.Context, voice string, data []byte) error {
	engine.plays++
	engine.voice, engine.text = voice, string(data)
	return ctx.Err()
}

func TestSpeechCommand(t *testing.T) {
	const text = "<speak>private text</speak>"
	dir := t.TempDir()
	path := filepath.Join(dir, "speech.txt")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}

	engine := new(testSpeech)
	invoke := func(success bool, args ...string) string {
		t.Helper()
		command := speechCommand(engine)
		command.SilenceErrors, command.SilenceUsage = true, true
		var out strings.Builder
		command.SetOut(&out)
		command.SetArgs(args)
		err := command.ExecuteContext(t.Context())
		if (err == nil) != success || strings.Contains(out.String(), "private") || !success && out.Len() != 0 {
			t.Fatal("unexpected speech result", err)
		}

		return out.String()
	}
	invoke(true, "voices")
	var report struct {
		Voice  speechVoice
		Bytes  int
		Played bool
	}
	if json.Unmarshal([]byte(invoke(true, "read", path)), &report) != nil || report.Played || report.Voice.ID != "first" || report.Bytes != len(text) {
		t.Fatal("incorrect silent read report")
	}

	invoke(true, "read", path, "--voice", "second", "--play=false")
	invoke(false, "read", path, "--voice", "Second", "--play")
	invoke(false, "read", path, "--voice=", "--play")
	invoke(false, "read", path, "--text-bytes", "1", "--play")
	invoke(false, "read", path, "--timeout", "0s", "--play")
	invoke(false, "read", dir, "--play")
	if engine.plays != 0 {
		t.Fatal("unexpected playback")
	}

	if json.Unmarshal([]byte(invoke(true, "read", path, "--voice", "second", "--play")), &report) != nil || !report.Played || engine.plays != 1 || engine.voice != "second" || engine.text != text {
		t.Fatal("explicit playback was not bound to exact voice and text")
	}

	for _, invalid := range []string{"", " \r\n", "a\x00b", "\xff"} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}

		invoke(false, "read", path, "--play")
	}

	if engine.plays != 1 {
		t.Fatal("spoke invalid input")
	}
}
