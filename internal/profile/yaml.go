package profile

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"go.yaml.in/yaml/v3"
)

func yamlSettings(value, target any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}

	return yaml.Unmarshal(data, target)
}

func (document Document) writeYAML(out io.Writer) error {
	settings := document.Settings
	var expanded map[string]any
	if document.YAMLOverrides != nil {
		if err := yamlSettings(settings, &expanded); err != nil {
			return err
		}

		settings = document.YAMLOverrides
	}

	var root yaml.Node
	if err := yamlSettings(settings, &root); err != nil {
		return err
	}

	if err := document.formatYAML(root.Content[0], expanded); err != nil {
		return err
	}

	return document.encodeYAML(out, &root)
}

func (document Document) encodeYAML(out io.Writer, value any) error {
	encoder := yaml.NewEncoder(out)
	encoder.SetIndent(document.Indent)
	if err := encoder.Encode(value); err != nil {
		return err
	}

	return encoder.Close()
}

func (document Document) formatYAML(node *yaml.Node, expanded any) error {
	node.Style = 0
	switch node.Kind {
	case yaml.SequenceNode:
		items, _ := expanded.([]any)
		for index, item := range node.Content {
			var full any
			if index < len(items) {
				full = items[index]
			}

			if err := document.formatYAML(item, full); err != nil {
				return err
			}
		}

	case yaml.MappingNode:
		fields, _ := expanded.(map[string]any)
		active := node.Content[:0]
		for index := 0; index < len(node.Content); index += 2 {
			key, value := node.Content[index], node.Content[index+1]
			if fields != nil && ((key.Value == "allow_remote" && value.Value == "false") ||
				(key.Value == "classifications" && value.Tag == "!!null")) {
				continue
			}

			key.Style = 0
			if err := document.formatYAML(value, fields[key.Value]); err != nil {
				return err
			}

			if value.Kind == yaml.SequenceNode && len(value.Content) > 0 && value.Content[0].Kind == yaml.ScalarNode && key.Value != "examples" {
				value.Style = yaml.FlowStyle
			}

			delete(fields, key.Value)
			active = append(active, key, value)
		}

		node.Content = active
		if len(fields) > 0 && len(active) > 0 {
			var comments bytes.Buffer
			if err := document.encodeYAML(&comments, fields); err != nil {
				return err
			}

			text := strings.TrimSuffix(comments.String(), "\n")
			active[len(active)-2].FootComment = "# " + strings.ReplaceAll(text, "\n", "\n# ")
		}
	}

	return nil
}
