package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/updates"
	"go.yaml.in/yaml/v3"
)

func TestReleaseProducer(t *testing.T) {
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	write := func(dir, name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	secret := write(t.TempDir(), "sign.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	dir := t.TempDir()
	name := "llmgw"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := write(dir, name, []byte("disposable executable"))
	pub, publisher, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	module := []byte("\x00asm\x01\x00\x00\x00")
	pkg, err := extension.Sign(extension.Manifest{
		API: extension.Version, Name: "filter", Revision: 2, Publisher: "fixture",
		Capability: extension.Filter, Digest: extension.Digest(module), Description: "fixture",
	}, module, publisher)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	addon := write(dir, "filter.llmgw", raw)
	var manifest bytes.Buffer
	if err := run([]string{"-key", secret, "-sequence", "4", binary, addon}, &manifest); err != nil {
		t.Fatal(err)
	}
	o := updates.Options{Directory: t.TempDir(), Source: write(dir, "release.json", manifest.Bytes()), Channel: "stable", Key: hex.EncodeToString(public)}
	if _, err := o.Run(t.Context(), "stage"); err == nil {
		t.Fatal("release signer cannot authorize an extension publisher")
	}
	o.Publishers = map[string]string{"fixture": hex.EncodeToString(pub)}
	stage, err := o.Run(t.Context(), "stage")
	if err != nil || len(stage.Extensions) != 1 {
		t.Fatal(stage, err)
	}
	o.Revision = stage.Revision
	if s, err := o.Run(t.Context(), "install"); err != nil || s.Installed != 4 {
		t.Fatal(s, err)
	}
	data, err := os.ReadFile(filepath.Join(o.Directory, o.Revision, stage.Extensions[0]))
	if err != nil || !bytes.Equal(data, raw) {
		t.Fatal("review feed mismatch")
	}
}

func TestReleaseRecipes(t *testing.T) {
	for _, relative := range []string{".goreleaser.yaml", ".github/workflows/ci.yml", "deploy/kustomization.yaml", "deploy/kubernetes.yaml", "deploy/compose.yaml"} {
		data, err := os.ReadFile(filepath.Join("..", "..", relative))
		if err != nil {
			t.Fatal(err)
		}
		var config map[string]any
		if err := yaml.Unmarshal(data, &config); err != nil {
			t.Fatal(relative, err)
		}
	}
}
