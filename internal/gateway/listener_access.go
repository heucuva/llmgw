package gateway

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/rbac"
)

const (
	scopeChat            = "chat"
	scopeDecide          = "models:decide"
	scopeFileRoute       = "files:route"
	scopeEmbeddings      = "embeddings"
	scopeModels          = "models:read"
	scopeAgentCardsRead  = "agent-cards:read"
	scopeCodingRead      = "coding:read"
	scopeCodingRun       = "coding:run"
	scopeCodingImport    = "coding:import"
	scopeCodingApprove   = "coding:approve"
	scopeCodingDelegate  = "coding:delegate"
	scopeCodingA2A       = "coding:a2a"
	scopeStatus          = "status:read"
	scopeHealth          = "health:read"
	scopeProgress        = "progress:read"
	scopeCache           = "cache:read"
	scopeKeys            = "keys:read"
	scopeRun             = "workflows:run"
	scopeFlowRun         = "flows:run"
	scopeFlowAnswer      = "flows:answer"
	scopeWrite           = "workflows:write"
	scopeApprove         = "approvals:decide"
	scopeSessionRead     = "sessions:read"
	scopeSessionWrite    = "sessions:write"
	scopeSessionShare    = "sessions:share"
	scopeSessionDetach   = "sessions:detach"
	scopeSessionQueue    = "sessions:queue"
	scopeSessionSteer    = "sessions:steer"
	scopeSessionLive     = "sessions:live"
	scopeSessionLink     = "sessions:link"
	scopeSessionTools    = "sessions:tools"
	scopeIncognito       = "sessions:incognito"
	scopeSessionTransfer = "sessions:transfer"
	scopeSessionDelegate = "sessions:delegate"
	scopeWorkRead        = "work:read"
	scopeWorkWrite       = "work:write"
	scopeWorkSchedule    = "work:schedule"
	scopeWorkEvents      = "work:events"
	scopeWorkDeliver     = "work:deliver"
	scopeMemoryRead      = "memory:read"
	scopeMemoryWrite     = "memory:write"
	scopeMemoryRecall    = "memory:recall"
	scopeMemoryAttach    = "memory:attach"
	scopeMemoryEvidence  = "memory:evidence"
	scopeMemoryCapture   = "memory:capture"
	scopeKnowledgeRead   = "knowledge:read"
	scopeKnowledgeWrite  = "knowledge:write"
	scopeReminderRead    = "reminders:read"
	scopeReminderWrite   = "reminders:write"
	scopeAttachmentRead  = "attachments:read"
	scopeAttachmentWrite = "attachments:write"
	scopeControlRead     = "control:read"
	scopeControlPair     = "control:pair"
	scopeControlAdmin    = "control:admin"
	scopeControlReload   = "control:reload"
	scopeDaily           = "chat:daily"
	scopeNodeHost        = "nodes:host"
	scopeNodeFiles       = "nodes:files"
	scopeNodeModels      = "nodes:models"
	scopeNodeNotify      = "nodes:notify"
	scopeWebChatLogin    = "webchat:login"
	scopeToolsRead       = "tools:read"
	scopeToolsInvoke     = "tools:invoke"
	scopeMCPRead         = "mcp:read"
	scopeExtensions      = "extensions:invoke"
	scopeSkillRead       = "skills:read"
	scopeSkillUse        = "skills:use"
	scopeSkillWrite      = "skills:write"
	scopeSkillShare      = "skills:share"
	scopeMCPConnect      = "mcp:connect"
	scopeMCPServe        = "mcp:serve"
	scopeMCPApp          = "mcp:apps"
	scopeResearchRead    = "research:read"
	scopeResearchWeb     = "research:web"
	scopeResearchNative  = "research:native"
	scopeResearchReport  = "research:report"
	scopeMediaRead       = "media:read"
	scopeMediaWrite      = "media:write"
	scopeMediaRun        = "media:run"
	scopeMediaRemote     = "media:remote"
	scopeTalk            = "talk:use"
	scopeNotifyPair      = "notifications:pair"
	scopeNotifySend      = "notifications:send"
	scopePair            = "identity:pair"
	scopeBridge          = "identity:bridge"
	scopeReceipts        = "identity:receipts"
	scopeDecideAction    = "actions:decide"
	scopeWorkspace       = "workspace:read"
)

