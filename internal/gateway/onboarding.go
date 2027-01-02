package gateway

import (
	"context"
	"errors"
	"slices"
	"time"
)

type Onboarding struct {
	Accounts  map[string]string `json:"accounts"`
	Providers map[string]string `json:"providers"`
	Checks    map[string]int    `json:"checks"`
	Pairing   *DeviceInvite     `json:"example,omitempty"`
	Revision  string            `json:"revision,omitempty"`
}

func (config Config) Onboarding() Onboarding {
	report := Onboarding{Accounts: map[string]string{}, Providers: map[string]string{}, Checks: map[string]int{
		"agents": len(config.Agents), "templates": len(config.AgentTemplates),
	}}
	if config.MCP != nil {
		report.Checks["mcp_configured"] = len(config.MCP.Connections)
	}
	if config.ListenerAccess != nil {
		if identity := config.ListenerAccess.Identity; identity != nil {
			report.Checks["channels_configured"] = len(identity.Registrations)
		}
		for user := range config.ListenerAccess.Users {
			scopes := config.ListenerAccess.effectiveScopes(user)
			if slices.Contains(scopes, scopeSessionRead) && slices.Contains(scopes, scopeDaily) {
				report.Checks["daily_users"]++
			}
			if slices.Contains(scopes, scopeControlPair) && slices.Contains(scopes, scopeControlRead) {
				report.Checks["pairing_users"]++
			}
		}
	}

	if s := config.Sessions; s != nil {
		if s.WebChat != nil {
			report.Checks["webchat"] = 1
		}
		if s.Daily != nil {
			report.Checks["daily"] = 1
		}
		if s.Control != nil {
			report.Checks["control"] = 1
			report.Checks["node_routes"] = len(s.Control.NodeModels)
			report.Pairing = &DeviceInvite{Role: "client", Scopes: []string{scopeControlRead}}
			if s.Daily != nil {
				report.Pairing.Scopes = append(report.Pairing.Scopes, scopeDaily, scopeSessionRead, scopeSessionWrite, scopeChat)
			}
		}
	}
	for name, account := range config.ProviderAccounts {
		state := "configured"
		switch {
		case account.Disabled:
			state = "disabled"
		case account.Vault:
			state = "requires_vault"
		case account.KeyEnv != "":
			state = "requires_environment"
		}
		report.Accounts[name] = state
	}
	for _, model := range config.Models {
		state := "configured"
		switch {
		case model.Disabled:
			state = "disabled"
		case config.Sessions != nil && config.Sessions.Control != nil && config.Sessions.Control.NodeModels[model.Name].Device != "":
			state = "paired"
		case model.Remote:
			state = "hosted"
		}
		report.Providers[model.Name] = state
	}
	return report
}

func (h *Handler) Onboarding() Onboarding {
	config := h.policySnapshot()
	report := config.Onboarding()
	report.Revision = config.Fingerprint()
	for name, a := range h.Status().ProviderAccounts {
		report.Accounts[name] = a.State
	}
	for _, m := range config.Models {
		if !m.Disabled && m.KeyEnv != "" && !config.HasProviderKey(m.KeyEnv) {
			report.Providers[m.Name] = "credential_missing"
		}
	}
	h.mcp.mu.Lock()
	for _, lease := range h.mcp.grants {
		if lease.ctx.Err() == nil && time.Now().Before(lease.expires) {
			report.Checks["mcp_live_leases"]++
		}
	}
	h.mcp.mu.Unlock()

	if hub := config.control; hub != nil {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		for _, peer := range hub.peers {
			if peer.ctx.Err() == nil {
				report.Checks["devices_online"]++
				if peer.device.Role == "node" {
					report.Checks["nodes_online"]++
				}
			}
		}
		for name, route := range hub.policy.NodeModels {
			peer := hub.peers[route.Device]
			if peer == nil || peer.ctx.Err() != nil || !slices.Contains(peer.commands, "chat") {
				report.Providers[name] = "node_unavailable"
			}
		}
	}
	return report
}

func (h *Handler) VerifyProvider(ctx context.Context, revision, name string) error {
	config := h.policySnapshot()
	if revision == "" || config.Fingerprint() != revision || config.Model(name) == nil {
		return errors.New("refresh onboarding before probing a registered model")
	}
	return config.ProbeModel(ctx, name, ModelProbe{Capability: "chat", OutputTokens: 32})
}
