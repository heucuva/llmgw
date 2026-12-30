package adminauth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/heucuva/go-llmgw/internal/apikey"
)

func TestPrimaryRSA(t *testing.T) {
	private, err := rsa.GenerateKey(rand.Reader, minRSABits)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	write := func(name, kind string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}

		return path
	}
	path := write("private.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(private))
	public := write("public.pem", "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&private.PublicKey))
	primary, err := Open(Config{Mode: RSA, PublicKey: public}, nil)
	if err != nil {
		t.Fatal(err)
	}

	challenge := Challenge()
	proof, err := Sign(path, challenge)
	if err != nil || !primary.Verify(challenge, proof) || primary.Verify(Challenge(), proof) {
		t.Fatalf("RSA challenge verification: %v", err)
	}

	login := NewLogin(Config{Mode: RSA, PublicKey: public, MaxPending: 1}, primary, testHost, 4096)
	start := post(t, login, "challenge", nil, nil, 200)
	post(t, login, "challenge", nil, nil, 429)
	proof, err = Sign(path, start["challenge"].(string))
	if err != nil {
		t.Fatal(err)
	}

	input := map[string]any{"id": start["id"], "proof": proof}
	result := post(t, login, "login", input, nil, 200)
	post(t, login, "login", input, nil, 401)
	token := result["token"].(string)
	if !login.Authorized(token) {
		t.Fatal("session not authorized")
	}

	post(t, login, "logout", nil, map[string]string{"Authorization": "Bearer " + token}, 204)
	if login.Authorized(token) {
		t.Fatal("session not revoked")
	}
}

func TestPrimaryVault(t *testing.T) {
	dir := t.TempDir()
	config := Config{Mode: Vault, Vault: &apikey.Config{Vault: filepath.Join(dir, "admin.vault"), UnlockFile: filepath.Join(dir, "admin.unlock")}}
	if config.Validate(config.Vault) == nil || config.Validate(nil) != nil {
		t.Fatal("admin vault must be independent")
	}

	if err := config.Vault.Init(nil); err != nil {
		t.Fatal(err)
	}

	primary, err := Open(config, nil)
	if err != nil {
		t.Fatal(err)
	}

	key, err := primary.Issue(false)
	if err != nil || !primary.Authenticate(string(key)) {
		t.Fatalf("issue key: %v", err)
	}

	config.PasskeysFile = filepath.Join(dir, "passkeys.json")
	login := NewLogin(config, primary, testHost, 4096)
	post(t, login, "enroll/start", nil, nil, 401)
	result := post(t, login, "login", map[string]string{"proof": string(key)}, nil, 200)
	options := post(t, login, "enroll/start", nil, map[string]string{"Authorization": "Bearer " + result["token"].(string)}, 200)
	public := options["options"].(map[string]any)["publicKey"].(map[string]any)
	if public["authenticatorSelection"].(map[string]any)["userVerification"] != "required" {
		t.Fatal("expected user verification")
	}

	if err := os.WriteFile(config.PasskeysFile, []byte(`{"other":true}`), 0600); err != nil {
		t.Fatal(err)
	}

	post(t, login, "passkey/clear", nil, map[string]string{"Authorization": "Bearer " + result["token"].(string)}, 401)
	if _, err := os.Stat(config.PasskeysFile); err != nil {
		t.Fatal("unexpected replacement of non-passkey file")
	}

	replacement, err := primary.Issue(true)
	if err != nil || !primary.Authenticate(string(replacement)) || primary.Authenticate(string(key)) {
		t.Fatalf("rotate key: %v", err)
	}
}
