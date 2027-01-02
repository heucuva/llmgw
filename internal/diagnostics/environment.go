package diagnostics

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
)

const maxEnvironmentBytes = 1 << 20

var envName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*$`)

func MissingKeys(cfg gateway.Config) map[string][]string {
	missing := make(map[string][]string)
	now := time.Now()
	for _, model := range cfg.Models {
		account := cfg.ProviderAccounts[model.Account]
		if model.Disabled || account.Disabled || account.ExpiresAt != nil && !account.ExpiresAt.After(now) {
			continue
		}

		name := model.KeyEnv
		if model.Account != "" {
			name = account.KeyEnv
		}

		if name != "" && !cfg.HasProviderKey(name) {
			missing[name] = append(missing[name], model.Name)
		}
	}

	return missing
}

type Environment struct {
	path   string
	before []byte
	exists bool
	values map[string]string
}

// ReadEnvironment accepts literal assignments, never shell expansion or commands.
func ReadEnvironment(path string, allowNew bool) (*Environment, error) {
	path, err := filepath.Abs(path)
	if err != nil || recovery.Path(filepath.Dir(path), true) != "present" {
		return nil, errors.New("expected a local environment file with an unlinked parent")
	}

	env := &Environment{path: path, values: make(map[string]string)}
	info, err := os.Lstat(path)
	if allowNew && errors.Is(err, os.ErrNotExist) {
		return env, nil
	}

	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("environment file missing, linked or unavailable")
	}

	env.exists = true
	env.before, err = gateway.ReadLocalFile(path, maxEnvironmentBytes)
	if err != nil {
		return nil, errors.New("cannot read environment file (limit 1 MiB)")
	}

	for line := range strings.Lines(string(env.before)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		name, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		_, duplicate := env.values[name]
		if !ok || duplicate || !envName.MatchString(name) || strings.ContainsAny(value, "\x00\r") {
			return nil, errors.New("invalid or duplicate assignment in environment file")
		}

		if strings.HasPrefix(value, `"`) || strings.HasPrefix(value, "'") {
			if len(value) < 2 || value[len(value)-1] != value[0] {
				return nil, errors.New("unterminated quoted environment value")
			}

			value = value[1 : len(value)-1]
		} else if i := strings.Index(value, " #"); i >= 0 {
			value = strings.TrimSpace(value[:i])
		}

		env.values[name] = value
	}

	return env, nil
}

func (env *Environment) Bind(cfg *gateway.Config) {
	cfg.BindProviderEnvironment(env.values)
}

func (env *Environment) Absent(cfg gateway.Config) []string {
	var names []string
	for name := range MissingKeys(cfg) {
		if _, exists := env.values[name]; !exists && envName.MatchString(name) {
			names = append(names, name)
		}
	}

	slices.Sort(names)
	return names
}

func (env *Environment) Append(cfg gateway.Config, additions map[string]string) error {
	if len(additions) == 0 {
		return nil
	}

	allowed := env.Absent(cfg)
	data := bytes.Clone(env.before)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}

	for _, name := range slices.Sorted(maps.Keys(additions)) {
		value := additions[name]
		if !slices.Contains(allowed, name) || value == "" || strings.ContainsAny(value, "\x00\r\n'") || strings.TrimSpace(value) != value {
			return errors.New("invalid or already configured provider credential; no changes saved")
		}

		data = append(data, name+"='"+value+"'\n"...)
		if len(data) > maxEnvironmentBytes {
			return errors.New("environment file would exceed 1 MiB")
		}
	}

	defer clear(data)
	current, err := ReadEnvironment(env.path, true)
	if err != nil || current.exists != env.exists || !bytes.Equal(current.before, env.before) || cfg.CheckArchivePath(env.path) != nil {
		return errors.New("environment file changed or is reserved; review again")
	}

	if env.exists {
		err = apikey.ReplacePrivateFile(env.path, data)
	} else {
		err = apikey.WriteRecoveryFile(env.path, data)
	}

	if err != nil {
		return errors.New("could not save a private environment file")
	}

	maps.Copy(env.values, additions)
	return nil
}
