package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/openai"
)

const (
	ModelID        = "llmgw"
	ConfigHeader   = "X-LLMGW-Config"
	EndpointHeader = "X-LLMGW-Endpoint"
	PoolHeader     = "X-LLMGW-Pool"
	WorkloadHeader = "X-LLMGW-Workload"
	CategoryHeader = "X-LLMGW-Category"
	WorkflowHeader = "X-LLMGW-Workflow"
	RequestTimeout = 15 * time.Minute
	maxRequestSize = 16 << 20
)

var (
	errMissingUpstreamKey = errors.New("missing API key environment variable")
	errUpstreamRedirect   = errors.New("upstream redirect rejected")
)

var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (target Endpoint) post(ctx context.Context, api string, payload any) (*http.Response, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	if target.node != nil {
		return target.nodeChat(ctx, api, data)
	}
	if target.managed != nil {
		if err := target.beginRequest(); err != nil {
			return nil, err
		}

		return target.managed.Chat(ctx, data)
	}

	if target.extension != nil {
		if err := target.beginRequest(); err != nil {
			return nil, err
		}
		return target.extension.generate(ctx, api, data)
	}

	if target.contract != "" {
		if err := target.checkContract(data); err != nil {
			return nil, err
		}
	}

	key, err := target.providerKey(ctx)
	if err != nil {
		return nil, err
	}

	base, path := strings.TrimRight(target.BaseURL, "/"), api
	if nativeGeneration(target.Protocol) {
		target.messagesTurn = target.newMessagesTurn(ctx, key)
	}

	var gemini geminiGeneration
	var bedrock bedrockGeneration
	var ollama ollamaGeneration
	switch {
	case target.Protocol == OllamaChat:
		ollama.worker = target
		path = "api/chat"
		data, err = ollama.payload(api, data)
		if err != nil {
			return nil, err
		}

	case target.Protocol == BedrockConverse:
		bedrock.worker = target
		path, data, err = bedrock.payload(api, data)
		if err != nil {
			return nil, err
		}

	case target.Protocol == GeminiGenerateContent || target.Protocol == VertexGenerateContent:
		if target.Protocol == GeminiGenerateContent {
			base = geminiBase(base)
		}

		gemini.worker = &target
		path, data, err = gemini.payload(api, data)
		if err != nil {
			return nil, err
		}

	case target.HostedChat():
		data, err = target.hostedChatPayload(api, data)
		if err != nil {
			return nil, err
		}

	case target.Protocol == AnthropicMessages:
		data, err = target.messagesPayload(api, data)
		if err != nil {
			return nil, err
		}

		base, path = strings.TrimSuffix(base, "/v1"), "v1/messages"
		if api == openai.CountAPI {
			path += "/count_tokens"
		}
	}

	url := base + "/" + path
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	request.Header.Set("Content-Type", "application/json")
	target.providerHeaders(request.Header, key)
	if target.Protocol == AnthropicMessages && target.messagesControls != nil && len(target.messagesControls.betas) > 0 {
		request.Header.Set("Anthropic-Beta", strings.Join(target.messagesControls.betas, ","))
	}

	if err := target.beginRequest(); err != nil {
		return nil, err
	}

	transport := client
	if target.owned != nil {
		transport, err = target.owned.inferenceClient(ctx)
		if err != nil {
			return nil, err
		}
	}

	response, err := transport.Do(request)
	if err != nil {
		return nil, fmt.Errorf("upstream request failed: %w", err)
	}

	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		response.Body.Close()
		return nil, errUpstreamRedirect
	}

	if target.Protocol == OllamaChat {
		return ollama.response(response)
	}

	if target.Protocol == BedrockConverse {
		return bedrock.response(api, response)
	}

	if gemini.worker != nil {
		return gemini.response(api, response)
	}

	if target.Protocol == AnthropicMessages {
		if id := response.Header.Get("Request-Id"); id != "" {
			response.Header.Set("X-Request-Id", id)
		}

		if response.StatusCode != http.StatusOK {
			return target.messagesError(response)
		}

		if api != openai.CountAPI {
			return target.messagesResponse(api, response)
		}
	}

	return response, nil
}

type identityKey struct{}

func authenticated(keys *apikey.Store, next http.Handler) http.Handler {
	return http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		headers := req.Header.Values("Authorization")
		req.Header.Del("Authorization")
		var entry apikey.Entry
		var recheck func() bool
		if len(headers) == 1 {
			scheme, token, ok := strings.Cut(headers[0], " ")
			if ok && strings.EqualFold(scheme, "Bearer") {
				var err error
				entry, err = keys.Authenticate(token)
				if err != nil {
					listenerError(out, req, http.StatusServiceUnavailable, "API key vault unavailable")
					return
				}

				if req.Method == http.MethodGet && req.URL.Path == progressPath && strings.EqualFold(req.Header.Get("Accept"), "text/event-stream") {
					recheck = func() bool {
						current, err := keys.Authenticate(token)
						return err == nil && current.ID == entry.ID
					}
				}
			}
		}

		if entry.ID == "" {
			out.Header().Set("WWW-Authenticate", `Bearer realm="llmgw"`)
			listenerError(out, req, http.StatusUnauthorized, "valid API key required")
			return
		}

		ctx := context.WithValue(req.Context(), identityKey{}, entry)
		if recheck != nil {
			ctx = context.WithValue(ctx, progressCheckKey{}, recheck)
		}

		next.ServeHTTP(out, req.WithContext(ctx))
	})
}

type router struct {
	doctor      *Handler
	purposes    map[string]ModelPurpose
	files       *FileInputPolicy
	fileSession *SessionPolicy
	fileListen  string
	agentLimits map[string]listenerPermissions
	agents      map[string]AgentProfile
	permissions listenerPermissions
	registry    *workflowRegistry
	session     string
	workers     *pool
	planning    planningPolicy
	prompts     ModelPrompts
	readLoop    ReadLoopPolicy
	documents   *documents.Cache
	working     sync.Map
	progress    sync.Map
	history     classificationHistory
	historyMu   sync.Mutex
	historyTick uint64
	users       map[string]*userHistory
	options     Options
	requests    atomic.Uint64
}

type Handler struct {
	operations *operations
	media      mediaRuntime
	coding     codingHub
	mcp        mcpHub
	runtimes   *runtimeFleet
	http.Handler
	sessionLock   io.Closer
	reminders     *assistantWorker
	maintenance   *assistantWorker
	ephemeral     *assistantWorker
	incognito     map[string]incognitoChat
	queue         *assistantWorker
	board         *boardWorker
	webchat       *webChatAccess
	tools         *managedRuntime
	research      *researchFetcher
	reports       map[string]*reportFlight
	notifications *notificationHub
	controls      map[chan struct{}]context.CancelFunc
	turns         map[string]*sessionFlight
	detached      int
	closing       bool
	shares        *shareApprovals
	identity      *identityRuntime
	mu            sync.Mutex
	config        Config
	change        ProfileChange
	active        int
	drained       chan struct{}
	documents     *documents.Cache
	router        *router
}

func (handler *Handler) Close() error {
	handler.config.control.stop()
	handler.stopMedia()
	handler.stopReports()
	handler.coding.close()
	for _, slot := range handler.config.extensions {
		slot.close()
	}
	handler.mcp.close()
	handler.runtimes.close()
	handler.stopSessionTurns()
	handler.ephemeral.stop()
	handler.identity.clearPending()
	if handler.board != nil {
		handler.board.stop()
	}
	handler.queue.stop()
	handler.reminders.stop()
	handler.maintenance.stop()

	err := errors.Join(handler.documents.Close(), handler.operations.close())
	if handler.tools != nil {
		err = errors.Join(err, handler.tools.close())
	}

	if handler.sessionLock != nil {
		err = errors.Join(err, handler.sessionLock.Close())
	}

	return err
}

func (workers *pool) needsDocuments(policy CompactionPolicy) bool {
	return workers.planner != nil || len(workers.compactors) > 0 && *policy.OnInputOverflow && *policy.SpecialistEscalation.Enabled
}

