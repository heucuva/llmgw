package profile

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/heucuva/go-llmgw/internal/codec"
)

func isYAML(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		return true
	}

	return false
}

func Read(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	return Decode(path, data, target)
}

func Decode(path string, data []byte, target any) error {
	if isYAML(path) {
		converted, err := codec.YAMLToJSON(data)
		if err != nil {
			return fmt.Errorf("decode YAML config: %w", err)
		}

		data = converted
	}

	if err := codec.Decode(data, target); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}

	return nil
}

const DefaultIndent = 2

type Document struct {
	Indent        int
	Settings      any
	YAMLOverrides any
}

func (document Document) Write(path string, createOnly bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	file, err := os.CreateTemp(dir, ".llmgw-*")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())
	if err := document.encode(file, path); err != nil {
		file.Close()
		return err
	}

	if err := file.Close(); err != nil {
		return err
	}

	if createOnly {
		return os.Link(file.Name(), path)
	}

	return os.Rename(file.Name(), path)
}

func (document Document) encode(out io.Writer, path string) error {
	if document.Indent <= 0 {
		document.Indent = DefaultIndent
	}

	if isYAML(path) {
		return document.writeYAML(out)
	}

	encoder := json.NewEncoder(out)
	encoder.SetIndent("", strings.Repeat(" ", document.Indent))
	return encoder.Encode(document.Settings)
}
