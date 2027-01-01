package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/units"
)

const agentPrefix = "agent:"

var errAgentChanged = errors.New("session agent unavailable or changed; review and rebind before sending")

type AgentProfile struct {
	Delegates        []string          `json:"delegates,omitempty"`
	Limit            *ListenerLimit    `json:"limit,omitempty"`
	MaxOutputTokens  units.Count       `json:"max_output_tokens,omitempty"`
	Users            []string          `json:"users"`
	Instructions     string            `json:"instructions"`
	Projects         map[string]string `json:"projects,omitempty"`
	Template         string            `json:"template,omitempty"`
	Team             string            `json:"team,omitempty"`
	Identity         string            `json:"identity,omitempty"`
	Personality      string            `json:"personality,omitempty"`
	Bootstrap        string            `json:"bootstrap,omitempty"`
	Workspace        *AgentWorkspace   `json:"workspace,omitempty"`
	PreferenceBytes  units.ByteSize    `json:"preference_bytes,omitempty"`
	MemoryBytes      *units.ByteSize   `json:"memory_bytes,omitempty"`
	Tools            *AgentToolPolicy  `json:"tools,omitempty"`
	resolvedRevision string
}

type AgentTemplate struct {
	Version      int    `json:"version"`
	Instructions string `json:"instructions"`
}

type AgentTeam struct {
	Guidance string `json:"guidance"`
}

type AgentToolPolicy struct {
	Allow []string      `json:"allow"`
	Limit ListenerLimit `json:"limit"`
}

func (config Config) resolvedAgent(name string) AgentProfile {
	agent := config.Agents[name]
	if agent.Template == "" && agent.Team == "" && agent.Identity == "" && agent.Personality == "" && agent.Bootstrap == "" {
		return agent
	}

	template, team := config.AgentTemplates[agent.Template], config.AgentTeams[agent.Team]
	agent.resolvedRevision = workDigest([]any{agent, template, team})
	var blocks []string
	for _, part := range []string{template.Instructions, team.Guidance, agent.Identity, agent.Personality, agent.Bootstrap, agent.Instructions} {
		if part != "" {
			blocks = append(blocks, part)
		}
	}

	agent.Instructions = strings.Join(blocks, "\n\n")
	return agent
}

func (config Config) resolvedAgents() map[string]AgentProfile {
	agents := maps.Clone(config.Agents)
	for name := range agents {
		agents[name] = config.resolvedAgent(name)
	}

	return agents
}

func (config Config) validateAgents() error {
	if len(config.Agents) != 0 && config.ListenerAccess == nil {
		return errors.New("agents requires listener_access")
	}

	for name, template := range config.AgentTemplates {
		if !routeName.MatchString(name) || template.Version < 1 || strings.TrimSpace(template.Instructions) == "" {
			return errors.New("agent_templates requires valid names, positive versions and instructions")
		}
	}

	for name, team := range config.AgentTeams {
		if !routeName.MatchString(name) || strings.TrimSpace(team.Guidance) == "" {
			return errors.New("agent_teams requires valid names and shared guidance")
		}
	}

	for name, description := range config.AgentCards {
		if _, exists := config.Agents[name]; !exists {
			return fmt.Errorf("agent_cards.%s requires a registered agent", name)
		}

		if !utf8.ValidString(description) || strings.TrimSpace(description) == "" || strings.IndexFunc(description, func(char rune) bool { return !unicode.IsPrint(char) }) >= 0 {
			return fmt.Errorf("agent_cards.%s requires a nonblank printable description", name)
		}
	}

	for name, agent := range config.Agents {
		if agent.Template != "" && config.AgentTemplates[agent.Template].Version == 0 ||
			agent.Team != "" && config.AgentTeams[agent.Team].Guidance == "" {
			return fmt.Errorf("agents.%s: unknown template or team", name)
		}

		if agent.MemoryBytes != nil && *agent.MemoryBytes < 0 || agent.PreferenceBytes < 0 ||
			agent.PreferenceBytes > 0 && (config.Sessions == nil || agent.PreferenceBytes > config.Sessions.QuotaBytes) {
			return fmt.Errorf("agents.%s: invalid memory or private preference budget", name)
		}

		if agent.Workspace != nil && (config.Sessions == nil || !agent.validWorkspace(config.Runtime.WithDefaults().RequestBytes)) {
			return fmt.Errorf("agents.%s: invalid workspace budget, project, filename or guidance hash", name)
		}

		if tools := agent.Tools; tools != nil {
			if tools.Limit.Requests < 1 || tools.Limit.Window <= 0 {
				return fmt.Errorf("agents.%s.tools requires a positive request limit and window", name)
			}

			for i, tool := range tools.Allow {
				if config.ManagedTools == nil || config.ManagedTools.Tools[tool].Description == "" || slices.Contains(tools.Allow[:i], tool) {
					return fmt.Errorf("agents.%s.tools.allow requires unique managed tools", name)
				}
			}
		}

		if agent.MaxOutputTokens < 0 || agent.Limit != nil && (agent.Limit.Requests < 1 || agent.Limit.Window <= 0) {
			return fmt.Errorf("agents.%s requires nonnegative max_output_tokens and positive limit requests and window", name)
		}

		if !routeName.MatchString(name) || len(agent.Users) == 0 || strings.TrimSpace(agent.Instructions) == "" {
			return fmt.Errorf("agents.%s requires a valid name, users and instructions", name)
		}

		for index, username := range agent.Users {
			if slices.Contains(agent.Users[:index], username) || !slices.Contains(config.ListenerAccess.Users[username], scopeChat) {
				return fmt.Errorf("agents.%s requires unique listener users with chat permission", name)
			}
		}

		for project, root := range agent.Projects {
			if !routeName.MatchString(project) || !filepath.IsAbs(root) || strings.IndexByte(root, 0) >= 0 {
				return fmt.Errorf("agents.%s.projects requires valid project names and absolute roots", name)
			}
		}

		for index, child := range agent.Delegates {
			if _, exists := config.Agents[child]; !exists || child == name || slices.Contains(agent.Delegates[:index], child) {
				return fmt.Errorf("agents.%s.delegates requires distinct other registered agents", name)
			}
		}
	}

	return nil
}

