package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type AgentWorkspace struct {
	MaxBytes units.ByteSize                      `json:"max_bytes"`
	Projects map[string]map[string]WorkspaceFile `json:"projects"`
}

type WorkspaceFile struct {
	Path           string `json:"path"`
	GuidanceSHA256 string `json:"guidance_sha256,omitempty"`
}

type workspaceReference struct {
	Name     string `json:"name"`
	Revision string `json:"revision"`
}

type workspaceSelection struct {
	Files    []workspaceReference `json:"files,omitempty"`
	Guidance bool                 `json:"guidance,omitempty"`
}

var (
	errWorkspace        = errors.New("project file unavailable")
	errWorkspaceChanged = errors.New("project file revision changed")
	errWorkspaceBudget  = errors.New("workspace context exceeds byte limit")
)

func (agent AgentProfile) validWorkspace(limit units.ByteSize) bool {
	w := agent.Workspace
	if w.MaxBytes < 1 || w.MaxBytes > limit || len(w.Projects) == 0 {
		return false
	}

	for project, files := range w.Projects {
		root := agent.Projects[project]
		if ValidateLocalPath(root) != nil || len(files) == 0 {
			return false
		}

		for name, file := range files {
			if !routeName.MatchString(name) || !fs.ValidPath(file.Path) || file.Path == "." ||
				strings.ContainsAny(file.Path, "\\:\x00") || !filepath.IsLocal(filepath.FromSlash(file.Path)) ||
				file.GuidanceSHA256 != "" && validatePinnedFile(root, file.GuidanceSHA256) != nil {
				return false
			}
		}
	}

	return true
}

func (agent AgentProfile) projectText(project, name string, limit int64) (string, string, error) {
	file, ok := agent.Workspace.Projects[project][name]
	if !ok {
		return "", "", errWorkspace
	}

	base := agent.Projects[project]
	if info, err := os.Lstat(base); err != nil || !info.IsDir() {
		return "", "", errWorkspace
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		return "", "", errWorkspace
	}

	defer root.Close()
	var path string
	for part := range strings.SplitSeq(file.Path, "/") {
		path = filepath.Join(path, part)
		info, err := root.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() && !info.Mode().IsRegular() {
			return "", "", errWorkspace
		}
	}

	f, err := root.Open(path)
	if err != nil {
		return "", "", errWorkspace
	}

	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", "", errWorkspace
	}

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	defer clear(data)
	if int64(len(data)) > limit {
		return "", "", errWorkspaceBudget
	}

	if err != nil || !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 || memorySecret(string(data)) {
		return "", "", errWorkspace
	}

	digest := sha256.Sum256(data)
	return string(data), hex.EncodeToString(digest[:]), nil
}

func (agent AgentProfile) workspaceContext(project string, selection workspaceSelection) (string, error) {
	if agent.Workspace == nil || len(agent.Workspace.Projects[project]) == 0 {
		return "", errWorkspace
	}

	refs := slices.Clone(selection.Files)
	if selection.Guidance {
		files := agent.Workspace.Projects[project]
		for _, name := range slices.Sorted(maps.Keys(files)) {
			if hash := files[name].GuidanceSHA256; hash != "" {
				refs = append(refs, workspaceReference{name, hash})
			}
		}

		if len(refs) == len(selection.Files) {
			return "", errWorkspace
		}
	}

	if len(refs) == 0 {
		return "", errWorkspace
	}

	remaining := int64(agent.Workspace.MaxBytes) - int64(len("[]"))
	seen := make(map[string]bool)
	var blocks []string
	for _, ref := range refs {
		if seen[ref.Name] || ref.Revision == "" {
			return "", errWorkspace
		}

		seen[ref.Name] = true
		if remaining < 1 {
			return "", errWorkspaceBudget
		}

		text, revision, err := agent.projectText(project, ref.Name, remaining)
		if err != nil {
			return "", err
		}

		if !strings.EqualFold(revision, ref.Revision) {
			return "", errWorkspaceChanged
		}

		remaining -= int64(len(planJSON(text)))
		if len(blocks) > 0 {
			remaining--
		}

		if remaining < 0 {
			return "", errWorkspaceBudget
		}

		blocks = append(blocks, text)
	}

	return string(planJSON(blocks)), nil
}

func (handler *Handler) serveWorkspace(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	if !directControlRequest(req, handler.policySnapshot().Listen) || req.Context().Value(webChatKey{}) != nil {
		workError(out, errWorkDenied)
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var chat conversation
	err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		session := index.Sessions[req.PathValue("id")]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}

		chat = session.Conversation
		return false, handler.router.checkAgent(chat, entry.Username)
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	agent := handler.router.agents[chat.Agent]
	if agent.Workspace == nil || len(agent.Workspace.Projects[chat.Project]) == 0 {
		sessionError(out, errWorkspace)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	if name := req.PathValue("file"); name != "" {
		text, revision, err := agent.projectText(chat.Project, name, int64(agent.Workspace.MaxBytes))
		if err != nil {
			sessionError(out, err)
			return
		}

		json.NewEncoder(out).Encode(map[string]string{"name": name, "revision": revision, "text": text})
		return
	}

	files := make(map[string]string)
	for name, file := range agent.Workspace.Projects[chat.Project] {
		files[name] = file.GuidanceSHA256
	}

	json.NewEncoder(out).Encode(map[string]any{"files": files, "max_bytes": agent.Workspace.MaxBytes})
}