func (gateway *router) openDocuments(config Config) (*documents.Cache, error) {
	if !config.PlannerCache.Persists() {
		return documents.New(config.PlannerCache)
	}

	if gateway.options.Keys == nil {
		return nil, errors.New("persistent planner_cache requires an unlocked vault")
	}

	aead, err := gateway.options.Keys.PlannerCipher()
	if err != nil {
		return nil, err
	}

	bindings := make(map[string]string, len(config.Models))
	for _, model := range config.Models {
		bindings[model.Name] = config.plannerBinding(model)
	}

	cache, err := documents.OpenPersistent(config.PlannerCache, aead, bindings)
	if err != nil {
		return nil, err
	}

	gateway.session = cache.Session()[:sessionLength]
	return cache, nil
}

func New(config Config) (*Handler, error) {
	return NewWithOptions(config, Options{})
}

func NewWithOptions(config Config, options Options) (*Handler, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if config.APIKeys != nil && options.Keys == nil {
		return nil, errors.New("API key vault has not been unlocked")
	}

	if config.ProviderVault != nil && !config.providers.Matches(config.ProviderVault) {
		return nil, errors.New("provider vault has not been unlocked")
	}

	if config.Sessions != nil {
		if !options.Assistant.Matches(config.AssistantVault) {
			return nil, errors.New("assistant vault has not been unlocked for this profile")
		}
	}

	config.runtimes = config.newRuntimeFleet()
	if config.Sessions != nil && config.Sessions.Control != nil {
		config.control = newControlHub(*config.Sessions.Control)
	}
	slots, err := config.extensionSlots()
	if err != nil {
		return nil, err
	}
	config.extensions = slots
	workers, err := configuredPool(config, options.NPUs)
	if err != nil {
		return nil, err
	}

	api := &router{workers: workers, options: options, session: rand.Text()[:sessionLength], agents: config.resolvedAgents()}
	api.agentLimits = config.agentLimits()
	api.purposes, api.files = config.Purposes, config.OpenAIFiles
	if api.files != nil && api.files.Private {
		api.fileSession = config.Sessions
		api.fileListen = config.Listen
	}
	api.permissions, err = config.listenerPermissions()
	if err != nil {
		return nil, err
	}

	api.registry, err = config.registry()
	if err != nil {
		return nil, err
	}
	api.planning, _ = config.Planner.compile()
	api.configurePrompts(config)
	api.history.capacity = api.workers.runtime.HistoryPrefixes
	mux := http.NewServeMux()
	handler := &Handler{Handler: mux, router: api, config: config.WithPools()}
	if options.Doctor {
		api.doctor = handler
	}
	if config.control != nil {
		config.control.handler = handler
	}
	handler.runtimes = config.runtimes
	serveModels := func(out http.ResponseWriter, req *http.Request) {
		entry := api.logLookup(req, "models")
		if req.Context().Value(messagesRequestKey{}) != nil {
			messagesModels(out, req, config.AnthropicAliases)
			return
		}

		handler.mu.Lock()
		fingerprint := api.options.Fingerprint
		spaces := api.workers.embeddings
		handler.mu.Unlock()
		if fingerprint != "" {
			out.Header().Set(ConfigHeader, fingerprint)
		}

		out.Header().Set("Content-Type", "application/json")
		models := []map[string]any{{"id": ModelID, "object": "model", "created": 0, "owned_by": ModelID}}
		for _, name := range slices.Sorted(maps.Keys(api.agents)) {
			agent := api.agents[name]
			if !agent.allows(entry.Username) {
				continue
			}

			model := map[string]any{"id": agentPrefix + name, "object": "model", "created": 0, "owned_by": ModelID,
				"apis": []string{ChatAPI, ResponsesAPI}, "agent_revision": agent.revision()}
			if len(agent.Projects) > 0 {
				model["projects"] = slices.Sorted(maps.Keys(agent.Projects))
			}

			if config.Sessions != nil && config.Sessions.MaxChildren > 0 && api.permissions.allows(entry.Username, scopeSessionDelegate) &&
				api.permissions.allows(entry.Username, scopeSessionDetach) && api.permissions.allows(entry.Username, scopeSessionRead) && api.permissions.allows(entry.Username, scopeSessionWrite) {
				var delegates []string
				for _, child := range agent.Delegates {
					if api.agents[child].allows(entry.Username) {
						delegates = append(delegates, child)
					}
				}

				if len(delegates) > 0 {
					model["delegates"] = delegates
				}
			}

			models = append(models, model)
		}

		for _, name := range slices.Sorted(maps.Keys(api.purposes)) {
			purpose := api.purposes[name]
			if slices.Contains(purpose.Users, entry.Username) && api.permissions.allows(entry.Username, scopeChat) {
				models = append(models, map[string]any{"id": purposePrefix + name, "object": "model", "created": 0, "owned_by": ModelID,
					"apis": purpose.APIs, "decisions": purpose.Decisions && api.permissions.allows(entry.Username, scopeDecide)})
			}
		}

		for _, alias := range slices.Sorted(maps.Keys(spaces)) {
			space := spaces[alias]
			if api.permissions.allows(entry.Username, scopeEmbeddings) && space.visible(entry.Username) {
				models = append(models, map[string]any{"id": alias, "object": "model", "created": 0, "owned_by": ModelID,
					"apis": []string{EmbeddingsAPI}, "dimensions": space.Dimensions, "max_batch": space.MaxBatch})
			}
		}

		if id := req.PathValue("model"); id != "" {
			for _, model := range models {
				if model["id"] == id {
					json.NewEncoder(out).Encode(model)
					return
				}
			}

			writeError(out, http.StatusNotFound, "unknown model")
			return
		}

		json.NewEncoder(out).Encode(map[string]any{"object": "list", "data": models})
	}
	register := func(pattern, scope string, next http.HandlerFunc) {
		mux.HandleFunc(pattern, api.permissions.require(scope, next))
	}
	register("GET /v1/models", scopeModels, serveModels)
	register("GET /v1/models/{model}", scopeModels, serveModels)
	register("POST /v1/"+ChatAPI, scopeChat, handler.generate)
	register("POST /v1/"+ResponsesAPI, scopeChat, handler.generate)
	register("POST /v1/"+EmbeddingsAPI, scopeEmbeddings, handler.generate)
	if len(config.Purposes) != 0 {
		register("POST /v1/decisions", scopeDecide, api.permissions.require(scopeChat, handler.serveDecision))
	}
	api.workers.stats.start = time.Now()
	register("GET /v1/status", scopeStatus, handler.serveStatus)
	if options.Keys != nil {
		for _, grant := range api.permissions {
			if grant.scopes[scopeHealth] {
				register("GET "+livePath, scopeHealth, handler.serveHealth)
				register("GET "+readyPath, scopeHealth, handler.serveHealth)
				break
			}
		}

		if len(config.AgentCards) != 0 {
			register("GET /v1/agent-cards", scopeAgentCardsRead, handler.serveAgentCards)
			register("GET /v1/agent-cards/{name}", scopeAgentCardsRead, handler.serveAgentCards)
		}

		if config.Extensions != nil {
			register("GET /v1/extensions", scopeExtensions, handler.serveExtension)
			register("POST /v1/extensions/{name}", scopeExtensions, handler.serveExtension)
		}

		if config.MCP != nil {
			register("POST /v1/mcp/{action}", scopeMCPRead, handler.mcpRequest)
			register("POST /mcp/scoped", scopeMCPServe, api.permissions.require(scopeMCPRead, handler.scopedMCP))
		}

		if config.Research != nil {
			handler.research = newResearchFetcher(*config.Research, int64(api.workers.runtime.HeaderBytes))
			if config.Research.Web != nil {
				handler.reports = make(map[string]*reportFlight)
				register("POST /v1/research/{action}", scopeResearchWeb, handler.serveWebResearch)
			}
			register("GET /v1/research/sources", scopeResearchRead, handler.serveResearch)
			register("POST /v1/research/sources/{name}/fetch", scopeResearchRead, handler.serveResearch)
		}

		if config.Notifications != nil {
			handler.notifications = newNotificationHub(*config.Notifications)
			register("GET /v1/notifications/clients", scopeNotifyPair, handler.serveNotification)
			register(notificationIssue, scopeNotifyPair, handler.serveNotification)
			register("DELETE /v1/notifications/clients/{id}", scopeNotifyPair, handler.serveNotification)
			register(notificationSend, scopeNotifySend, handler.serveNotification)
		}

		if config.ManagedTools != nil {
			register("GET /v1/tools", scopeToolsRead, handler.serveManagedTool)
			register("GET /v1/tools/{name}", scopeToolsRead, handler.serveManagedTool)
			register("POST /v1/tools/search", scopeToolsRead, handler.serveManagedTool)
			register("POST /tools/invoke", scopeToolsRead, api.permissions.require(scopeToolsInvoke, handler.serveManagedTool))
			if config.ManagedTools.Processes != nil {
				for _, method := range []string{"GET", "DELETE"} {
					register(method+" /v1/tools/processes/{id}", scopeToolsRead, api.permissions.require(scopeToolsInvoke, handler.serveManagedTool))
				}
			}
			if config.ManagedTools.MCPResources {
				register("POST /mcp", scopeMCPRead, api.permissions.require(scopeToolsRead, handler.serveMCPResources))
			}
		}

		if config.Sessions != nil {
			handler.turns = make(map[string]*sessionFlight)
			if config.Sessions.Coding != nil {
				handler.registerCoding(register)
			}
			if config.Sessions.Media != nil {
				register("POST /v1/media/{action}", scopeMediaRead, handler.serveMedia)
			}
			handler.registerConversationRoutes(register)
			if config.control != nil {
				register("POST /v1/control/{action}", scopeControlPair, handler.localControl)
			}
			if config.Sessions.Daily != nil {
				register("POST /v1/daily/{action}", scopeDaily, handler.dailyRequest)
			}
			if config.ListenerAccess.Identity != nil {
				handler.identity = newIdentityRuntime(config)
				handler.registerIdentity(register)
			}

			for _, agent := range api.agents {
				if agent.Workspace != nil {
					register("GET /v1/sessions/{id}/workspace", scopeWorkspace, api.permissions.require(scopeSessionRead, handler.serveWorkspace))
					register("GET /v1/sessions/{id}/workspace/{file}", scopeWorkspace, api.permissions.require(scopeSessionRead, handler.serveWorkspace))
					break
				}
			}

			if policy := config.Sessions.WebChat; policy != nil {
				handler.webchat = newWebChatAccess(*policy)
				register("POST /v1/webchat/code", scopeWebChatLogin, api.permissions.require(scopeSessionRead, handler.issueWebChatCode))
			}

			write := api.permissions.require(scopeSessionWrite, handler.serveSession)
			if config.Sessions.Work != nil {
				handler.registerWork(register)
			}
			if config.Sessions.Flows != nil {
				handler.registerFlows(register)
			}
			if config.Sessions.Memory != nil {
				handler.registerMemory(register, *config.Sessions.Memory)
				writeNote := api.permissions.require(scopeMemoryWrite, handler.serveMemoryNote)
				register("GET /v1/memory/notes", scopeMemoryRead, handler.serveMemoryNote)
				register("GET /v1/memory/notes/{id}", scopeMemoryRead, handler.serveMemoryNote)
				register("GET "+noteEvidencePath, scopeMemoryRead, handler.serveMemoryNote)
				register("DELETE "+noteEvidencePath, scopeMemoryRead, writeNote)
				register("POST /v1/memory/notes/search", scopeMemoryRead, handler.serveMemoryNote)
				if config.Sessions.Memory.Recall != nil {
					register("POST /v1/memory/notes/recall", scopeMemoryRead, handler.serveMemoryNote)
				}

				register("POST /v1/memory/notes", scopeMemoryRead, writeNote)
				register("PUT /v1/memory/notes/{id}", scopeMemoryRead, writeNote)
				register("DELETE /v1/memory/notes/{id}", scopeMemoryRead, writeNote)
			}

			if config.Sessions.Attachments != nil {
				writeAttachment := api.permissions.require(scopeAttachmentWrite, handler.serveAttachment)
				register("GET /v1/attachments", scopeAttachmentRead, handler.serveAttachment)
				register("GET /v1/attachments/{id}", scopeAttachmentRead, handler.serveAttachment)
				register("POST /v1/attachments", scopeAttachmentRead, writeAttachment)
				register("DELETE /v1/attachments/{id}", scopeAttachmentRead, writeAttachment)
			}

			if config.Sessions.Reminders != nil {
				writeReminder := api.permissions.require(scopeReminderWrite, handler.serveReminder)
				register("GET /v1/reminders", scopeReminderRead, handler.serveReminder)
				register("GET /v1/reminders/inbox", scopeReminderRead, handler.serveReminder)
				register("GET /v1/reminders/{id}", scopeReminderRead, handler.serveReminder)
				register("POST /v1/reminders", scopeReminderRead, writeReminder)
				register("POST /v1/reminders/{id}/acknowledge", scopeReminderRead, writeReminder)
				if config.Sessions.Reminders.MinInterval > 0 {
					register("POST /v1/reminders/{id}/pause", scopeReminderRead, writeReminder)
					register("POST /v1/reminders/{id}/resume", scopeReminderRead, writeReminder)
				}

				register("DELETE /v1/reminders/{id}", scopeReminderRead, writeReminder)
			}

			register("GET /v1/sessions", scopeSessionRead, handler.serveSession)
			register("GET /v1/sessions/{id}", scopeSessionRead, handler.serveSession)
			register("GET /v1/sessions/{id}/events", scopeSessionRead, handler.sessionEvents)
			if config.Sessions.MaxControlConnections > 0 {
				handler.controls = make(map[chan struct{}]context.CancelFunc)
				register("GET /v1/sessions/{id}/control", scopeSessionRead, api.permissions.require(scopeControlRead, handler.sessionControl))
			}

			register("GET /v1/sessions/{id}/task", scopeSessionRead, handler.sessionTask)
			register("POST /v1/sessions/{id}/children/cancel", scopeSessionRead, api.permissions.require(scopeSessionWrite, handler.cancelChildren))
			if config.Sessions.MaxChildren > 0 {
				delegate := api.permissions.require(scopeChat, handler.delegateSession)
				delegate = api.permissions.require(scopeSessionDelegate, delegate)
				delegate = api.permissions.require(scopeSessionDetach, delegate)
				register("POST /v1/sessions/{id}/children", scopeSessionRead, api.permissions.require(scopeSessionWrite, delegate))
			}
			register("POST /v1/sessions/search", scopeSessionRead, handler.serveSession)
			register("POST /v1/sessions", scopeSessionRead, write)
			register("PATCH /v1/sessions/{id}", scopeSessionRead, write)
			register("DELETE /v1/sessions/{id}", scopeSessionRead, write)
			register("POST /v1/sessions/{id}/fork", scopeSessionRead, write)
			transfer := api.permissions.require(scopeSessionTransfer, handler.transferSession)
			register("POST /v1/sessions/{id}/export", scopeSessionRead, transfer)
			register("POST /v1/sessions/import", scopeSessionRead, api.permissions.require(scopeSessionWrite, transfer))
			register("GET /v1/sessions/{id}/draft", scopeSessionRead, handler.sessionDraft)
			draft := api.permissions.require(scopeSessionWrite, handler.sessionDraft)
			register("PUT /v1/sessions/{id}/draft", scopeSessionRead, draft)
			register("DELETE /v1/sessions/{id}/draft", scopeSessionRead, draft)
			turn := api.permissions.require(scopeChat, handler.serveSessionTurn)
			register("POST /v1/sessions/{id}/turns", scopeSessionRead, api.permissions.require(scopeSessionWrite, turn))
			register("GET /v1/sessions/{id}/turns/{turn}", scopeSessionRead, handler.sessionTurnStatus)
			register("DELETE /v1/sessions/{id}/turns/{turn}", scopeSessionRead, api.permissions.require(scopeSessionWrite, handler.sessionTurnStatus))
			register("GET /v1/sessions/{id}/turns/{turn}/pending", scopeSessionRead, handler.pendingSessionTurn)
			if config.Sessions.DetachedQueue != nil {
				confirm := api.permissions.require(scopeChat, handler.pendingSessionTurn)
				confirm = api.permissions.require(scopeSessionDetach, confirm)
				confirm = api.permissions.require(scopeSessionQueue, confirm)
				register("POST /v1/sessions/{id}/turns/{turn}/confirm", scopeSessionRead, api.permissions.require(scopeSessionWrite, confirm))
			}

			if config.Sessions.Sharing != nil {
				share := api.permissions.require(scopeSessionShare, handler.shareSession)
				register("POST /v1/sessions/{id}/shares/{recipient}", scopeSessionRead, api.permissions.require(scopeSessionWrite, share))
				register("DELETE /v1/sessions/{id}/shares/{recipient}", scopeSessionRead, api.permissions.require(scopeSessionWrite, handler.shareSession))
				register("GET /v1/sessions/{id}/shares", scopeSessionRead, handler.shareSession)
				register("GET /v1/session-shares/{grant}", scopeSessionRead, handler.readSnapshot)
			}
		}

		if access := config.ListenerAccess; access != nil && access.ShareApproval != nil {
			handler.shares = &shareApprovals{policy: *access.ShareApproval, items: make(map[string]shareApproval)}
			register("GET /v1/approvals/{id}", scopeApprove, handler.reviewShare)
			register("POST /v1/approvals/{id}", scopeApprove, handler.reviewShare)
		}

		register("PATCH /v1/workflows/{name}", scopeWrite, handler.updatePersonalWorkflow)
		register("GET "+progressPath, scopeProgress, handler.serveProgress)
		register("GET "+progressPath+"/{snapshot}", scopeProgress, handler.serveRunSnapshot)
		register("GET /v1/keys", scopeKeys, api.listKeys)
		register("GET /v1/cache", scopeCache, handler.serveCache)
		register("GET /v1/cache/{ref}", scopeCache, handler.serveCache)
		handler.Handler = authenticated(options.Keys, api.permissions.limitPrincipals(mux))
		if handler.notifications != nil {
			receive := http.NewServeMux()
			receive.HandleFunc(notificationRedeem, handler.serveNotification)
			receive.HandleFunc(notificationInbox, handler.serveNotification)
			receive.HandleFunc(notificationAck, handler.serveNotification)
			receive.Handle("/", handler.Handler)
			handler.Handler = receive
		}
	}

	if config.AnthropicListener {
		register("POST /v1/messages", scopeChat, handler.generate)
		register("POST /v1/messages/count_tokens", scopeChat, handler.generate)
		handler.Handler = messagesSurface(handler.Handler)
	}

	if api.workers.needsDocuments(api.planning.Compaction) {
		cache, err := api.openDocuments(config)
		if err != nil {
			return nil, fmt.Errorf("open planner cache: %w", err)
		}

		api.documents, handler.documents = cache, cache
	}

	if policy := config.ManagedTools; policy != nil {
		handler.tools, err = newManagedRuntime(context.Background(), *policy)
		if err != nil {
			handler.Close()
			return nil, err
		}

		handler.tools.access = config.ListenerAccess
	}

	handler.operations, err = startOperations(config)
	if err != nil {
		handler.Close()
		return nil, err
	}
	workers.stats.operations = handler.operations

	if config.Sessions != nil {
		var nextReminder time.Time
		handler.sessionLock, err = options.Assistant.LockSessions()
		if err == nil {
			nextReminder, err = config.Sessions.recoverTasks(options.Assistant)
		}

		if err != nil {
			handler.Close()
			return nil, fmt.Errorf("open assistant state: %w", err)
		}

		if reminders := config.Sessions.Reminders; reminders != nil && reminders.MinInterval > 0 {
			handler.reminders = startReminderWorker(*config.Sessions, options.Assistant, options.Logger, nextReminder)
		}

		if memory := config.Sessions.Memory; memory != nil && memory.MaintenanceInterval > 0 {
			handler.maintenance = startMemoryMaintenance(*config.Sessions, options.Assistant, options.Logger)
		}

		if config.Sessions.DetachedQueue != nil {
			worker, ctx := newAssistantWorker()
			handler.queue = worker
			go handler.runTurnQueue(ctx)
		}

		if config.Sessions.Incognito != nil {
			handler.incognito = make(map[string]incognitoChat)
			worker, ctx := newAssistantWorker()
			handler.ephemeral = worker
			go handler.expireIncognito(ctx)
		}

		if config.Sessions.Work != nil {
			handler.startBoard()
		}
	}

	return handler, nil
}

