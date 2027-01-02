package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	skillFilename         = "SKILL.md"
	skillNameLimit        = 64
	skillDescriptionLimit = 1024
	skillRequirementLimit = 500
)

var skillName = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{Nd}]+(-[\p{Ll}\p{Lo}\p{Nd}]+)*$`)

type SkillInspection struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Bytes       int      `json:"bytes"`
	SHA256      string   `json:"sha256"`
	Unsupported []string `json:"unsupported_fields"`
	Unchecked   []string `json:"unchecked_requirements"`
}

func InspectSkill(path, checksum string, limit int64) (*SkillInspection, error) {
	if filepath.Base(path) != skillFilename {
		return nil, errors.New("expected an explicit SKILL.md file")
	}

	if checksum != "" {
		if err := validatePinnedFile(path, checksum); err != nil {
			return nil, err
		}
	}

	data, err := ReadLocalFile(path, limit)
	if err != nil {
		return nil, err
	}

	return inspectSkillBytes(path, checksum, data)
}

func inspectSkillBytes(path, checksum string, data []byte) (*SkillInspection, error) {
	digest := sha256.Sum256(data)
	actual := hex.EncodeToString(digest[:])
	if checksum != "" && !strings.EqualFold(checksum, actual) {
		return nil, errors.New("checksum mismatch")
	}

	fields, err := skillFrontmatter(data)
	if err != nil {
		return nil, err
	}

	report := &SkillInspection{Bytes: len(data), SHA256: actual, Unsupported: []string{}, Unchecked: []string{}}
	for name, value := range fields {
		switch name {
		case "metadata":
			metadata, err := skillMapping(value)
			if err != nil {
				return nil, err
			}

			for key, item := range metadata {
				if item.Kind == yaml.MappingNode || item.Kind == yaml.SequenceNode {
					report.Unsupported = append(report.Unsupported, "metadata."+key)
				} else if item.ShortTag() != "!!str" {
					return nil, errors.New("expected string metadata values")
				}
			}

		case "name", "description", "license", "compatibility", "allowed-tools":
			if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" || strings.TrimSpace(value.Value) == "" {
				return nil, errors.New("expected nonempty strings in standard skill fields")
			}

			switch name {
			case "name":
				report.Name = value.Value
			case "description":
				report.Description = value.Value
			case "compatibility", "allowed-tools":
				if name == "compatibility" && utf8.RuneCountInString(value.Value) > skillRequirementLimit {
					return nil, errors.New("compatibility exceeds 500 characters")
				}

				report.Unchecked = append(report.Unchecked, name)
			}

		default:
			report.Unsupported = append(report.Unsupported, name)
		}
	}

	if !skillName.MatchString(report.Name) || utf8.RuneCountInString(report.Name) > skillNameLimit || report.Name != filepath.Base(filepath.Dir(path)) {
		return nil, errors.New("expected a valid skill name matching its parent directory")
	}

	if report.Description == "" || utf8.RuneCountInString(report.Description) > skillDescriptionLimit {
		return nil, errors.New("expected a description of 1 to 1024 characters")
	}

	slices.Sort(report.Unsupported)
	slices.Sort(report.Unchecked)
	return report, nil
}

func skillFrontmatter(data []byte) (map[string]*yaml.Node, error) {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("expected UTF-8 skill text without NUL bytes")
	}

	var start, offset int
	for line := range bytes.Lines(data) {
		delimiter := bytes.Equal(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r")), []byte("---"))
		if offset == 0 && !delimiter {
			break
		}

		if delimiter && offset != 0 {
			if len(bytes.TrimSpace(data[offset+len(line):])) == 0 {
				return nil, errors.New("missing skill instructions")
			}

			decoder := yaml.NewDecoder(bytes.NewReader(data[start:offset]))
			var document yaml.Node
			if decoder.Decode(&document) != nil || len(document.Content) != 1 || decoder.Decode(new(yaml.Node)) != io.EOF {
				return nil, errors.New("expected a single skill YAML document")
			}

			return skillMapping(document.Content[0])
		}

		offset += len(line)
		if delimiter {
			start = offset
		}
	}

	return nil, errors.New("expected YAML frontmatter between --- lines")
}

func skillMapping(node *yaml.Node) (map[string]*yaml.Node, error) {
	if node.Kind != yaml.MappingNode || node.ShortTag() != "!!map" || node.Anchor != "" {
		return nil, errors.New("expected a skill YAML mapping")
	}

	fields := make(map[string]*yaml.Node)
	for index := 0; index < len(node.Content); index += 2 {
		key, value := node.Content[index], node.Content[index+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || strings.TrimSpace(key.Value) == "" || fields[key.Value] != nil {
			return nil, errors.New("expected unique nonempty string keys in skill mapping")
		}

		if key.Anchor != "" || value.Anchor != "" || value.Kind == yaml.AliasNode {
			return nil, errors.New("skill fields cannot use YAML anchors or aliases")
		}

		fields[key.Value] = value
	}

	return fields, nil
}
