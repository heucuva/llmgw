package console

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow/setup"
)

type SetupWizard struct {
	Handler http.Handler
	URL     string
	Done    chan struct{}
	Result  setup.Result
	Err     error

	version        string
	beforeSave     func(gateway.Config, gateway.Config) error
	readPassphrase func(bool) ([]byte, error)
}

func NewSetupWizard(host string, options setup.Options) (*SetupWizard, error) {
	config, original, err := options.Inspect()
	if err != nil {
		return nil, err
	}

	key := rand.Text()
	console := &Console{
		host: host, profile: options.Path, digest: sha256.Sum256([]byte(key)),
		SetupOnly: original == nil, timing: config.Runtime.WithDefaults(),
	}
	console.wizard = &SetupWizard{
		Handler: console, URL: "http://" + host + "/#" + key, Done: make(chan struct{}),
		version: revision(original), beforeSave: options.BeforeSave, readPassphrase: options.ReadPassphrase,
	}
	return console.wizard, nil
}

func (console *Console) serveWizard(out http.ResponseWriter, req *http.Request) {
	switch req.Method + " " + req.URL.Path {
	case "GET /":
		http.ServeFileFS(out, req, files, "assets/wizard.html")
	case "GET /wizard.js", "GET /setup.js", "GET /theme.js", "GET /vendor.js", "GET /style.css", "GET /manrope.woff2":
		http.ServeFileFS(out, req, files, "assets"+req.URL.Path)
	case "POST /api/setup":
		key, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok || !console.authorized(key) {
			http.Error(out, "Open the full setup link printed in the terminal", http.StatusUnauthorized)
			return
		}

		console.setup(out, req)
	default:
		http.NotFound(out, req)
	}
}

// Replay answers against the same profile revision. Abandoning a wizard
// leaves no server-side session, uploaded catalog or partially saved profile.
func (console *Console) setup(out http.ResponseWriter, req *http.Request) {
	var input struct {
		Cancel     bool `json:"cancel"`
		ModelTable bool `json:"model_table"`
		Answers    []struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		} `json:"answers"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(console.runtime().ConsoleBytes)))
	if err != nil || codec.Decode(data, &input) != nil {
		http.Error(out, "Invalid setup answers; check runtime.console_bytes", http.StatusBadRequest)
		return
	}

	console.profileMu.Lock()
	defer console.profileMu.Unlock()
	wizard := console.wizard
	var readPassphrase func(bool) ([]byte, error)
	if wizard != nil {
		readPassphrase = wizard.readPassphrase
		select {
		case <-wizard.Done:
			http.Error(out, "Setup finished", http.StatusGone)
			return
		default:
		}
	}

	if input.Cancel {
		if wizard != nil {
			wizard.Err = setup.ErrCanceled
			defer close(wizard.Done)
		}

		respond(out, map[string]bool{"canceled": true})
		return
	}

	paused := errors.New("waiting for setup input")
	var question setup.Prompt
	var version string
	if console.setupSaved {
		http.Error(out, "Profile saved; restart serve with the saved file", http.StatusConflict)
		return
	}

	if console.SetupOnly {
		if _, err := os.Lstat(console.profile); !os.IsNotExist(err) {
			http.Error(out, "Profile already created; restart serve", http.StatusConflict)
			return
		}

		version = `"new"`
		if len(input.Answers) != 0 && req.Header.Get("If-Match") != version {
			http.Error(out, setup.ErrChanged.Error(), http.StatusPreconditionFailed)
			return
		}
	}

	result, err := setup.Run(req.Context(), setup.Options{
		Path:           console.profile,
		ModelTable:     input.ModelTable,
		ReadPassphrase: readPassphrase,
		Authorize: func(_ gateway.Config, original []byte) error {
			if console.SetupOnly {
				return setup.ErrChanged
			}

			version = revision(original)
			if wizard != nil && version != wizard.version {
				return setup.ErrChanged
			}

			if len(input.Answers) != 0 && req.Header.Get("If-Match") != version {
				return setup.ErrChanged
			}

			return nil
		},
		Ask: func(prompt setup.Prompt) (string, error) {
			if version == "" {
				return "", setup.ErrChanged
			}

			if len(input.Answers) == 0 {
				question = prompt
				return "", paused
			}

			answer := input.Answers[0]
			input.Answers = input.Answers[1:]
			if answer.ID != prompt.ID {
				return "", errors.New("unexpected setup answer; start again")
			}

			return answer.Value, nil
		},
		BeforeSave: func(previous, next gateway.Config) error {
			if len(input.Answers) != 0 {
				return errors.New("unexpected answers after confirmation")
			}

			if wizard != nil && wizard.beforeSave != nil {
				return wizard.beforeSave(previous, next)
			}

			if next.Admin != nil && next.Admin.Vault != nil {
				if _, err := os.Stat(next.Admin.Vault.Vault); err != nil {
					return errors.New("select an existing administration vault or initialize it with CLI setup")
				}
			}

			return nil
		},
	})
	if wizard != nil && (err == nil || errors.Is(err, setup.ErrCanceled)) {
		wizard.Result, wizard.Err = result, err
		defer close(wizard.Done)
	}

	switch {
	case errors.Is(err, paused):
		out.Header().Set("ETag", version)
		respond(out, map[string]any{"prompt": question})
	case errors.Is(err, setup.ErrCanceled):
		respond(out, map[string]bool{"canceled": true})
	case errors.Is(err, setup.ErrChanged):
		http.Error(out, err.Error(), http.StatusPreconditionFailed)
	case err != nil:
		http.Error(out, err.Error(), http.StatusUnprocessableEntity)
	default:
		saved := map[string]any{"file": filepath.Base(result.Destination)}
		if console.SetupOnly || result.Destination != console.profile {
			// The running console and its profile monitor are bound to the old path.
			console.setupSaved = true
			saved["backup"] = result.Backup
			saved["created"], saved["migrated"] = console.SetupOnly, !console.SetupOnly
		} else {
			for name, value := range console.profileSaved(result.Config, result.Backup) {
				saved[name] = value
			}
		}

		if len(result.MissingEnvs) != 0 {
			saved["missing_envs"] = result.MissingEnvs
		}

		if len(result.ListenerKey) != 0 {
			saved["key_name"] = result.KeyName
			if wizard == nil {
				defer clear(result.ListenerKey)
				saved["listener_key"] = string(result.ListenerKey)
			}
		}

		respond(out, saved)
	}
}