func (gateway *router) logLookup(req *http.Request, resource string) apikey.Entry {
	entry, ok := req.Context().Value(identityKey{}).(apikey.Entry)
	if ok && gateway.options.Logger != nil {
		activity := requestLog{logger: gateway.options.Logger, username: entry.Username, keyName: entry.Name}
		activity.printf("#%d %s", gateway.requests.Add(1), resource)
	}

	return entry
}

func (gateway *router) listKeys(out http.ResponseWriter, req *http.Request) {
	owner := gateway.logLookup(req, "keys")
	entries, err := gateway.options.Keys.ListFor(owner)
	if err != nil {
		writeError(out, http.StatusServiceUnavailable, "API key vault unavailable")
		return
	}

	now := time.Now()
	data := make([]apikey.Metadata, 0, len(entries))
	for _, entry := range entries {
		data = append(data, entry.Metadata(now))
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

func normalizeResponsesEffort(body map[string]json.RawMessage) error {
	alias := body["reasoning_effort"]
	if alias == nil {
		return nil
	}

	delete(body, "reasoning_effort")
	if string(alias) == "null" {
		return nil
	}

	var reasoning map[string]json.RawMessage
	if raw := body["reasoning"]; raw != nil && json.Unmarshal(raw, &reasoning) != nil {
		return errors.New("reasoning must be an object")
	}

	if effort := reasoning["effort"]; effort != nil && string(effort) != "null" {
		var native, flat string
		if json.Unmarshal(effort, &native) != nil || json.Unmarshal(alias, &flat) != nil || native != flat {
			return errors.New("conflicting reasoning.effort and reasoning_effort")
		}

		return nil
	}

	if reasoning == nil {
		reasoning = make(map[string]json.RawMessage)
	}

	reasoning["effort"] = alias
	body["reasoning"], _ = json.Marshal(reasoning)
	return nil
}

func (gateway *router) route(out http.ResponseWriter, req *http.Request) {
	api := strings.TrimPrefix(req.URL.Path, "/v1/")
	countMessages := api == "messages/count_tokens"
	if countMessages {
		api = ChatAPI
	}

	settings := gateway.workers.runtime
	input := http.MaxBytesReader(out, req.Body, int64(settings.RequestBytes))
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	activity := requestLog{ResponseWriter: out, logger: gateway.options.Logger, stage: "input", stats: gateway.workers.stats}
	activity.api = api
	activity.username = entry.Username
	activity.metricBytes = int(settings.MetricBytes)
	activity.keyName = entry.Name
	activity.id = gateway.requests.Add(1)
	if activity.stats.operations != nil {
		run := rand.Text()
		if workflow, ok := req.Context().Value(manualRunKey{}).(*WorkflowResult); ok {
			run = workflow.ID
		}
		req = req.WithContext(WithOperationRun(req.Context(), run))
		out.Header().Set("X-LLMGW-Run", run)
	}
	activity.start = time.Now()
	activity.stats.begin()
	defer activity.finish(req.Context())
	out = &activity

	data, err := io.ReadAll(input)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, fmt.Sprintf("cannot read request; limit is %d bytes", settings.RequestBytes))
		return
	}

	if api == EmbeddingsAPI {
		gateway.serveEmbeddings(&activity, req, data)
		return
	}

	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil || body == nil {
		writeError(out, http.StatusBadRequest, "expected a JSON object")
		return
	}

	var model string
	_ = json.Unmarshal(body["model"], &model)
	if _, found := gateway.workers.embeddings[model]; found {
		writeError(out, http.StatusBadRequest, "model unavailable for generation")
		return
	}

	name, namedAgent := strings.CutPrefix(model, agentPrefix)
	purposeName, namedPurpose := strings.CutPrefix(model, purposePrefix)
	purpose := gateway.purposes[purposeName]
	if namedPurpose && (!slices.Contains(purpose.Users, entry.Username) || !slices.Contains(purpose.APIs, api) || !directInferenceHeaders(req.Header)) {
		writeError(out, http.StatusNotFound, "unknown purpose or unavailable API")
		return
	}

	files, fileStatus, fileErr := gateway.prepareFiles(req, entry, api, body)
	if fileErr != nil {
		writeError(out, fileStatus, fileErr.Error())
		return
	}

	if files && namedPurpose && purpose.Pool != gateway.files.Pool {
		writeError(out, http.StatusBadRequest, "purpose is not the approved file pool")
		return
	}

	if namedAgent {
		agent := gateway.agents[name]
		if !agent.allows(entry.Username) {
			writeError(out, http.StatusNotFound, "unknown model")
			return
		}

		if !directInferenceHeaders(req.Header) {
			writeError(out, http.StatusBadRequest, "named agents require direct inference")
			return
		}

		if err := agent.apply(req.Context(), api, body); err != nil {
			writeError(out, http.StatusBadRequest, err.Error())
			return
		}

		if int64(len(planJSON(body))) > int64(settings.RequestBytes) {
			writeError(out, http.StatusRequestEntityTooLarge, "agent request exceeds request byte limit")
			return
		}

		if err := gateway.admitAgent(name, entry.Username); err != nil {
			err.write(out)
			return
		}
	}

	if api == ResponsesAPI {
		if err := normalizeResponsesEffort(body); err != nil {
			writeError(out, http.StatusBadRequest, err.Error())
			return
		}
	}

	task, needs, err := gateway.workers.rules.inspectTask(api, body)
	if namedPurpose {
		needs.targetPool = purpose.Pool
	}

	if files {
		needs.targetPool, needs.files = gateway.files.Pool, gateway.files
		if errors.Is(err, errMissingUser) && needs.messages.document {
			task.user, err = gateway.workers.rules.MediaPlaceholder, nil
		}
	}

	needs.pinnedInput = files || namedPurpose
	if writer, ok := activity.ResponseWriter.(*messagesWriter); ok {
		needs.controls = writer.controls
		needs.pinnedInput = writer.controls != nil
	}

	if err != nil && !(errors.Is(err, errMissingUser) && gateway.workers.planner != nil && pendingHandoff(api, body)) {
		writeError(out, http.StatusBadRequest, err.Error())
		return
	}

	if gateway.doctor != nil && !countMessages {
		agent := ""
		if namedAgent {
			agent = name
		}
		if err := gateway.doctor.attachDoctorNotes(req, entry, api, agent, task.user, body); err != nil {
			memoryError(out, err)
			return
		}
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(settings.RequestTimeout))
	defer cancel()
	if entry.ID != "" {
		ids := req.Header.Values(ProgressIDHeader)
		if len(ids) > 1 || (len(ids) == 1 && !progressID.MatchString(ids[0])) {
			writeError(out, http.StatusBadRequest, ProgressIDHeader+" must be a single UUID")
			return
		}

		progress := gateway.track(entry, api, req.Header.Get(ProgressIDHeader), activity.start)
		activity.tracked = progress
		defer gateway.progress.Delete(progress.id)
		ctx = context.WithValue(ctx, progressKey{}, &progress.main)
	}

	needs.identity = entry.ID
	needs.username = entry.Username
	canRun := !namedAgent && !namedPurpose && !files && (entry.ID == "" || gateway.permissions.allows(entry.Username, scopeRun))
	if !canRun && pendingHandoff(api, body) {
		writeError(out, http.StatusForbidden, "listener permission denied")
		return
	}

	var control planControl
	if canRun && gateway.workers.planner != nil {
		control, err = gateway.control(api, body, req, entry.ID, task.user)
		if err != nil {
			if errors.Is(err, documents.ErrMissing) {
				activity.continuationGone("conversation checkpoint unavailable", gateway.planning.ContinuationMessage)
			} else {
				writeError(out, http.StatusBadRequest, err.Error())
			}
			return
		}
	} else if req.Header.Get(ResumeHeader) != "" {
		activity.continuationGone("planner disabled", gateway.planning.ContinuationMessage)
		return
	}

	switch {
	case namedAgent:
		needs.directReason = "named_agent"
	case namedPurpose:
		needs.directReason = "purpose"
	case files:
		needs.directReason = "file_input"
	case !canRun:
		needs.directReason = "workflow_permission"
	case req.Header.Get(RunHeader) == directFlow:
		needs.directReason = "direct_requested"
	}

	needs.direct = needs.directReason != ""
	if err := gateway.selectWorkflow(req, api, body, task, &needs, &control); err != nil {
		writeError(out, http.StatusBadRequest, err.Error())
		return
	}

	if needs.direct {
		taskProgress(ctx).setWorkflow(cmp.Or(needs.workflow, directFlow))
	}

	planRequest := control.workflow != "" || gateway.workers.planner != nil && needs.choices == nil && !needs.direct && (control.resumeID != "" ||
		(gateway.planning.Mode == toolsMode && planningRequest(api, body)) ||
		(gateway.planning.Mode == adaptiveMode && pendingHandoff(api, body)))
	var selected reservation
	if !planRequest {
		var status int
		selected, status, err = gateway.assign(ctx, api, body, task, &needs, &activity)
		if selected.work != "" {
			out.Header().Set(WorkloadHeader, string(selected.work))
		}

		if needs.category != "" {
			out.Header().Set(CategoryHeader, needs.category)
		}

		if err != nil {
			if req.Context().Err() == nil {
				gateway.writeRouteError(&activity, status, err)
			}

			return
		}

		control.work, control.workflow, control.category = selected.work, selected.workflow, needs.category
		planRequest = selected.release == nil && control.workflow != "" && control.workflow != directFlow
		if control.workflow != "" {
			out.Header().Set(WorkflowHeader, control.workflow)
		}
	}

	if countMessages {
		if selected.release != nil {
			defer selected.release()
		}

		worker := selected.worker
		worker.messagesControls = needs.controls
		if planRequest || selected.release == nil || !nativeGeneration(worker.Protocol) {
			writeError(out, http.StatusBadRequest, "exact token counting unavailable for this route")
			return
		}

		request := generationRequest{api: api, body: body}
		if err := request.prepareBody(worker, needs.effort, nil); err != nil {
			writeError(out, http.StatusBadRequest, err.Error())
			return
		}

		count, err := worker.countInput(ctx, request.body)
		if err != nil {
			if errors.Is(err, errInsufficientQuota) {
				gateway.workers.coolQuota(worker.Name)
			}

			gateway.writeRouteError(&activity, http.StatusBadGateway, err)
			return
		}

		json.NewEncoder(out).Encode(map[string]int{"input_tokens": count})
		return
	}

	if !planRequest && (control.concurrent != 0 || control.queued != nil) {
		selected.release()
		writeError(out, http.StatusBadRequest, "task limits require a named workflow")
		return
	}

	if planRequest {
		release, ok := gateway.registry.admit(entry.ID)
		if !ok {
			writeError(out, http.StatusTooManyRequests, "active workflow limit reached")
			return
		}
		defer release()
		if needs.choices != nil && catalogWorkflow(control.workflow) {
			activity.stage = "workflow"
			turn, status, err := gateway.runCatalogWorkflow(ctx, entry, needs.choices, control.workflow, task, &activity)
			if err != nil {
				gateway.writeRouteError(&activity, status, err)
				return
			}

			sendPlan(out, api, string(body["stream"]) == "true", turn)
			return
		}

		needs.choices = nil
		activity.stage = plannerPool
		turn, status, err := gateway.plan(ctx, api, body, needs, &activity, control)
		if status == http.StatusGone && control.resumeID == "" && *gateway.planning.RedeliverInterrupted && pendingHandoff(api, body) {
			if saved, ok := gateway.undelivered(entry.ID, api, body, control, &activity); ok {
				turn, err = saved, nil
			}
		}

		if err == nil && activity.deliveryID != "" {
			gateway.deliverContinuation(req, entry.ID, api, body, control, &activity, turn)
			return
		}

		if req.Context().Err() != nil {
			return
		}

		if activity.status != 0 {
			if err != nil {
				gateway.planStreamError(&activity, api, status, err)
				return
			}

			writePlanBody(out, api, true, turn)
			return
		}

		if err != nil {
			if status == http.StatusGone {
				reason := "tool continuation unavailable"
				if control.resumeID != "" {
					reason = "checkpoint unavailable"
				}

				if errors.Is(err, errContinuationClaim) {
					reason = errContinuationClaim.Error()
				} else if errors.Is(err, errWorkflowChanged) {
					reason = errWorkflowChanged.Error()
				}

				activity.continuationGone(reason, gateway.planning.ContinuationMessage)
				return
			}

			var failure *routeFailure
			var limit *completionLimitError
			switch {
			case errors.As(err, &limit):
				activity.cause = err
				activity.plannerError = fmt.Sprintf("%s round=%d", limit.reason, activity.planRound)
				out.Header().Set(EndpointHeader, limit.worker.Name)
				out.Header().Set(PoolHeader, limit.worker.Pool)
				out.Header().Set("Content-Type", "application/json")
				out.WriteHeader(status)
				json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
					"type":    "gateway_error",
					"code":    completionLimitCode,
					"message": limit.Error(),
				}})
				return
			case errors.As(err, &failure):
				activity.plannerError = failure.reason
				if failure.endpoint != "" {
					out.Header().Set(EndpointHeader, failure.endpoint)
					out.Header().Set(PoolHeader, failure.pool)
				}
			}

			gateway.writeRouteError(&activity, status, err)
			return
		}

		sendPlan(out, api, string(body["stream"]) == "true", turn)
		return
	}

	if selected.workflow == chatWorkflow && body["tools"] != nil {
		turns, turnErr := plannerTurns(api, body)
		if turnErr != nil && activity.logger != nil {
			activity.printf("#%d tool_selection history=unavailable fallback=latest", activity.id)
		}

		needs.menu = newToolWindow("chat", selected.workflow, "", turns)
		needs.menu.task = userRequest(task.user)
	}

	attempt := 1
	for {
		activity.stage = "budget"
		request, status, err := gateway.preflight(ctx, &selected, &needs, body, nil, &activity)
		out.Header().Set(EndpointHeader, selected.worker.Name)
		out.Header().Set(PoolHeader, selected.worker.Pool)
		if err != nil {
			var failure *routeFailure
			if errors.As(err, &failure) {
				activity.plannerError = failure.reason
			}

			gateway.writeRouteError(&activity, status, err)
			return
		}

		if api == ChatAPI && !selected.worker.Exceptional {
			selected.limits, err = gateway.workers.responseLimits(selected, selected.worker)
			if err != nil {
				selected.release()
				writeError(out, http.StatusInternalServerError, "response loop rule failed")
				return
			}
		}

		stall := gateway.forward(ctx, out, request, needs, selected, &activity)
		if stall == nil {
			return
		}

		if errors.Is(stall, errInsufficientQuota) {
			if err := gateway.retryQuota(ctx, &selected, &needs, &activity, stall); err != nil {
				gateway.writeRouteError(&activity, http.StatusServiceUnavailable, err)
				return
			}

			continue
		}

		next, status, err := gateway.afterStall(ctx, selected, attempt, stall, &needs, &activity)
		if err == stall {
			if err == errResponseLoop {
				gateway.workers.rememberLoop(needs, selected.limits.RetryWindow)
			}

			code, _ := stallKind(err)
			out.Header().Set("Content-Type", "application/json")
			out.WriteHeader(status)
			json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
				"type":    "gateway_error",
				"code":    code,
				"message": err.Error(),
			}})
			return
		}

		if err != nil {
			gateway.writeRouteError(&activity, status, err)
			return
		}

		selected = next
		attempt++
	}
}

