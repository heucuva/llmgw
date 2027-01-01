package console

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/profile"
)

func revision(data []byte) string {
	return fmt.Sprintf(`"%x"`, sha256.Sum256(data))
}

func (console *Console) readProfile(out http.ResponseWriter, req *http.Request) {
	data, err := os.ReadFile(console.profile)
	if err != nil {
		http.Error(out, "Cannot read profile", http.StatusServiceUnavailable)
		return
	}

	out.Header().Set("Content-Type", "text/plain; charset=utf-8")
	out.Header().Set("ETag", revision(data))
	out.Write(data)
}

func (console *Console) reload(out http.ResponseWriter, req *http.Request) {
	if console.Profiles == nil {
		http.Error(out, "Profile monitoring is unavailable", http.StatusServiceUnavailable)
		return
	}

	console.profileMu.Lock()
	defer console.profileMu.Unlock()
	if err := console.Profiles.Request(req.Header.Get("If-Match")); err != nil {
		http.Error(out, err.Error(), http.StatusConflict)
		return
	}

	out.WriteHeader(http.StatusAccepted)
}

func (console *Console) saveProfile(out http.ResponseWriter, req *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(console.runtime().ConsoleBytes)))
	if err != nil {
		http.Error(out, "Cannot read profile; check runtime.console_bytes", http.StatusBadRequest)
		return
	}

	console.profileMu.Lock()
	defer console.profileMu.Unlock()
	path := console.profile
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		http.Error(out, "Only regular profiles can be replaced", http.StatusConflict)
		return
	}

	original, err := os.ReadFile(path)
	if err != nil || req.Header.Get("If-Match") != revision(original) {
		http.Error(out, "Profile changed on disk. Reload before saving.", http.StatusPreconditionFailed)
		return
	}

	staged, err := os.CreateTemp(filepath.Dir(path), ".llmgw-web-*"+filepath.Ext(path))
	if err != nil {
		http.Error(out, "Cannot stage profile", http.StatusInternalServerError)
		return
	}

	defer os.Remove(staged.Name())
	_, err = staged.Write(data)
	if closeErr := staged.Close(); err != nil || closeErr != nil {
		http.Error(out, "Cannot write staged profile", http.StatusInternalServerError)
		return
	}

	config, err := gateway.Load(staged.Name())
	if err != nil {
		http.Error(out, err.Error(), http.StatusUnprocessableEntity)
		return
	}

	if bytes.Equal(original, data) {
		out.Header().Set("ETag", revision(data))
		out.WriteHeader(http.StatusNoContent)
		return
	}

	backup, err := profile.VerifiedBackup(path, "web", original)
	if err != nil {
		http.Error(out, "Backup failed; profile unchanged", http.StatusInternalServerError)
		return
	}

	if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, original) {
		http.Error(out, "Profile changed on disk. Reload before saving.", http.StatusPreconditionFailed)
		return
	}

	if err := os.Rename(staged.Name(), path); err != nil {
		http.Error(out, "Cannot replace profile", http.StatusInternalServerError)
		return
	}

	out.Header().Set("ETag", revision(data))
	respond(out, console.profileSaved(config, backup))
}

func (console *Console) profileSaved(config gateway.Config, backup string) map[string]string {
	result := map[string]string{"backup": backup}
	if console.Profiles != nil {
		result["state"] = console.Profiles.Check().State
	} else if console.gateway == nil {
		console.controlMu.Lock()
		console.listen, console.keyConfig, console.timing = config.Listen, config.APIKeys, config.Runtime.WithDefaults()
		console.controlMu.Unlock()
	}

	return result
}
