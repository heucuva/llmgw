package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/tetratelabs/wazero"
)

type ManagedTool struct {
	Kind        string       `json:"kind,omitempty"`
	Project     string       `json:"project,omitempty"`
	Verify      string       `json:"verify,omitempty"`
	Command     *WASICommand `json:"command,omitempty"`
	Module      string       `json:"module,omitempty"`
	SHA256      string       `json:"sha256,omitempty"`
	Description string       `json:"description"`
	Users       []string     `json:"users"`
}

type WASICommand struct {
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Mounts     []string          `json:"mounts,omitempty"`
	Background bool              `json:"background,omitempty"`
}

func ValidateLocalPath(path string) error {
	if !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return errors.New("expected an absolute local path")
	}

	return nil
}

func validatePinnedFile(path, checksum string) error {
	if err := ValidateLocalPath(path); err != nil {
		return err
	}

	digest, err := hex.DecodeString(checksum)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("expected a 64-digit hexadecimal SHA-256 checksum")
	}

	return nil
}

func readPinnedFile(path, checksum string, limit int64) ([]byte, error) {
	if err := validatePinnedFile(path, checksum); err != nil {
		return nil, err
	}

	data, err := ReadLocalFile(path, limit)
	if err != nil {
		return nil, err
	}

	digest := sha256.Sum256(data)
	if !strings.EqualFold(checksum, hex.EncodeToString(digest[:])) {
		return nil, errors.New("checksum mismatch")
	}

	return data, nil
}

func ReadLocalFile(path string, limit int64) ([]byte, error) {
	if err := ValidateLocalPath(path); err != nil {
		return nil, err
	}

	if limit <= 0 || limit >= math.MaxInt {
		return nil, errors.New("expected a positive, representable file size limit")
	}

	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("expected a regular file within the size limit")
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open file")
	}

	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("file changed during open")
	}

	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("cannot read file within the size limit")
	}

	return data, nil
}

func (tool ManagedTool) compile(ctx context.Context, engine wazero.Runtime, limit int64) (wazero.CompiledModule, error) {
	data, err := readPinnedFile(tool.Module, tool.SHA256, limit)
	if err != nil {
		return nil, err
	}

	compiled, err := engine.CompileModule(ctx, data)
	if err != nil {
		return nil, errors.New("invalid WebAssembly module or memory limit")
	}

	start := compiled.ExportedFunctions()["_start"]
	if start == nil || len(start.ParamTypes()) != 0 || len(start.ResultTypes()) != 0 || len(compiled.ImportedMemories()) != 0 {
		return nil, errors.New("expected a standalone WASI command with _start")
	}

	return compiled, nil
}
