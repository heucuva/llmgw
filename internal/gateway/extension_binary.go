package gateway

import (
	"path/filepath"
	"strings"
)

type ExtensionBinary struct {
	Executable string   `json:"executable"`
	SHA256     string   `json:"sha256"`
	Args       []string `json:"args,omitempty"`
}

func (binary ExtensionBinary) valid() bool {
	if validatePinnedFile(binary.Executable, binary.SHA256) != nil || filepath.Clean(binary.Executable) != binary.Executable {
		return false
	}

	for _, arg := range binary.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			return false
		}
	}

	return true
}