func (activity *requestLog) continuationGone(reason, message string) {
	activity.stage = plannerPool
	activity.plannerError = reason
	activity.Header().Set(WorkloadHeader, plannerPool)
	activity.Header().Set(PoolHeader, plannerPool)
	activity.Header().Set("Content-Type", "application/json")
	activity.WriteHeader(http.StatusGone)
	json.NewEncoder(activity).Encode(map[string]any{"error": map[string]any{
		"type":      "invalid_request_error",
		"code":      "planner_continuation_unavailable",
		"retryable": false,
		"message":   message,
	}})
}

func (settings Runtime) quotaError() map[string]any {
	return map[string]any{
		"type":      quotaCode,
		"code":      quotaCode,
		"retryable": false,
		"message":   *settings.QuotaMessage,
	}
}

func providerInputError(err error) bool {
	return errors.Is(err, errMessagesInput) || errors.Is(err, errGeminiInput) || errors.Is(err, errOpenRouterInput) ||
		errors.Is(err, errHostedChatInput) || errors.Is(err, errOllamaInput)
}

func (gateway *router) writeRouteError(out *requestLog, status int, err error) {
	out.cause = err
	if providerInputError(err) {
		status = http.StatusBadRequest
	}

	if errors.Is(err, errInsufficientQuota) {
		if out.plannerError == "" {
			out.plannerError = quotaCode
		}

		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(gateway.workers.runtime.QuotaStatus)
		json.NewEncoder(out).Encode(map[string]any{"error": gateway.workers.runtime.quotaError()})
		return
	}

	if status == http.StatusRequestEntityTooLarge {
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(status)
		json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
			"type":    "invalid_request_error",
			"code":    "context_length_exceeded",
			"message": strings.ReplaceAll(gateway.planning.Compaction.OverflowMessage, "{error}", err.Error()),
		}})
		return
	}

	var busy *capacityError
	if errors.As(err, &busy) {
		gateway.workers.stats.busyResponse()
		delay := time.Duration(gateway.workers.runtime.RetryAfter)
		seconds := 1 + int64((delay-1)/time.Second)
		out.capacityFailure(busy)
		out.Header().Set("Retry-After", fmt.Sprint(seconds))
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(gateway.workers.runtime.BusyStatus)
		json.NewEncoder(out).Encode(map[string]any{"error": map[string]any{
			"type":                "gateway_error",
			"code":                capacityCode,
			"retryable":           true,
			"retry_after_seconds": seconds,
			"reason":              busy.reason,
			"pool":                busy.pool,
			"message":             busy.Error(),
		}})
		return
	}

	writeError(out, status, err.Error())
}

