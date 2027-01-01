package adminauth

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	Ephemeral              = "ephemeral"
	RSA                    = "rsa"
	Vault                  = "vault"
	WebPort                = 8081
	DefaultApprovalTimeout = 5 * time.Minute
)

type Config struct {
	Mode                    string         `json:"mode"`
	Web                     bool           `json:"web,omitempty"`
	ConsoleOnly             bool           `json:"console_only,omitempty"`
	CLIBrowser              bool           `json:"cli_browser,omitempty"`
	WebPort                 *uint16        `json:"web_port,omitempty"`
	CLIPort                 uint16         `json:"cli_port,omitempty"`
	PublicKey               string         `json:"rsa_public_key,omitempty"`
	Vault                   *apikey.Config `json:"vault,omitempty"`
	PasskeysFile            string         `json:"passkeys_file,omitempty"`
	OIDC                    *Provider      `json:"oidc,omitempty"`
	SessionTTL              units.Duration `json:"session_ttl,omitempty"`
	ChallengeTTL            units.Duration `json:"challenge_ttl,omitempty"`
	AllowListenerSelection  *bool          `json:"allow_listener_selection,omitempty"`
	RememberListener        *bool          `json:"remember_listener,omitempty"`
	ConsoleSettingsFile     string         `json:"console_settings_file,omitempty"`
	WorkflowDirectory       string         `json:"workflow_directory,omitempty"`
	WorkflowApprovalTimeout units.Duration `json:"workflow_approval_timeout,omitempty"`
	MaxPending              int            `json:"max_pending,omitempty"`
}

type Provider struct {
	Issuer    string   `json:"issuer"`
	ClientID  string   `json:"client_id"`
	SecretEnv string   `json:"client_secret_env,omitempty"`
	Subjects  []string `json:"subjects"`
}

func (config Config) WithDefaults() Config {
	const (
		sessionTTL   = 30 * time.Minute
		challengeTTL = 5 * time.Minute
		maxPending   = 128
	)
	if config.Mode == "" {
		config.Mode = Ephemeral
	}

	if config.WebPort == nil {
		config.WebPort = new(uint16(WebPort))
	}

	if config.SessionTTL == 0 {
		config.SessionTTL = units.Duration(sessionTTL)
	}

	if config.ChallengeTTL == 0 {
		config.ChallengeTTL = units.Duration(challengeTTL)
	}

	if config.AllowListenerSelection == nil {
		config.AllowListenerSelection = new(true)
	}

	if config.RememberListener == nil {
		config.RememberListener = new(true)
	}

	if config.WorkflowApprovalTimeout == 0 {
		config.WorkflowApprovalTimeout = units.Duration(DefaultApprovalTimeout)
	}

	if config.MaxPending == 0 {
		config.MaxPending = maxPending
	}

	return config
}

func (config Config) Validate(listener *apikey.Config) error {
	if min(config.SessionTTL, config.ChallengeTTL, config.WorkflowApprovalTimeout) < 0 || config.MaxPending < 0 {
		return errors.New("admin timeouts and max_pending must be positive")
	}

	if config.WorkflowDirectory != "" && !filepath.IsAbs(config.WorkflowDirectory) {
		return errors.New("admin.workflow_directory must be an absolute path")
	}

	if path := config.ConsoleSettingsFile; path != "" && (!filepath.IsAbs(path) || !strings.EqualFold(filepath.Ext(path), ".json")) {
		return errors.New("admin.console_settings_file must be an absolute .json path")
	}

	switch config.Mode {
	case Ephemeral:
		if config.PublicKey != "" || config.Vault != nil || config.PasskeysFile != "" || config.OIDC != nil {
			return errors.New("ephemeral admin mode cannot have persistent credentials")
		}
	case RSA:
		if !filepath.IsAbs(config.PublicKey) || config.Vault != nil {
			return errors.New("rsa admin mode requires an absolute rsa_public_key path and no vault")
		}
	case Vault:
		if config.Vault == nil || config.PublicKey != "" {
			return errors.New("vault admin mode requires admin.vault and no rsa_public_key")
		}

		if err := config.Vault.Validate(); err != nil {
			return err
		}
	default:
		return errors.New("admin.mode must be ephemeral, rsa or vault")
	}

	if config.CLIBrowser && config.PasskeysFile == "" && config.OIDC == nil {
		return errors.New("admin.cli_browser requires passkeys_file or oidc")
	}

	if config.PasskeysFile != "" && (!filepath.IsAbs(config.PasskeysFile) || !strings.EqualFold(filepath.Ext(config.PasskeysFile), ".json")) {
		return errors.New("admin.passkeys_file must be an absolute .json path")
	}

	paths := []string{config.PublicKey, config.PasskeysFile, config.ConsoleSettingsFile}
	if config.PasskeysFile != "" {
		paths = append(paths, config.PasskeysFile+".lock")
	}

	if listener != nil {
		paths = append(paths, listener.OwnerPath())
	}

	for _, store := range []*apikey.Config{config.Vault, listener} {
		if store != nil {
			paths = append(paths, store.Vault, store.Vault+".lock", store.UnlockFile)
		}
	}

	for index, path := range paths {
		if path == "" {
			continue
		}

		for _, other := range paths[:index] {
			if other != "" && strings.EqualFold(filepath.Clean(path), filepath.Clean(other)) {
				return errors.New("admin and listener credential files must use distinct paths")
			}
		}
	}

	if provider := config.OIDC; provider != nil {
		issuer, err := url.Parse(provider.Issuer)
		if err != nil || issuer.Scheme != "https" || issuer.Hostname() == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
			return errors.New("admin.oidc.issuer must be an HTTPS issuer URL")
		}

		if strings.TrimSpace(provider.ClientID) == "" || len(provider.Subjects) == 0 {
			return errors.New("admin.oidc requires client_id and an explicit subjects list")
		}

		for _, subject := range provider.Subjects {
			if strings.TrimSpace(subject) == "" || subject == "*" {
				return errors.New("admin.oidc.subjects must contain only explicit subject IDs")
			}
		}
	}

	return nil
}