type ListenerAccess struct {
	ShareApproval *ShareApprovalPolicy     `json:"share_approval,omitempty"`
	Users         map[string][]string      `json:"users"`
	Roles         map[string][]string      `json:"roles,omitempty"`
	Groups        map[string][]string      `json:"groups,omitempty"`
	Limits        map[string]ListenerLimit `json:"limits,omitempty"`
	Profiles      map[string]AccessProfile `json:"profiles,omitempty"`
	UserProfiles  map[string]string        `json:"user_profiles,omitempty"`
	Identity      *IdentityPolicy          `json:"identity,omitempty"`
}

type listenerPermissions map[string]*listenerGrant

func (access ListenerAccess) InferenceLimitCoverage() (limited, total int) {
	missing, total := access.inferenceUsers()
	return total - len(missing), total
}

func (access *ListenerAccess) MissingInferenceLimits() []string {
	if access == nil {
		return nil
	}

	missing, _ := access.inferenceUsers()
	slices.Sort(missing)
	return missing
}

func (access ListenerAccess) inferenceUsers() (missing []string, total int) {
	for username := range access.Users {
		for _, scope := range access.effectiveScopes(username) {
			if scope == scopeChat || scope == scopeEmbeddings {
				total++
				if _, ok := access.Limits[username]; !ok && access.profile(username).Limit == nil {
					missing = append(missing, username)
				}

				break
			}
		}
	}

	return missing, total
}

func (access *ListenerAccess) HasHealthGrant() bool {
	if access == nil {
		return false
	}

	for username := range access.Users {
		if slices.Contains(access.effectiveScopes(username), scopeHealth) {
			return true
		}
	}

	return false
}

var listenerCatalog = func() rbac.Policy {
	permissions := []string{
		scopeControlPair, scopeControlAdmin, scopeControlReload, scopeDaily, scopeNodeHost, scopeNodeFiles, scopeNodeModels, scopeNodeNotify,
		scopeMediaRead, scopeMediaWrite, scopeMediaRun, scopeMediaRemote, scopeTalk,
		scopeResearchWeb, scopeResearchNative, scopeResearchReport,
		scopeCodingRead, scopeCodingRun, scopeCodingImport, scopeCodingApprove, scopeCodingDelegate, scopeCodingA2A,
		scopeSkillRead, scopeSkillUse, scopeSkillWrite, scopeSkillShare, scopeExtensions,
		scopeDecide, scopeFileRoute, scopeMCPConnect, scopeMCPServe, scopeMCPApp,
		scopeChat, scopeEmbeddings, scopeModels, scopeStatus, scopeProgress, scopeCache, scopeKeys, scopeRun, scopeWrite, scopeApprove, scopeFlowRun, scopeFlowAnswer,
		scopeSessionRead, scopeSessionWrite, scopeSessionShare, scopeSessionDetach, scopeSessionQueue, scopeSessionTransfer, scopeSessionDelegate,
		scopeSessionSteer, scopeSessionLive, scopeSessionLink, scopeSessionTools, scopeIncognito,
		scopeWorkRead, scopeWorkWrite, scopeWorkSchedule, scopeWorkEvents, scopeWorkDeliver,
		scopeMemoryRead, scopeMemoryWrite, scopeMemoryRecall, scopeMemoryAttach, scopeMemoryEvidence,
		scopeKnowledgeRead, scopeKnowledgeWrite, scopeMemoryCapture,
		scopeReminderRead, scopeReminderWrite, scopeAttachmentRead, scopeAttachmentWrite,
		scopeControlRead, scopeWebChatLogin, scopeToolsRead, scopeToolsInvoke, scopeMCPRead, scopeAgentCardsRead, scopeResearchRead,
		scopeNotifyPair, scopeNotifySend, scopeHealth, scopeBridge, scopePair, scopeReceipts, scopeDecideAction, scopeWorkspace,
	}

	slices.Sort(permissions)
	return rbac.Policy{Permissions: permissions, Builtins: map[string][]string{
		"monitor":         {scopeStatus, scopeHealth},
		"chat":            {scopeChat, scopeModels, scopeProgress},
		"workflow-author": {scopeChat, scopeModels, scopeProgress, scopeRun, scopeWrite},
		"reviewer":        {scopeApprove, scopeDecideAction},
	}}
}()

func (access *ListenerAccess) policy() rbac.Policy {
	policy := listenerCatalog
	if access != nil {
		policy.Roles, policy.Groups = access.Roles, access.Groups
	}

	return policy
}