type reservation struct {
	workflow   string
	compacting bool
	worker     Endpoint
	work       Workload
	facts      requestFacts
	queueAPI   string
	watchRetry *watchRetry
	limits     LoopLimits
	prefix     historyKey
	release    func()
}

func (gateway *router) assign(ctx context.Context, api string, body map[string]json.RawMessage, task taskInput, needs *requirements, activity *requestLog) (reservation, int, error) {
	activity.stage = "classify"
	classifyStart := time.Now()
	queueFacts := requestFacts{API: api, Vision: needs.vision, Effort: needs.effort}
	facts := queueFacts
	if activity.component {
		api = ChatAPI
		facts.API = api
	}

	history := gateway.historyFor(needs.identity)
	classifierInput := history.prepare(api, task)
	var agentInput string
	if !activity.component && !needs.direct && needs.choices != nil {
		classifierInput.choices = needs.choices
		agentInput = "unavailable"
		// VS Code may send workspace context as separate, earlier user turns.
		if _, agent := needs.choices.labels[workflowLabel+agentWorkflow]; agent {
			classifierInput.text = task.turns[len(task.turns)-1].text
			agentInput = "latest"
			if classifierInput.text != strings.TrimSpace(task.user) {
				agentInput = "wrapped"
			}
		}
	}

	needs.match = classifierInput.match
	selected := reservation{facts: facts, queueAPI: queueFacts.API, prefix: classifierInput.key, workflow: needs.workflow}
	if needs.targetPool != "" {
		selected.work = Workload(needs.targetPool)
		return gateway.reserveAnswer(ctx, body, needs, activity, selected, 0)
	}

	work := needs.workload
	if work == "" && activity.component {
		routes := gateway.planning.RoleRoutes
		if gateway.registry != nil && gateway.registry.definitions[needs.workflow] != nil {
			routes = gateway.registry.definitions[needs.workflow].RoleRoutes
		}
		work = routes[needs.role]
	}
	var err error
	if work == "" && !needs.classifierRoute && gateway.registry != nil && gateway.registry.workload.Enabled() {
		work, err = gateway.registry.workload.Decide(gateway.clues(queueFacts.API, task, body, needs, activity.component))
		if err != nil {
			return reservation{}, http.StatusInternalServerError, errors.New("workload rule failed")
		}
	}
	var classifier Endpoint
	releaseClassifier := func() {}
	activity.classifyInput = "rule"
	cache := needs.identity != "" && gateway.registry != nil && *gateway.registry.CacheWorkloads && classifierInput.choices == nil
	if work == "" && !needs.classifierRoute && cache && classifierInput.mode == "replay" && classifierInput.facts == queueFacts && classifierInput.work != "" {
		work = classifierInput.work
		activity.classifyInput = "cached"
	}

	if work == "" || gateway.workers.rules.Category != nil || api == ChatAPI && gateway.workers.exceptional != nil {
		classifier, releaseClassifier, err = gateway.workers.acquireClassifier(ctx, queueFacts)
		if err != nil && ctx.Err() != nil {
			return reservation{}, http.StatusRequestTimeout, ctx.Err()
		}

		if errors.Is(err, ErrBusy) || errors.Is(err, errInsufficientQuota) {
			return reservation{}, http.StatusServiceUnavailable, err
		}

		if err != nil {
			return reservation{}, http.StatusServiceUnavailable, errors.New("no enabled classifier")
		}

		activity.classifier = classifier.Name
	}

	var failed *quotaRetry
	decide := func(run func() error) error {
		for {
			cause := run()
			if !errors.Is(cause, errInsufficientQuota) {
				return cause
			}

			gateway.workers.coolQuota(classifier.Name)
			releaseClassifier()
			if failed == nil {
				failed = &quotaRetry{rejected: make(map[string]bool)}
			}

			failed.rejected[classifier.Name] = true
			retry := requirements{retry: !classifier.IsClassifier(), quotaRetry: failed, username: needs.username}
			next, release, err := gateway.workers.acquireWorker(ctx, Classification, ChatAPI, queueFacts, retry)
			if err != nil {
				releaseClassifier = func() {}
				return cause
			}

			classifier, releaseClassifier = next, release
			activity.classifier = next.Name
		}
	}

	routeTask := needs.category == "" && (gateway.workers.rules.Category != nil || gateway.workers.policy.route.Enabled())
	var input categoryFacts
	if routeTask {
		input = categoryFacts{
			requestFacts: queueFacts, Label: string(work), Text: userRequest(task.user),
			Role: needs.role, Component: activity.component, Tools: hasToolEntries(body["tools"]) || hasToolEntries(body["functions"]),
		}
	}

	category := func() error {
		result, err := gateway.workers.taskCategory(ctx, classifier, classifierInput.mode, &input, activity)
		needs.category = result
		return err
	}
	if routeTask && needs.categoryStep != nil && gateway.workers.rules.Category != nil {
		err = decide(category)
		if pool := needs.categoryStep.CategoryPool(needs.category); pool != "" {
			needs.targetPool, work = pool, Workload(pool)
			activity.classifyInput = "category"
		}
	}

	classify := err == nil && work == ""
	if classify {
		activity.classifyInput = classifierInput.mode
		activity.agentInput = agentInput
		workload := func() error {
			result, err := gateway.workers.classify(ctx, classifier, classifierInput, facts, activity)
			work = result
			return err
		}
		err = decide(workload)
		if (err == errClassifierContext || err == errClassifierLength || retryNPUDecision(err)) && ctx.Err() == nil {
			releaseClassifier()
			retryPool := gateway.workers.retry.Name
			if activity.logger != nil {
				activity.printf("#%d classify classifier=%q classify_input=%s reason=%q retry=local_%s",
					activity.id,
					classifier.Name,
					classifierInput.mode,
					err.Error(),
					retryPool)
			}

			classifier, releaseClassifier, err = gateway.workers.acquireWorker(ctx, Classification, ChatAPI, queueFacts, requirements{retry: true, username: needs.username})
			if err != nil && ctx.Err() != nil {
				return reservation{}, http.StatusRequestTimeout, ctx.Err()
			}

			if err != nil {
				activity.classifyError = "no local " + retryPool + " Chat worker for classification"
				if errors.Is(err, ErrBusy) {
					activity.classifyError = "local " + retryPool + " classifiers are temporarily unavailable"
					return reservation{}, http.StatusServiceUnavailable, err
				}

				return reservation{}, http.StatusServiceUnavailable, errors.New(activity.classifyError)
			}

			activity.classifier = classifier.Name
			gateway.workers.notePrefill(classifier.Name, "", historyKey{})
			err = decide(workload)
		}
	}

	if errors.Is(err, accounting.ErrBudget) || errors.Is(err, errLedgerUnavailable) {
		releaseClassifier()
		return reservation{}, operationStatus(err), err
	}

	if choices := classifierInput.choices; err == nil && choices != nil && choices.selected != "" {
		releaseClassifier()
		name := choices.selected
		if flow := gateway.registry.definitions[name]; flow != nil && flow.Steps[0].Type == directFlow {
			selection, err := flow.resolveInputs(nil)
			if err != nil {
				return reservation{}, http.StatusInternalServerError, err
			}

			step := flow.Steps[0]
			needs.choices = nil
			needs.direct, needs.workflow, needs.workload = true, name, step.Workload
			needs.targetPool, needs.classifierRoute = step.TargetPool(selection.pools), selection.classify
			return gateway.assign(ctx, api, body, task, needs, activity)
		}

		return reservation{workflow: name}, 0, nil
	}

	var preference RoutePreference
	if err == nil && routeTask {
		input.Label = string(work)
		if needs.category == "" {
			err = decide(category)
		}

		if err == nil {
			preference, err = gateway.workers.policy.route.Decide(routeFacts{input, needs.category})
			if err != nil {
				err = classifierError("task routing rule failed")
			}
		}

		if len(preference.Prefer) != 0 {
			needs.route = &preference
		}
	}

	if err != nil {
		releaseClassifier()
		activity.classifyError = "classifier request failed"
		if errors.Is(err, errInsufficientQuota) {
			activity.classifyError = quotaCode
		} else if failure, ok := err.(classifierError); ok {
			activity.classifyError = failure.Error()
		}

		return reservation{}, http.StatusBadGateway, err
	}

	if classify {
		if cache {
			classifierInput.work, classifierInput.facts = work, queueFacts
		}
		history.remember(classifierInput)
	}
	var workflow string
	if needs.direct {
		workflow = directFlow
		if needs.workflow != "" {
			workflow = needs.workflow
		}
	} else if !activity.component && (needs.choices != nil || gateway.workers.planner != nil && (gateway.planning.Mode == adaptiveMode || preference.Workflow != "")) {
		if needs.choices != nil && preference.Workflow == "" {
			preference.Workflow = needs.choices.chat
		}

		workflow = gateway.planning.workflow(work, api, task, body, preference.Workflow)
		var definition *compiledWorkflow
		if gateway.registry != nil {
			if gateway.registry.disabled[workflow] || gateway.workers.planner == nil && gateway.registry.definitions[workflow] == nil {
				workflow = directFlow
			}

			if gateway.registry.definitions[workflow] != nil {
				definition = gateway.activeWorkflow(workflow, gateway.clues(api, task, body, needs, false))
				if definition == nil {
					workflow = directFlow
				}
			}
		}
		if definition != nil && definition.Steps[0].Type == directFlow {
			step := definition.Steps[0]
			selection, err := definition.resolveInputs(nil)
			if err != nil {
				releaseClassifier()
				return reservation{}, http.StatusInternalServerError, err
			}

			if selection.classify && !classify {
				releaseClassifier()
				needs.direct, needs.workflow, needs.classifierRoute = true, workflow, true
				needs.workload = ""
				return gateway.assign(ctx, api, body, task, needs, activity)
			}

			if target := step.TargetPool(selection.pools); target != "" {
				releaseClassifier()
				needs.targetPool = target
				selected.work, selected.workflow = Workload(target), workflow
				return gateway.reserveAnswer(ctx, body, needs, activity, selected, time.Since(classifyStart))
			}

			if label := step.Workload; label != "" {
				work = label
			}
		} else if workflow != directFlow {
			releaseClassifier()
			return reservation{work: work, workflow: workflow}, 0, nil
		}
	}

	if api == ChatAPI && gateway.workers.exceptional != nil {
		judge := func() error {
			input := classifierFacts{facts, classifier.Name, classifierInput.mode, "judge"}
			return gateway.workers.evaluateEscalation(ctx, classifier, input, body["messages"], task.user, work, needs)
		}
		if err := decide(judge); err != nil && !errors.Is(err, errInsufficientQuota) {
			releaseClassifier()
			return reservation{}, http.StatusInternalServerError, errors.New("exceptional routing rule failed")
		}
	}

	releaseClassifier()
	selected.work, selected.workflow = work, workflow
	return gateway.reserveAnswer(ctx, body, needs, activity, selected, time.Since(classifyStart))
}

