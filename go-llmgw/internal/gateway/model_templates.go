package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/heucuva/go-llmgw/internal/codec"
)

type modelFields map[string]json.RawMessage
type modelTemplates map[string]modelFields

type modelSource struct {
	overrides modelFields
	original  modelFields
}

func (templates modelTemplates) resolve() (modelTemplates, error) {
	resolved := make(modelTemplates, len(templates))
	var visit func(string) (modelFields, error)
	visit = func(name string) (modelFields, error) {
		if fields, ok := resolved[name]; ok {
			if fields == nil {
				return nil, fmt.Errorf("model_templates: cycle at %q", name)
			}

			return fields, nil
		}

		fields, ok := templates[name]
		if !ok {
			return nil, fmt.Errorf("unknown model template %q", name)
		}

		if !routeName.MatchString(name) || len(fields) == 0 || fields["name"] != nil || fields["model"] != nil {
			return nil, fmt.Errorf("model_templates: %q must be a named settings object without name or model", name)
		}

		resolved[name] = nil
		merged, err := fields.expand(visit)
		if err != nil {
			return nil, fmt.Errorf("model_templates.%s: %w", name, err)
		}

		if _, err := merged.decode(); err != nil {
			return nil, fmt.Errorf("model_templates.%s: %w", name, err)
		}

		resolved[name] = merged
		return merged, nil
	}

	for name := range templates {
		if _, err := visit(name); err != nil {
			return nil, err
		}
	}

	return resolved, nil
}

func (fields modelFields) expand(lookup func(string) (modelFields, error)) (modelFields, error) {
	for key := range fields {
		if key != strings.ToLower(key) {
			return nil, fmt.Errorf("use lowercase model field %q", strings.ToLower(key))
		}
	}

	raw, ok := fields["template"]
	if !ok {
		return fields, nil
	}

	var parents []string
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		parents = []string{single}
	} else if err := json.Unmarshal(raw, &parents); err != nil {
		return nil, errors.New("template must be a name or list of names")
	}

	if len(parents) == 0 || slices.Contains(parents, "") {
		return nil, errors.New("template requires at least one name and cannot contain empty names")
	}

	merged := make(modelFields)
	for _, parent := range parents {
		base, err := lookup(parent)
		if err != nil {
			return nil, err
		}

		maps.Copy(merged, base)
	}

	maps.Copy(merged, fields)
	delete(merged, "template")
	return merged, nil
}

func (fields modelFields) decode() (Model, error) {
	data, err := json.Marshal(fields)
	if err != nil {
		return Model{}, err
	}

	var model Model
	err = codec.Decode(data, &model)
	return model, err
}

func (config *Config) loadModels(definitions []json.RawMessage) error {
	templates, err := config.templates.resolve()
	if err != nil {
		return err
	}

	if definitions != nil {
		config.Models = make([]Model, 0, len(definitions))
	}

	for index, data := range definitions {
		model, err := templates.decodeModel(data)
		if err != nil {
			return fmt.Errorf("models[%d]: %w", index, err)
		}

		config.Models = append(config.Models, model)
	}

	return nil
}

func (config *Config) UpdateModels(templates []byte, definitions []string) error {
	next := *config
	next.Models = slices.Clone(config.Models)
	if templates != nil {
		next.templates = nil
		if err := codec.Decode(templates, &next.templates); err != nil {
			return fmt.Errorf("--model-templates: %w", err)
		}

		if next.templates == nil {
			return errors.New("--model-templates: expected a JSON object")
		}
	}

	resolved, err := next.templates.resolve()
	if err != nil {
		return err
	}

	for _, definition := range definitions {
		model, err := resolved.decodeModel([]byte(definition))
		if err != nil {
			return fmt.Errorf("--model: %w", err)
		}

		if current := next.Model(model.Name); current != nil {
			*current = model
		} else {
			next.Models = append(next.Models, model)
		}
	}

	if templates != nil {
		for index, model := range next.Models {
			if model.source == nil {
				continue
			}

			data, err := json.Marshal(storedModel(model))
			if err != nil {
				return err
			}

			next.Models[index], err = resolved.decodeModel(data)
			if err != nil {
				return fmt.Errorf("model %q: %w", model.Name, err)
			}
		}
	}

	*config = next
	return nil
}

func (templates modelTemplates) decodeModel(data []byte) (Model, error) {
	var fields modelFields
	if len(templates) != 0 {
		if err := json.Unmarshal(data, &fields); err != nil {
			return Model{}, err
		}
	}

	if fields["template"] == nil {
		var model Model
		err := codec.Decode(data, &model)
		return model, err
	}

	merged, err := fields.expand(func(name string) (modelFields, error) {
		if base, ok := templates[name]; ok {
			return base, nil
		}

		return nil, fmt.Errorf("unknown model template %q", name)
	})
	if err != nil {
		return Model{}, err
	}

	model, err := merged.decode()
	if err != nil {
		return Model{}, err
	}

	original, err := model.fields()
	if err != nil {
		return Model{}, err
	}

	model.source = &modelSource{overrides: fields, original: original}
	return model, nil
}

func (model Model) fields() (modelFields, error) {
	data, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}

	var fields modelFields
	err = json.Unmarshal(data, &fields)
	return fields, err
}

type storedModel Model

func (model storedModel) MarshalJSON() ([]byte, error) {
	if model.source == nil {
		return json.Marshal(Model(model))
	}

	current, err := Model(model).fields()
	if err != nil {
		return nil, err
	}

	overrides := maps.Clone(model.source.overrides)
	for name, value := range current {
		if !bytes.Equal(value, model.source.original[name]) {
			overrides[name] = value
		}
	}

	for name := range model.source.original {
		if current[name] == nil {
			overrides[name] = json.RawMessage("null")
		}
	}

	return json.Marshal(overrides)
}

func (config Config) compactSettings() any {
	if len(config.templates) == 0 {
		return config
	}

	models := make([]storedModel, len(config.Models))
	for index, model := range config.Models {
		models[index] = storedModel(model)
	}

	return struct {
		Config
		Templates modelTemplates `json:"model_templates"`
		Models    []storedModel  `json:"models"`
	}{config, config.templates, models}
}
