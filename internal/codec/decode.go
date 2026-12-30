package codec

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"go.yaml.in/yaml/v3"
)

func Decode(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}

	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected data after JSON object")
	}

	return nil
}

func YAMLToJSON(data []byte) ([]byte, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}

	if err := decoder.Decode(new(yaml.Node)); err != io.EOF {
		if err != nil {
			return nil, err
		}

		return nil, errors.New("expected a single YAML document")
	}

	return json.Marshal(document)
}