func (gateway *router) reserveAnswer(ctx context.Context, body map[string]json.RawMessage, needs *requirements, activity *requestLog, selected reservation, classification time.Duration) (reservation, int, error) {
	activity.stage = "route"
	if !activity.component {
		taskProgress(ctx).setWorkflow(cmp.Or(selected.workflow, directFlow))
	}

	queueFacts := selected.facts
	queueFacts.API = selected.queueAPI
	worker, release, err := gateway.workers.acquireWorker(ctx, selected.work, selected.facts.API, queueFacts, *needs)
	if err != nil && ctx.Err() != nil {
		return selected, http.StatusRequestTimeout, ctx.Err()
	}

	if err != nil {
		return selected, http.StatusServiceUnavailable, err
	}

	if worker.Exceptional {
		if needs.promotedLabel != "" {
			selected.work = needs.promotedLabel
		}

		if needs.escalation == "" {
			needs.escalation = "overflow"
		}
	} else if needs.escalation != "" {
		needs.escalation += "_deferred"
	}

	needs.effort = worker.mappedEffort(needs.effort)
	if activity.logger != nil {
		activity.selected(selected.facts.API, selected.work, worker, *needs, classification, body)
	}

	selected.worker, selected.release = worker, release
	return selected, 0, nil
}

func (gateway *router) retryQuota(ctx context.Context, selected *reservation, needs *requirements, activity *requestLog, cause error) error {
	previous := selected.worker.Name
	if needs.quotaRetry == nil {
		needs.quotaRetry = &quotaRetry{rejected: make(map[string]bool), overflow: !needs.planning || activity.component}
	}

	needs.quotaRetry.rejected[previous] = true
	next, err := gateway.workers.reselect(ctx, *selected, *needs)
	if err != nil {
		if errors.Is(err, ErrUnsupported) || errors.Is(err, errInsufficientQuota) {
			return cause
		}

		return err
	}

	if activity.logger != nil {
		activity.printf("#%d quota_retry previous=%q pool=%q endpoint=%q",
			activity.id,
			previous,
			next.worker.Pool,
			next.worker.Name)
	}

	*selected = next
	selected.limits = LoopLimits{}
	needs.effort = next.worker.mappedEffort(next.facts.Effort)
	return nil
}

