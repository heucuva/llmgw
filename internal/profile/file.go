package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/fileops"
	"go.yaml.in/yaml/v3"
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

func VerifiedBackup(path, operation string, original []byte) (string, error) {
	stamp := time.Now().UTC().Format("20060102-150405.000000000")
	backup := path + ".pre-" + operation + "-" + stamp + ".bak"
	file, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}

	_, err = file.Write(original)
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}

	stored, err := os.ReadFile(backup)
	if err != nil || !bytes.Equal(stored, original) {
		return "", errors.New("profile backup did not verify")
	}

	return filepath.Base(backup), nil
}

func ReplaceEntry(path string, data []byte, section, name string, value any, indent int) ([]byte, error) {
	if !isYAML(path) {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil || object == nil {
			return nil, errors.New("expected profile object")
		}

		entries := make(map[string]json.RawMessage)
		if field := object[section]; field != nil && string(field) != "null" {
			if err := json.Unmarshal(field, &entries); err != nil {
				return nil, err
			}
		}

		if value == nil {
			delete(entries, name)
		} else {
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}

			entries[name] = encoded
		}

		if len(entries) == 0 {
			delete(object, section)
		} else {
			encoded, err := json.Marshal(entries)
			if err != nil {
				return nil, err
			}

			object[section] = encoded
		}

		return json.MarshalIndent(object, "", strings.Repeat(" ", indent))
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("expected profile mapping")
	}

	document := Document{Indent: indent}
	find := func(fields *yaml.Node, key string) int {
		for index := 0; index < len(fields.Content); index += 2 {
			if fields.Content[index].Value == key {
				return index
			}
		}

		return len(fields.Content)
	}

	fields := root.Content[0]
	index := find(fields, section)
	if index == len(fields.Content) {
		fields.Content = append(fields.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: section}, &yaml.Node{Kind: yaml.MappingNode})
	}

	entries := fields.Content[index+1]
	if entries.Tag == "!!null" {
		*entries = yaml.Node{Kind: yaml.MappingNode}
	}
	if entries.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a mapping for %s", section)
	}

	position := find(entries, name)
	if value == nil {
		if position < len(entries.Content) {
			entries.Content = append(entries.Content[:position], entries.Content[position+2:]...)
		}
		if len(entries.Content) == 0 {
			fields.Content = append(fields.Content[:index], fields.Content[index+2:]...)
		}
	} else {
		var next yaml.Node
		if err := yamlSettings(value, &next); err != nil {
			return nil, err
		}
		if err := document.formatYAML(next.Content[0], nil); err != nil {
			return nil, err
		}

		if position == len(entries.Content) {
			entries.Content = append(entries.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, next.Content[0])
		} else {
			entries.Content[position+1] = next.Content[0]
		}
	}

	var out bytes.Buffer
	if err := document.encodeYAML(&out, &root); err != nil {
		return nil, err
	}

	return out.Bytes(), nil
}

type Document struct {
	Indent        int
	Settings      any
	YAMLOverrides any
	ReplaceRetry  fileops.Retry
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
		return fileops.PublishNew(file.Name(), path)
	}

	return document.ReplaceRetry.Rename(file.Name(), path)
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
