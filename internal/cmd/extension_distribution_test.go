package cmd

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/heucuva/llmgw/extension"
)

func TestExtensionDistribution(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "service")
	run := func(args ...string) error {
		t.Helper()
		cmd := newRoot()
		cmd.SetArgs(append([]string{"extensions"}, args...))
		cmd.SetOut(new(bytes.Buffer))
		cmd.SetErr(new(bytes.Buffer))
		return cmd.ExecuteContext(t.Context())
	}
	if err := run("scaffold", source); err != nil {
		t.Fatal(err)
	}

	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	seed := filepath.Join(dir, "seed")
	if err := os.WriteFile(seed, []byte(base64.StdEncoding.EncodeToString(key.Seed())), 0600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(source, "manifest.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var manifest extension.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}

	manifest.Digest = extension.Digest([]byte("independently installed service"))
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	args := []string{"pack", path, dir, "--seed-file", seed}
	if err := run(args...); err != nil {
		t.Fatal(err)
	}

	if err := run(args...); err == nil {
		t.Fatal("overwrote a published version")
	}

	var pkg extension.Package
	data, err = os.ReadFile(filepath.Join(dir, "echo-1.llmgw"))
	if err != nil || json.Unmarshal(data, &pkg) != nil || pkg.Verify(pub) != nil || pkg.Manifest != manifest {
		t.Fatal("published package failed provenance check")
	}

	if err := run("hub", "publish", "skill", "example", "--file", path); err == nil {
		t.Fatal("missing publication consent was accepted")
	}
}
