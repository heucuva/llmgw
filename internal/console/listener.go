package console

import (
	"cmp"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/profile"
)

const consoleSettingsVersion = 1

type listenerName struct {
	Username string `json:"username"`
	Name     string `json:"name"`
}

func (name listenerName) matches(entry apikey.Entry) bool {
	return entry.Username == name.Username && entry.Name == name.Name
}

type consoleSettings struct {
	Version      int          `json:"version"`
	LastListener listenerName `json:"last_listener"`
}

func (console *Console) configureListener() {
	selectable, remember, path := console.gateway.ConsoleListenerPolicy()
	console.selectable = selectable
	console.settingsFile = ""
	if selectable && remember {
		console.settingsFile = cmp.Or(path, console.profile+".console.json")
	}
}

func readSettings(path string) (consoleSettings, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return consoleSettings{Version: consoleSettingsVersion}, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return consoleSettings{}, errors.New("cannot read console settings")
	}

	var settings consoleSettings
	if profile.Read(path, &settings) != nil || settings.Version != consoleSettingsVersion {
		return consoleSettings{}, errors.New("unsupported console settings")
	}

	return settings, nil
}

func (console *Console) lastListener() listenerName {
	path := console.settingsFile
	if path == "" {
		return listenerName{}
	}

	console.settingsMu.Lock()
	defer console.settingsMu.Unlock()
	settings, _ := readSettings(path)
	return settings.LastListener
}

func (console *Console) rememberListener(entry apikey.Entry) error {
	path := console.settingsFile
	if path == "" {
		return nil
	}

	console.settingsMu.Lock()
	defer console.settingsMu.Unlock()
	settings, err := readSettings(path)
	if err != nil || settings.LastListener.matches(entry) {
		return err
	}

	settings.LastListener = listenerName{Username: entry.Username, Name: entry.Name}
	return (profile.Document{Settings: settings}).Write(path, false)
}

func (console *Console) selectListener(out http.ResponseWriter, req *http.Request) {
	if console.keys == nil || console.settingsFile == "" {
		http.Error(out, "Listener preferences are disabled", http.StatusForbidden)
		return
	}

	if req.Header.Get("X-LLMGW-Key-Name") == "" || len(req.Header.Values("X-LLMGW-Key")) != 0 {
		http.Error(out, "Select a listener by name", http.StatusBadRequest)
		return
	}

	entry, ok := console.resolveListener(out, req)
	if !ok {
		return
	}

	if console.rememberListener(entry) != nil {
		http.Error(out, "Could not save the listener preference.", http.StatusInternalServerError)
		return
	}

	out.WriteHeader(http.StatusNoContent)
}

func (console *Console) listener(out http.ResponseWriter, req *http.Request) (apikey.Entry, bool) {
	entry, ok := console.resolveListener(out, req)
	if ok && entry.ID != "" && console.rememberListener(entry) != nil {
		out.Header().Set("X-LLMGW-Settings", "failed")
	}

	return entry, ok
}

func (console *Console) resolveListener(out http.ResponseWriter, req *http.Request) (apikey.Entry, bool) {
	if console.keys == nil && console.keyConfig == nil {
		return apikey.Entry{}, true
	}
	if console.keys == nil {
		http.Error(out, "API key vault unavailable", http.StatusServiceUnavailable)
		return apikey.Entry{}, false
	}

	tokens := req.Header.Values("X-LLMGW-Key")
	names := req.Header.Values("X-LLMGW-Key-Name")
	var entry apikey.Entry
	var err error
	switch {
	case len(tokens) == 1 && len(names) == 0:
		entry, err = console.keys.Authenticate(tokens[0])
	case len(tokens) == 0 && len(names) == 1 && console.selectable:
		username, name, ok := strings.Cut(names[0], "/")
		if ok && name != "" {
			choice := listenerName{Username: username, Name: name}
			var entries []apikey.Entry
			entries, err = console.keys.List()
			for _, candidate := range entries {
				if choice.matches(candidate) && !candidate.Expired(time.Now()) {
					entry = candidate
					break
				}
			}
		}
	}

	if err != nil {
		http.Error(out, "API key vault unavailable", http.StatusServiceUnavailable)
		return apikey.Entry{}, false
	}
	if entry.ID == "" {
		out.Header().Set("X-LLMGW-Listener", "required")
		http.Error(out, "Valid listener API key required", http.StatusUnauthorized)
		return apikey.Entry{}, false
	}

	return entry, true
}
