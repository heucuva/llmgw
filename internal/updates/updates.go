// Package updates stages signed, platform-specific releases independently of user data.
package updates

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/codec"
)

const MaxBinary = 256 << 20

type Options struct {
	Directory, Channel, Key, Source, Revision string
	Client                                    *http.Client
	Publishers                                map[string]string
}

type state struct {
	Channel, Key, Active, Previous string
	Highest                        uint64
}

var (
	leaf    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,126}$`)
	invalid = errors.New("untrusted, damaged or incompatible release")
)

func executable() string {
	if runtime.GOOS == "windows" {
		return "llmgw.exe"
	}
	return "llmgw"
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (o Options) verify(data []byte) (Manifest, error) {
	var env Envelope
	var m Manifest
	key, err := hex.DecodeString(o.Key)
	if err != nil || len(key) != ed25519.PublicKeySize || codec.Decode(data, &env) != nil ||
		!ed25519.Verify(key, env.Message, env.Signature) || codec.Decode(env.Message, &m) != nil ||
		m.Version != 1 || m.Sequence == 0 || m.Platform != runtime.GOOS+"-"+runtime.GOARCH || m.Channel != o.Channel ||
		len(m.Artifacts) == 0 || len(m.Artifacts) > 32 {
		return m, invalid
	}
	seen := make(map[string]bool)
	var total int64
	for i, a := range m.Artifacts {
		name := strings.ToLower(a.File)
		sum, err := hex.DecodeString(a.SHA256)
		if !leaf.MatchString(a.File) || !filepath.IsLocal(a.File) || seen[name] || err != nil || len(sum) != 32 ||
			a.Size < 1 || a.Size > MaxBinary || name == "release.json" || strings.HasSuffix(name, ".") ||
			i == 0 && (a.File != executable() || a.ExtensionAPI != "") ||
			i > 0 && (a.ExtensionAPI != extension.Version || !strings.HasSuffix(name, ".llmgw")) {
			return m, invalid
		}
		total += a.Size
		seen[name] = true
	}
	if total > MaxBinary {
		return m, invalid
	}
	return m, nil
}

func read(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, invalid
	}
	return data, nil
}

func local(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, invalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return read(f, limit)
}

func (o Options) fetch(ctx context.Context, name string, limit int64) ([]byte, error) {
	if !strings.Contains(o.Source, "://") {
		path := o.Source
		if name != "" {
			path = filepath.Join(filepath.Dir(path), name)
		}
		return local(path, limit)
	}
	u, err := url.Parse(o.Source)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid
	}
	if name != "" {
		u = u.ResolveReference(&url.URL{Path: name})
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if o.Client != nil {
		client.Transport = o.Client.Transport
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, errors.New("release server refused the request")
	}
	return read(response.Body, limit)
}

func replace(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".publish-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (o Options) stage(ctx context.Context, raw []byte, m Manifest) error {
	path := filepath.Join(o.Directory, digest(raw))
	if _, err := os.Lstat(path); err == nil {
		_, _, err = o.load(digest(raw))
		return err
	}
	tmp, err := os.MkdirTemp(o.Directory, ".stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, a := range m.Artifacts {
		data, err := o.fetch(ctx, a.File, a.Size)
		if err != nil {
			return err
		}
		if !a.valid(data) {
			return invalid
		}
		if a.ExtensionAPI != "" {
			if err := o.verifyPublisher(data); err != nil {
				return err
			}
		}
		if err := replace(filepath.Join(tmp, a.File), data, 0600); err != nil {
			return err
		}
	}
	if err := replace(filepath.Join(tmp, "release.json"), raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (o Options) verifyPublisher(data []byte) error {
	var pkg extension.Package
	if codec.Decode(data, &pkg) != nil {
		return invalid
	}

	key, err := hex.DecodeString(o.Publishers[pkg.Manifest.Publisher])
	if err != nil || pkg.Verify(key) != nil {
		return errors.New("missing publisher pin or invalid extension package")
	}

	return nil
}

func (o Options) load(id string) (Manifest, []byte, error) {
	var empty Manifest
	if id == "" {
		return empty, nil, nil
	}
	if len(id) != 64 || !leaf.MatchString(id) {
		return empty, nil, invalid
	}
	dir := filepath.Join(o.Directory, id)
	raw, err := local(filepath.Join(dir, "release.json"), 1<<20)
	if err != nil || digest(raw) != id {
		return empty, nil, invalid
	}
	m, err := o.verify(raw)
	if err != nil {
		return empty, nil, err
	}
	var binary []byte
	for i, a := range m.Artifacts {
		data, err := local(filepath.Join(dir, a.File), a.Size)
		if err != nil || !a.valid(data) {
			return empty, nil, invalid
		}
		if i != 0 {
			if err := o.verifyPublisher(data); err != nil {
				return empty, nil, err
			}
		}
		if i == 0 {
			binary = data
		}
	}
	return m, binary, nil
}

func (o Options) Run(ctx context.Context, action string) (Status, error) {
	var report Status
	if o.Directory == "" || (o.Channel != "stable" && o.Channel != "preview") {
		return report, invalid
	}
	if action == "stage" {
		if err := os.MkdirAll(o.Directory, 0700); err != nil {
			return report, err
		}
	}
	if action != "check" && action != "status" {
		lock := flock.New(filepath.Join(o.Directory, ".update.lock"))
		defer lock.Close()
		if ok, err := lock.TryLock(); err != nil || !ok {
			return report, errors.New("update directory busy or unavailable")
		}
	}
	current := filepath.Join(o.Directory, "active.json")
	journal := filepath.Join(o.Directory, "pending.json")
	target := filepath.Join(o.Directory, executable())
	s := state{Channel: o.Channel, Key: o.Key}
	raw, err := local(current, 4096)
	if err == nil {
		if codec.Decode(raw, &s) != nil || s.Channel != o.Channel || s.Key != o.Key {
			return report, invalid
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	active, old, err := o.load(s.Active)
	if err != nil {
		return report, err
	}
	previous, _, err := o.load(s.Previous)
	if err != nil {
		return report, err
	}
	report.Installed, report.Previous, report.Revision = active.Sequence, previous.Sequence, s.Active
	if s.Highest < max(active.Sequence, previous.Sequence) {
		return report, invalid
	}
	pending, err := local(journal, 4096)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	report.Interrupted = err == nil
	if action == "status" {
		if !report.Interrupted {
			actual, err := local(target, MaxBinary)
			if s.Active == "" && !errors.Is(err, os.ErrNotExist) || s.Active != "" && (err != nil || !bytes.Equal(actual, old)) {
				return report, errors.New("installed file changed or is not managed")
			}
		}
		report.Extensions = active.extensions()
		return report, nil
	}
	if report.Interrupted && action != "recover" {
		return report, errors.New("recover the interrupted update first")
	}
	before := s
	switch action {
	case "check", "stage":
		raw, err := o.fetch(ctx, "", 1<<20)
		if err != nil {
			return report, err
		}
		m, err := o.verify(raw)
		if err != nil {
			return report, err
		}
		report.Candidate, report.Revision, report.Available = m.Sequence, digest(raw), m.Sequence > s.Highest
		report.Extensions = m.extensions()
		if action == "stage" {
			if !report.Available {
				return report, errors.New("release sequence is not newer")
			}
			return report, o.stage(ctx, raw, m)
		}
		return report, nil
	case "install", "apply":
		m, _, err := o.load(o.Revision)
		if err != nil || m.Sequence <= s.Highest || (action == "install") != (s.Active == "") {
			return report, invalid
		}
		s.Previous, s.Active, s.Highest = s.Active, o.Revision, m.Sequence
	case "rollback":
		if s.Previous == "" {
			return report, errors.New("no previous release")
		}
		s.Active, s.Previous = s.Previous, s.Active
	case "uninstall":
		if s.Active == "" {
			return report, invalid
		}
		s.Previous, s.Active = s.Active, ""
	case "recover":
		s = state{}
		if !report.Interrupted || codec.Decode(pending, &s) != nil || s.Channel != o.Channel || s.Key != o.Key {
			return report, invalid
		}
	default:
		return report, errors.New("invalid update action")
	}
	next, data, err := o.load(s.Active)
	if err != nil {
		return report, err
	}
	if report.Interrupted && before != s {
		promotion := next.Sequence > before.Highest && next.Sequence == s.Highest
		rollback := before.Previous != "" && s.Active == before.Previous && s.Highest == before.Highest
		removal := before.Active != "" && s.Active == "" && s.Highest == before.Highest
		if s.Previous != before.Active || !(promotion || rollback || removal) {
			return report, invalid
		}
	}

	existing, err := local(target, MaxBinary)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	if !bytes.Equal(existing, old) && !(report.Interrupted && bytes.Equal(existing, data)) || err == nil && len(existing) == 0 {
		return report, errors.New("installed file changed or is not managed")
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return report, err
	}
	if !report.Interrupted {
		if err := replace(journal, encoded, 0600); err != nil {
			return report, err
		}
	}
	if s.Active != "" {
		if err := replace(target, data, 0755); err != nil {
			return report, err
		}
	} else if existing != nil {
		if err := os.Remove(target); err != nil {
			return report, err
		}
	}
	if err := replace(current, encoded, 0600); err != nil {
		return report, err
	}
	if err := os.Remove(journal); err != nil {
		return report, err
	}
	if before != s {
		report.Previous = active.Sequence
	}
	report.Interrupted, report.Installed, report.Revision = false, next.Sequence, s.Active
	report.Extensions = next.extensions()
	return report, nil
}