func (gateway *router) forward(ctx context.Context, out http.ResponseWriter, request generationRequest, needs requirements, selected reservation, activity *requestLog) (stall error) {
	defer selected.release()
	selected.worker.messagesControls = needs.controls
	if writer, ok := activity.ResponseWriter.(*messagesWriter); ok {
		writer.metadata = nil
		if selected.worker.Protocol == AnthropicMessages {
			writer.metadata = new(messagesMetadata)
			selected.worker.messagesMetadata = writer.metadata
		}
	}

	worker := selected.worker
	api, body := request.api, request.body
	reads := request.reads

	activity.stage = "upstream"
	activity.usage = nil
	if gateway.options.RequestUsage && api == ChatAPI {
		requestStreamUsage(body)
	}

	attempt, err := gateway.workers.stats.reserveAttempt(ctx, worker, activity.username)
	if err != nil {
		writeError(out, operationStatus(err), err.Error())
		return nil
	}
	start := time.Now()
	response, err := gateway.postGeneration(ctx, selected, api, body, request.budget.limit, activity)
	if providerInputError(err) {
		if attempt != "" {
			gateway.workers.stats.operations.settle(attempt, start, CostTotals{MissingUsage: 1})
		}
		gateway.writeRouteError(activity, http.StatusBadRequest, err)
		return nil
	}

	if errors.Is(err, ErrBusy) {
		if attempt != "" {
			gateway.workers.stats.operations.settle(attempt, start, CostTotals{MissingUsage: 1})
		}
		gateway.writeRouteError(activity, http.StatusServiceUnavailable, err)
		return nil
	}

	defer func() {
		if errors.Is(stall, errInsufficientQuota) || activity.quotaFailed {
			gateway.workers.coolQuota(worker.Name)
		}

		if ctx.Err() != context.Canceled {
			success := ctx.Err() == nil && activity.status == http.StatusOK && activity.stage == "upstream" &&
				activity.answerSeen && !activity.incomplete
			gateway.workers.recordResponse(worker, time.Since(start), success)
		}

		gateway.workers.stats.finishAttempt(attempt, worker, start, activity.usage)
	}()

	if errors.Is(err, errInsufficientQuota) {
		return err
	}

	if err == errReasoningStalled {
		activity.stage = "reasoning_watchdog"
		return err
	}

	if err == errResponseLoop {
		activity.stage = "response_loop"
		return err
	}

	if err != nil {
		gateway.writeRouteError(activity, http.StatusBadGateway, err)
		return
	}

	defer response.Body.Close()
	streaming := strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream")
	activity.progress = nil
	if tracked, ok := response.Body.(*progressBody); ok {
		activity.progress = tracked.task
	}

	var source io.Reader = response.Body
	if response.StatusCode >= http.StatusBadRequest || response.StatusCode == http.StatusOK {
		var failure providerFailure
		limit := int64(gateway.workers.runtime.ErrorBytes)
		if streaming && response.StatusCode == http.StatusOK {
			failure, source = readStreamFailure(source, limit)
		} else if response.StatusCode != http.StatusOK || response.ContentLength <= limit {
			failure, source = readProviderFailure(source, limit)
		}

		if response.StatusCode == http.StatusPaymentRequired || failure.insufficientQuota() {
			return errInsufficientQuota
		}
	}

	checkReads := reads != nil && response.StatusCode == http.StatusOK
	if checkReads && !streaming {
		limit := int64(gateway.workers.runtime.ReplyBytes)
		data, err := io.ReadAll(io.LimitReader(source, limit+1))
		if err != nil {
			writeError(out, http.StatusBadGateway, "cannot read upstream response")
			return
		}

		if int64(len(data)) > limit {
			writeError(out, http.StatusBadGateway, "tool response exceeds runtime.reply_bytes")
			return
		}

		if replacement := reads.inspect(data, activity); replacement != nil {
			var updated []byte
			if activity.deniedCalls() == 0 {
				updated = reads.replaceTools(data, replacement.ToolCalls)
			}

			if updated == nil {
				activity.observe(data, nil)
				sendPlan(out, api, false, *replacement)
				return
			}

			data = updated
		}

		source = bytes.NewReader(data)
	}

	for _, name := range []string{"Content-Type", "Cache-Control", "Retry-After", "X-Request-ID"} {
		if needs.identity != "" && name == "Cache-Control" {
			continue
		}

		if value := response.Header.Get(name); value != "" {
			out.Header().Set(name, value)
		}
	}

	out.WriteHeader(response.StatusCode)
	var dest io.Writer = out
	if streaming {
		dest = streamWriter{out}
	}

	if streaming && checkReads {
		reads.limit = int(gateway.workers.runtime.ReplyBytes)
		err = reads.relayStream(dest, source, activity)
	} else {
		err = activity.relay(dest, source, streaming)
	}

	if err != nil {
		activity.stage = "interrupted"
		panic(http.ErrAbortHandler)
	}

	if needs.identity != "" && !worker.Exceptional && response.StatusCode == http.StatusOK {
		gateway.workers.notePrefill(worker.Name, needs.identity, selected.prefix)
	}

	return nil
}

