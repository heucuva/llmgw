package npu

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const modelLayer = "application/vnd.ollama.image.model"

var (
	modelTag    = regexp.MustCompile(`^([\w][\w.-]*):([\w][\w.-]*)$`)
	modelDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func resolveModel(name string) (string, error) {
	path := name
	if tag := modelTag.FindStringSubmatch(name); tag != nil {
		root := os.Getenv("OLLAMA_MODELS")
		if root == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}

			root = filepath.Join(home, ".ollama", "models")
		}

		manifest := filepath.Join(root, "manifests", "registry.ollama.ai", "library", tag[1], tag[2])
		data, err := os.ReadFile(manifest)
		if err != nil {
			return "", err
		}

		var info struct {
			Layers []struct{ MediaType, Digest string }
		}
		if err := json.Unmarshal(data, &info); err != nil {
			return "", err
		}

		var digest string
		for _, layer := range info.Layers {
			if layer.MediaType == modelLayer {
				digest = layer.Digest
				break
			}
		}

		if !modelDigest.MatchString(digest) {
			return "", fmt.Errorf("no valid GGUF model layer in %s", manifest)
		}

		path = filepath.Join(root, "blobs", strings.Replace(digest, ":", "-", 1))
	}

	file, err := os.Open(path)
	if err != nil {
		return "", err
	}

	defer file.Close()
	var header [4]byte
	if _, err := io.ReadFull(file, header[:]); err != nil || string(header[:]) != "GGUF" {
		return "", errors.New("expected a local GGUF model")
	}

	return filepath.Abs(path)
}
