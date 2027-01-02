// Package extension defines the portable, signed llmgw v2 extension contract.
package extension

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	Version  = "llmgw.extension.v2"
	Filter   = "wasi-text-filter"
	Tool     = "wasi-tool"
	Context  = "wasi-context"
	Command  = "wasi-command"
	Hook     = "wasi-hook"
	Provider = "provider"
	Runtime  = "runtime"
	Service  = "service"
)

type Manifest struct {
	API         string `json:"api_version"`
	Name        string `json:"name"`
	Revision    uint64 `json:"revision"`
	Description string `json:"description"`
	Capability  string `json:"capability"`
	Publisher   string `json:"publisher"`
	Digest      string `json:"sha256"`
}

type Package struct {
	Manifest  Manifest `json:"manifest"`
	Module    []byte   `json:"module,omitempty"`
	Signature []byte   `json:"signature"`
}

func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func Native(capability string) bool {
	return slices.Contains([]string{Provider, Runtime, Service}, capability)
}

var identifier = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,63}$`)

func (m Manifest) Validate() error {
	digest, err := hex.DecodeString(m.Digest)
	if err != nil || len(digest) != sha256.Size || strings.ToLower(m.Digest) != m.Digest ||
		m.API != Version || !identifier.MatchString(m.Publisher) || !identifier.MatchString(m.Name) ||
		m.Revision == 0 || strings.TrimSpace(m.Description) == "" || len(m.Description) > 1024 ||
		strings.IndexFunc(m.Description, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 ||
		!Native(m.Capability) && !slices.Contains([]string{Filter, Tool, Context, Command, Hook}, m.Capability) {
		return errors.New("invalid llmgw extension manifest")
	}

	return nil
}

func Sign(m Manifest, module []byte, key ed25519.PrivateKey) (Package, error) {
	if err := m.Validate(); err != nil {
		return Package{}, err
	}
	if len(key) != ed25519.PrivateKeySize || (Native(m.Capability) && len(module) != 0) ||
		(!Native(m.Capability) && (len(module) == 0 || Digest(module) != m.Digest)) {
		return Package{}, errors.New("invalid signing key or extension artifact")
	}

	data, err := json.Marshal(m)
	if err != nil {
		return Package{}, err
	}
	return Package{m, module, ed25519.Sign(key, data)}, nil
}

func (p Package) Verify(key ed25519.PublicKey) error {
	if err := p.Manifest.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(p.Manifest)
	if err != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, data, p.Signature) {
		return errors.New("untrusted extension publisher or signature")
	}

	if Native(p.Manifest.Capability) {
		if len(p.Module) != 0 {
			return errors.New("service packages may not contain executables")
		}
	} else if len(p.Module) == 0 || Digest(p.Module) != p.Manifest.Digest {
		return errors.New("extension module does not match its manifest")
	}

	return nil
}

type Request struct {
	API       string          `json:"api_version"`
	ID        string          `json:"id"`
	Operation string          `json:"operation"`
	Input     json.RawMessage `json:"input"`
}

type Reply struct {
	API    string          `json:"api_version"`
	ID     string          `json:"id"`
	Output json.RawMessage `json:"output"`
}

// Serve handles one bounded JSON line. The host starts a fresh child per request.
func Serve(in io.Reader, out io.Writer, maxBytes int64, handle func(Request) (json.RawMessage, error)) error {
	if maxBytes < 1 || maxBytes > 64<<20 {
		return errors.New("invalid extension request limit")
	}
	data, err := io.ReadAll(io.LimitReader(in, maxBytes+1))
	var req Request
	if err != nil || int64(len(data)) > maxBytes || bytes.Count(data, []byte{'\n'}) != 1 || !bytes.HasSuffix(data, []byte{'\n'}) ||
		jsonv2.Unmarshal(data, &req, jsonv2.RejectUnknownMembers(true)) != nil || req.API != Version || req.ID == "" || req.Operation == "" || len(req.Input) == 0 {
		return errors.New("invalid extension request")
	}

	output, err := handle(req)
	if err != nil {
		return err
	}
	if !json.Valid(output) {
		return errors.New("invalid extension output")
	}
	return json.NewEncoder(out).Encode(Reply{Version, req.ID, output})
}