func (access *ListenerAccess) GrantChoices() []string {
	return access.policy().Choices()
}

// A wider role narrowed by a profile is not a dedicated probe identity.
func (access *ListenerAccess) HealthUser() string {
	if access == nil {
		return ""
	}

	for _, name := range slices.Sorted(maps.Keys(access.Users)) {
		scopes := access.grantedScopes(name)
		if len(scopes) == 1 && scopes[0] == scopeHealth && access.profile(name).Scopes.permits(scopeHealth) {
			return name
		}
	}

	return ""
}

// Resource registrations require a grant. An access profile may still
// suspend its use without invalidating the registration.
func (access *ListenerAccess) grantedScopes(user string) []string {
	scopes, _, err := access.policy().Resolve(access.Users[user])
	if err != nil {
		return nil
	}

	return scopes
}

func (access *ListenerAccess) EffectiveGrants(user string) ([]string, bool, error) {
	scopes, live, err := access.policy().Resolve(access.Users[user])
	if err != nil {
		return nil, false, err
	}

	rule := access.profile(user).Scopes
	return slices.DeleteFunc(scopes, func(scope string) bool { return !rule.permits(scope) }), live, nil
}

func (access *ListenerAccess) effectiveScopes(user string) []string {
	scopes, _, err := access.EffectiveGrants(user)
	if err != nil {
		return nil
	}

	return scopes
}

func (config Config) listenerPermissions() (listenerPermissions, error) {
	if config.ListenerAccess == nil {
		return nil, nil
	}

	if config.APIKeys == nil {
		return nil, errors.New("listener_access requires api_keys")
	}

	policy := config.ListenerAccess.policy()
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("listener_access.%w", err)
	}

	permissions := make(listenerPermissions, len(config.ListenerAccess.Users))
	for username, assignments := range config.ListenerAccess.Users {
		if !apikey.ValidName(username) {
			return nil, errors.New("listener_access.users requires valid listener usernames")
		}

		scopes, _, err := policy.Resolve(assignments)
		if err != nil {
			return nil, fmt.Errorf("listener_access.users.%s: %w", username, err)
		}

		grants := make(map[string]bool, len(scopes))
		for _, scope := range scopes {
			grants[scope] = true
		}

		permissions[username] = &listenerGrant{scopes: grants}
	}

	for username, limit := range config.ListenerAccess.Limits {
		grant := permissions[username]
		if grant == nil || !grant.scopes[scopeChat] && !grant.scopes[scopeEmbeddings] || limit.Requests < 1 || limit.Window <= 0 {
			return nil, errors.New("listener_access.limits requires an inference user with positive requests and window")
		}

		grant.limit = limit
	}

	if err := config.applyProfiles(permissions); err != nil {
		return nil, err
	}

	if policy := config.ListenerAccess.ShareApproval; policy != nil {
		if policy.TTL <= 0 || policy.MaxPending < 1 {
			return nil, errors.New("listener_access.share_approval requires positive ttl and max_pending")
		}

		for _, grant := range permissions {
			if grant.scopes[scopeApprove] {
				return permissions, nil
			}
		}

		return nil, errors.New("listener_access.share_approval requires an approvals:decide user")
	}

	return permissions, nil
}

func (permissions listenerPermissions) allows(username, scope string) bool {
	return permissions == nil || permissions[username] != nil && permissions[username].scopes[scope]
}

func (permissions listenerPermissions) permitsChat(username string, headers http.Header) bool {
	if !permissions.allows(username, scopeRun) {
		return directInferenceHeaders(headers)
	}

	return headers.Get(WorkflowHeader) != createWorkflow || permissions.allows(username, scopeWrite)
}

func (permissions listenerPermissions) require(scope string, next http.HandlerFunc) http.HandlerFunc {
	if permissions == nil {
		return next
	}

	return func(out http.ResponseWriter, req *http.Request) {
		entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
		if entry.ID == "" || !permissions.allows(entry.Username, scope) || scope == scopeChat && !permissions.permitsChat(entry.Username, req.Header) {
			listenerError(out, req, http.StatusForbidden, "listener permission denied")
			return
		}

		if scope == scopeChat || scope == scopeEmbeddings {
			if delay := permissions[entry.Username].admit(time.Now()); delay > 0 {
				retryAfterLimit(out, delay)
				listenerError(out, req, http.StatusTooManyRequests, "listener request limit reached")
				return
			}
		}

		next(out, req)
	}
}
