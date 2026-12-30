package codec

import "testing"

func TestStrictDecoding(t *testing.T) {
	var result struct{ Enabled bool }
	for _, data := range []string{`{"enabled":true,"extra":1}`, `{} {}`, `{} trailing`} {
		if Decode([]byte(data), &result) == nil {
			t.Errorf("accepted invalid input %s", data)
		}
	}

	if _, err := YAMLToJSON([]byte("enabled: true\n---\nenabled: false\n")); err == nil {
		t.Fatal("accepted multiple YAML documents")
	}

	data, err := YAMLToJSON([]byte("enabled: true\n"))
	if err != nil || Decode(data, &result) != nil || !result.Enabled {
		t.Fatalf("failed to decode a single document: %v", err)
	}
}
