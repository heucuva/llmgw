package extension

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
)

func TestServiceContract(t *testing.T) {
	const line = `{"api_version":"llmgw.extension.v2","id":"request","operation":"service","input":{"message":"hello"}}` + "\n"
	var out bytes.Buffer
	calls := 0
	handle := func(req Request) (json.RawMessage, error) {
		calls++
		return req.Input, nil
	}

	if err := Serve(strings.NewReader(line), &out, int64(len(line)), handle); err != nil {
		t.Fatal(err)
	}

	var reply Reply
	if json.Unmarshal(out.Bytes(), &reply) != nil || reply.ID != "request" || reply.API != Version || string(reply.Output) != `{"message":"hello"}` {
		t.Fatal("invalid service response")
	}

	for _, input := range []string{line + line, strings.TrimSpace(line), strings.Replace(line, "v2", "v3", 1), strings.Replace(line, `"input"`, `"extra"`, 1)} {
		if Serve(strings.NewReader(input), &out, 4096, handle) == nil {
			t.Fatal("accepted incompatible frame")
		}
	}

	if Serve(strings.NewReader(line), &out, int64(len(line)-1), handle) == nil || calls != 1 {
		t.Fatal("invalid request reached service")
	}
}

func TestPackageContract(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	module := []byte("fixture")
	manifest := Manifest{API: Version, Publisher: "local", Name: "example", Revision: 1, Capability: Filter, Description: "test", Digest: Digest(module)}
	pkg, err := Sign(manifest, module, key)
	if err != nil || pkg.Verify(pub) != nil {
		t.Fatal("failed signing round trip")
	}

	pkg.Manifest.Capability = Hook
	if pkg.Verify(pub) == nil {
		t.Fatal("unsigned capability change accepted")
	}

	manifest.Capability = Service
	if _, err := Sign(manifest, module, key); err == nil {
		t.Fatal("packaged native executable accepted")
	}
}
