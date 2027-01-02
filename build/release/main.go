// Command release signs an explicit set of operator-reviewed release artifacts.
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/updates"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	keyFile := flags.String("key", "", "Private Ed25519 PKCS#8 PEM outside the publication directory")
	channel := flags.String("channel", "stable", "stable or preview")
	platform := flags.String("platform", runtime.GOOS+"-"+runtime.GOARCH, "GOOS-GOARCH")
	sequence := flags.Uint64("sequence", 0, "Increasing release number")
	if err := flags.Parse(args); err != nil {
		return err
	}

	if flags.NArg() == 0 || flags.NArg() > 32 || *sequence == 0 || *channel != "stable" && *channel != "preview" {
		return errors.New("supply -key, -sequence and the llmgw binary followed by optional .llmgw packages")
	}
	system, arch, _ := strings.Cut(*platform, "-")
	if !slices.Contains([]string{"linux", "darwin", "windows"}, system) || arch != "amd64" && arch != "arm64" {
		return errors.New("unsupported target platform")
	}

	data, err := os.ReadFile(*keyFile)
	if err != nil {
		return err
	}
	defer clear(data)
	block, _ := pem.Decode(data)
	if block == nil {
		return errors.New("expected PKCS#8 PEM")
	}
	defer clear(block.Bytes)
	value, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return err
	}
	key, ok := value.(ed25519.PrivateKey)
	if !ok {
		return errors.New("expected an Ed25519 signing key")
	}
	defer clear(key)
	m := updates.Manifest{Version: 1, Channel: *channel, Sequence: *sequence, Platform: *platform}
	expected := "llmgw"
	if strings.HasPrefix(*platform, "windows-") {
		expected += ".exe"
	}
	seen := make(map[string]bool)
	var total int64
	for i, path := range flags.Args() {
		a := updates.Artifact{File: filepath.Base(path)}
		name := strings.ToLower(a.File)
		if seen[name] || i == 0 && a.File != expected || i > 0 && !strings.HasSuffix(a.File, ".llmgw") {
			return errors.New("unexpected artifact name")
		}
		seen[name] = true
		if i > 0 {
			a.ExtensionAPI = extension.Version
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		a.Size, err = io.Copy(h, io.LimitReader(file, updates.MaxBinary+1))
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		total += a.Size
		if a.Size == 0 || total > updates.MaxBinary {
			return errors.New("artifact outside size limit")
		}
		a.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
		m.Artifacts = append(m.Artifacts, a)
	}
	msg, err := json.Marshal(m)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "public key: %x\n", key.Public().(ed25519.PublicKey))
	return json.NewEncoder(out).Encode(updates.Envelope{Message: msg, Signature: ed25519.Sign(key, msg)})
}