func (agent AgentProfile) revision() string {
	if agent.resolvedRevision != "" {
		return agent.resolvedRevision
	}

	digest := sha256.Sum256(planJSON(agent))
	return hex.EncodeToString(digest[:])
}

func (agent AgentProfile) allows(username string) bool {
	return slices.Contains(agent.Users, username)
}

func (agent AgentProfile) apply(ctx context.Context, api string, body map[string]json.RawMessage) error {
	if agent.MaxOutputTokens > 0 {
		if count := body["n"]; count != nil && string(count) != "1" || body["best_of"] != nil {
			return errors.New("agent output limit requires a single completion")
		}

		ceiling := Endpoint{MaxOutputTokens: agent.MaxOutputTokens}
		if _, err := ceiling.limitTokens(ctx, api, body); err != nil {
			return err
		}
	}

	if api == ResponsesAPI {
		instructions := agent.Instructions
		if value, found := body["instructions"]; found {
			var extra string
			if json.Unmarshal(value, &extra) != nil {
				return errors.New("agent instructions must be text")
			}

			if extra != "" {
				instructions += "\n\n" + extra
			}
		}

		body["instructions"] = planJSON(instructions)
	} else {
		var messages []json.RawMessage
		if json.Unmarshal(body["messages"], &messages) != nil || len(messages) == 0 {
			return errors.New("agent requires chat messages")
		}

		system := planJSON(map[string]string{"role": "system", "content": agent.Instructions})
		body["messages"] = planJSON(slices.Insert(messages, 0, json.RawMessage(system)))
	}

	body["model"] = planJSON(ModelID)
	return nil
}

type agentLimitError struct {
	delay time.Duration
}

func (err *agentLimitError) Error() string {
	return "agent request limit reached"
}

func (err *agentLimitError) write(out http.ResponseWriter) {
	retryAfterLimit(out, err.delay)
	writeError(out, http.StatusTooManyRequests, err.Error())
}

func (config Config) agentLimits() map[string]listenerPermissions {
	limits := make(map[string]listenerPermissions)
	for name, agent := range config.Agents {
		if agent.Tools != nil {
			limits["tools:"+name] = make(listenerPermissions, len(agent.Users))
			for _, username := range agent.Users {
				limits["tools:"+name][username] = &listenerGrant{limit: agent.Tools.Limit}
			}
		}

		if agent.Limit == nil {
			continue
		}

		limits[name] = make(listenerPermissions, len(agent.Users))
		for _, username := range agent.Users {
			limits[name][username] = &listenerGrant{limit: *agent.Limit}
		}
	}

	return limits
}

func (gateway *router) admitAgent(name, username string) *agentLimitError {
	if grant := gateway.agentLimits[name][username]; grant != nil {
		if delay := grant.admit(time.Now()); delay > 0 {
			return &agentLimitError{delay: delay}
		}
	}

	return nil
}

func (chat conversation) modelAlias() string {
	if chat.Agent == "" {
		return ModelID
	}

	return agentPrefix + chat.Agent
}

func (gateway *router) checkAgent(chat conversation, username string) error {
	if chat.Agent == "" && chat.AgentRevision == "" {
		return nil
	}

	agent := gateway.agents[chat.Agent]
	if !agent.allows(username) || agent.revision() != chat.AgentRevision || chat.Project != "" && agent.Projects[chat.Project] == "" {
		return errAgentChanged
	}

	return nil
}

func directInferenceHeaders(headers http.Header) bool {
	run := headers.Values(RunHeader)
	return len(headers.Values(WorkflowHeader)) == 0 && len(headers.Values(ResumeHeader)) == 0 &&
		len(headers.Values(MaxConcurrentHeader)) == 0 && len(headers.Values(MaxQueuedHeader)) == 0 &&
		(len(run) == 0 || len(run) == 1 && run[0] == directFlow)
}