func (worker Endpoint) prepare(api string, body map[string]json.RawMessage, requested string) error {
	body["model"], _ = json.Marshal(worker.Model)
	if requested != "" && len(worker.ReasoningEfforts) > 0 {
		worker.ReasoningEffort = requested
	}

	fixed := worker.FixedReasoningEffort != ""
	if !fixed && worker.ReasoningEffort == "" {
		return nil
	}

	if api == ChatAPI {
		if fixed {
			delete(body, "reasoning_effort")
		} else {
			body["reasoning_effort"], _ = json.Marshal(worker.ReasoningEffort)
		}

		return nil
	}

	var reasoning map[string]json.RawMessage
	if raw := body["reasoning"]; raw != nil && json.Unmarshal(raw, &reasoning) != nil {
		return errors.New("reasoning must be an object")
	}

	if fixed {
		delete(reasoning, "effort")
		if len(reasoning) == 0 {
			delete(body, "reasoning")
			return nil
		}
	} else {
		if reasoning == nil {
			reasoning = make(map[string]json.RawMessage)
		}

		reasoning["effort"], _ = json.Marshal(worker.ReasoningEffort)
	}

	body["reasoning"], _ = json.Marshal(reasoning)
	return nil
}

type streamWriter struct{ http.ResponseWriter }

func (stream streamWriter) Write(data []byte) (int, error) {
	written, err := stream.ResponseWriter.Write(data)
	if err == nil {
		err = http.NewResponseController(stream.ResponseWriter).Flush()
	}

	return written, err
}

func writeError(out http.ResponseWriter, status int, message string) {
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
		"message": message,
		"type":    "gateway_error",
	}})
}
