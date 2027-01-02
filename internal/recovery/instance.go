package recovery

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

const (
	MaxArchive  = 192 << 20
	maxExternal = 64 << 20
	magic       = "llmgw/instance/v2\n"
)

type Instance struct {
	Core      []byte     `json:"core"`
	Resources []Resource `json:"resources"`
}

var errResource = errors.New("invalid, linked, protected, changed or oversized recovery resource")

func validName(name string) bool {
	kind, rest, found := strings.Cut(name, "/")
	if !found || (kind != "workspace" && kind != "history" && kind != "artifact") || !fs.ValidPath(rest) || !filepath.IsLocal(filepath.FromSlash(rest)) || strings.ContainsAny(rest, ":\\\x00") {
		return false
	}
	for part := range strings.SplitSeq(rest, "/") {
		if strings.HasPrefix(part, ".") || strings.TrimRight(part, ". ") != part {
			return false
		}
		switch strings.ToLower(filepath.Ext(part)) {
		case ".pem", ".key", ".unlock", ".vault", ".pfx", ".p12":
			return false
		}
	}
	return true
}

func Pack(core []byte, roots map[string]string, excluded []string, single func(*os.File) bool) ([]byte, int, error) {
	instance := Instance{Core: core}
	remaining := int64(maxExternal)
	for kind, dir := range roots {
		if dir == "" {
			continue
		}
		if Path(dir, true) != recoveryPresent || filepath.Dir(dir) == dir {
			return nil, 0, errResource
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, 0, errResource
		}
		defer root.Close()
		err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return errResource
			}
			if path == "." {
				return nil
			}
			name := kind + "/" + path
			if !utf8.ValidString(name) || !validName(name) || entry.Type()&os.ModeSymlink != 0 {
				return errResource
			}
			if entry.IsDir() {
				return nil
			}
			if kind == "history" && strings.HasSuffix(path, ".lock") {
				return nil
			}
			if len(instance.Resources) >= 4096 {
				return errResource
			}
			full := filepath.Join(dir, filepath.FromSlash(path))
			for _, skip := range excluded {
				if skip == "" {
					continue
				}
				absolute, err := filepath.Abs(skip)
				if err != nil || strings.EqualFold(full, absolute) {
					return errResource
				}
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() > remaining {
				return errResource
			}
			f, err := root.Open(filepath.FromSlash(path))
			if err != nil {
				return errResource
			}
			defer f.Close()
			if !single(f) {
				return errResource
			}
			data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
			if err != nil || int64(len(data)) != info.Size() {
				return errResource
			}
			after, err := f.Stat()
			if err != nil || !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) {
				return errResource
			}
			remaining -= info.Size()
			instance.Resources = append(instance.Resources, Resource{name, data})
			return nil
		})
		if err != nil {
			return nil, 0, errResource
		}
	}
	data, err := json.Marshal(instance)
	if err != nil || len(data) > MaxArchive-1024 {
		return nil, 0, errResource
	}
	return append([]byte(magic), data...), len(instance.Resources), nil
}

func Unpack(data []byte) (Instance, bool, error) {
	body, ok := bytes.CutPrefix(data, []byte(magic))
	if !ok {
		return Instance{Core: data}, false, nil
	}
	var instance Instance
	if len(data) > MaxArchive || codec.Decode(body, &instance) != nil || len(instance.Resources) > 4096 {
		return Instance{}, false, errResource
	}
	seen := make(map[string]bool)
	total := 0
	for _, resource := range instance.Resources {
		name := strings.ToLower(resource.Path)
		total += len(resource.Data)
		if !validName(resource.Path) || seen[name] || total > maxExternal {
			return Instance{}, false, errResource
		}
		seen[name] = true
	}
	return instance, true, nil
}

// Publish records exactly what was created for rollback, never an entire tree.
func (i Instance) Publish(dir string, written *[]string) error {
	created := make(map[string]bool)
	for _, resource := range i.Resources {
		if !validName(resource.Path) {
			return errResource
		}

		path := filepath.Join(dir, "recovered", filepath.FromSlash(resource.Path))
		var parents []string
		for p := filepath.Dir(path); p != dir && !created[p]; p = filepath.Dir(p) {
			parents = append(parents, p)
		}

		for _, parent := range slices.Backward(parents) {
			if err := os.Mkdir(parent, 0700); err != nil {
				return errResource
			}

			created[parent] = true
			*written = append(*written, parent)
		}

		if err := apikey.WriteRecoveryFile(path, resource.Data); err != nil {
			return errResource
		}

		*written = append(*written, path)
	}

	return nil
}

func Revision(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
