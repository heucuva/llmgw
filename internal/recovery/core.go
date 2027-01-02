package recovery

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
)

const MaxCoreBytes = 64 << 20

var ErrArchive = errors.New("invalid, incompatible or unauthenticated recovery archive")

// Length-prefixed fixed slots never let the archive specify a destination name.
func Slots(format byte) []string {
	names := []string{
		"profile", "listener_vault", "listener_owners", "provider_vault", "assistant_vault",
		"assistant_state", "admin_vault", "admin_public_key", "admin_passkeys", "admin_console_settings",
	}
	if format >= 2 {
		return append(names, "operations_vault", "operations_state")
	}

	return names
}

func CheckCoreFile(name string, data []byte) bool {
	switch name {
	case "operations_vault", "provider_vault", "assistant_vault":
		return apikey.CheckRecoveryVault(data, true) == nil
	case "listener_vault", "admin_vault":
		return apikey.CheckRecoveryVault(data, false) == nil
	case "admin_public_key":
		block, rest := pem.Decode(data)
		return block != nil && (block.Type == "PUBLIC KEY" || block.Type == "RSA PUBLIC KEY") &&
			len(bytes.TrimSpace(rest)) == 0 && !bytes.Contains(data, []byte("PRIVATE KEY"))
	case "admin_passkeys", "admin_console_settings":
		return json.Valid(data)
	case "listener_owners", "assistant_state", "operations_state":
		return len(data) > 0
	}

	return false
}

func UnpackCore(data []byte) (gateway.Config, map[string][]byte, error) {
	const maxProfile = 4 << 20
	var config gateway.Config
	if len(data) == 0 || data[0] > 3 {
		return config, nil, ErrArchive
	}

	slots := Slots(data[0])
	if len(data) > 1+4*len(slots)+MaxCoreBytes {
		return config, nil, ErrArchive
	}

	format := "config.json"
	if data[0]%2 == 1 {
		format = "config.yaml"
	}

	data = data[1:]
	files := make(map[string][]byte)
	for _, name := range slots {
		if len(data) < 4 {
			return config, nil, ErrArchive
		}

		size := binary.LittleEndian.Uint32(data)
		data = data[4:]
		if size > uint32(len(data)) {
			return config, nil, ErrArchive
		}

		if size != 0 {
			files[name] = data[:size:size]
			data = data[size:]
		}
	}

	if len(data) != 0 || len(files["profile"]) == 0 || len(files["profile"]) > maxProfile {
		return config, nil, ErrArchive
	}

	config, err := gateway.DecodeForSetup(format, files["profile"])
	if err != nil || config.Validate() != nil {
		return config, nil, ErrArchive
	}

	encoded, err := config.ProfileJSON()
	clear(encoded)
	if err != nil || len(encoded) > maxProfile {
		return config, nil, errors.New("cannot represent the recovered profile as JSON within 4 MiB")
	}

	paths := CorePaths(config, config.AssistantVault != nil || files["listener_owners"] != nil)
	if len(files) != len(paths.Files)+1 {
		return config, nil, ErrArchive
	}

	for name := range paths.Files {
		if !CheckCoreFile(name, files[name]) {
			return config, nil, ErrArchive
		}
	}

	return config, files, nil
}
