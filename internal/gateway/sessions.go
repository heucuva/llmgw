package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/units"
)

const sessionFormat = 1

type SessionPolicy struct {
	Control               *ControlPolicy       `json:"control,omitempty"`
	Daily                 *DailyPolicy         `json:"daily,omitempty"`
	Media                 *MediaPolicy         `json:"media,omitempty"`
	Coding                *CodingPolicy        `json:"coding,omitempty"`
	Skills                *SkillPolicy         `json:"skills,omitempty"`
	Incognito             *IncognitoPolicy     `json:"incognito,omitempty"`
	LiveReplayBytes       units.ByteSize       `json:"live_replay_bytes,omitempty"`
	ToolHistoryBytes      units.ByteSize       `json:"tool_history_bytes,omitempty"`
	AllowThreadLinks      bool                 `json:"allow_thread_links,omitempty"`
	Flows                 *HostedFlowPolicy    `json:"flows,omitempty"`
	Work                  *WorkPolicy          `json:"work,omitempty"`
	WebChat               *WebChatPolicy       `json:"webchat,omitempty"`
	MaxControlConnections int                  `json:"max_control_connections,omitempty"`
	Memory                *MemoryPolicy        `json:"memory,omitempty"`
	Reminders             *ReminderPolicy      `json:"reminders,omitempty"`
	Attachments           *AttachmentPolicy    `json:"attachments,omitempty"`
	MaxChildren           int                  `json:"max_children,omitempty"`
	MaxDetached           int                  `json:"max_detached,omitempty"`
	DetachedQueue         *DetachedQueuePolicy `json:"detached_queue,omitempty"`
	IdleTTL               units.Duration       `json:"idle_ttl"`
	QuotaBytes            units.ByteSize       `json:"quota_bytes"`
	Sharing               *SnapshotPolicy      `json:"sharing,omitempty"`
}

type sessionIndex struct {
	Vectors     map[string]memoryVector      `json:"memory_vectors,omitempty"`
	Devices     map[string]*pairedDevice     `json:"devices,omitempty"`
	Media       map[string]*storedMedia      `json:"media,omitempty"`
	Reports     map[string]*storedReport     `json:"reports,omitempty"`
	Coding      map[string]*codingSession    `json:"coding,omitempty"`
	Skills      map[string]*learnedSkill     `json:"skills,omitempty"`
	SkillRules  map[string]skillRule         `json:"skill_rules,omitempty"`
	Flows       map[string]*hostedRun        `json:"hosted_runs,omitempty"`
	Trees       map[string]*managedTree      `json:"managed_trees,omitempty"`
	Links       map[string]identityLink      `json:"identity_links,omitempty"`
	Decisions   map[string][]decisionReceipt `json:"decisions,omitempty"`
	Work        workBoard                    `json:"work,omitempty"`
	Version     int                          `json:"version"`
	Sessions    map[string]*storedSession    `json:"sessions"`
	Notes       map[string]storedNote        `json:"notes,omitempty"`
	Paused      map[string]string            `json:"memory_paused,omitempty"`
	Private     map[string]knowledgeLibrary  `json:"private_knowledge,omitempty"`
	Groups      map[string]knowledgeLibrary  `json:"shared_knowledge,omitempty"`
	Reminders   map[string]storedReminder    `json:"reminders,omitempty"`
	Attachments map[string]storedAttachment  `json:"attachments,omitempty"`
}

type storedSession struct {
	Thread       *sessionThread            `json:"thread,omitempty"`
	ToolHistory  map[string][]planTurn     `json:"tool_history,omitempty"`
	Followups    []sessionFollowup         `json:"followups,omitempty"`
	ForkRequest  string                    `json:"fork_request,omitempty"`
	ContextStart int                       `json:"context_start,omitempty"`
	Recalls      map[string][]memoryReason `json:"recalls,omitempty"`
	NoteDigests  map[string]string         `json:"note_digests,omitempty"`
	Receipt      *sessionReceipt           `json:"receipt,omitempty"`
	Pending      *pendingTurn              `json:"pending,omitempty"`
	ResponseID   string                    `json:"response_id,omitempty"`
	Draft        *sessionDraft             `json:"draft,omitempty"`
	Owner        string                    `json:"owner"`
	Username     string                    `json:"username"`
	Conversation conversation              `json:"conversation"`
}

type conversation struct {
	contextStart  int
	Parent        string        `json:"parent,omitempty"`
	Project       string        `json:"project,omitempty"`
	Agent         string        `json:"agent,omitempty"`
	AgentRevision string        `json:"agent_revision,omitempty"`
	ID            string        `json:"id"`
	Title         string        `json:"title"`
	Revision      string        `json:"revision"`
	Created       time.Time     `json:"created_at"`
	Updated       time.Time     `json:"updated_at"`
	Expires       time.Time     `json:"expires_at"`
	Pinned        bool          `json:"pinned"`
	Archived      bool          `json:"archived"`
	Turns         []sessionTurn `json:"turns,omitempty"`
}

type sessionTurn struct {
	InputTokens  int    `json:"input_tokens,omitempty"`
	OutputTokens int    `json:"output_tokens,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
	ID           string `json:"id"`
	User         string `json:"user"`
	Assistant    string `json:"assistant"`
}

func (policy SessionPolicy) validate() error {
	if p := policy.Skills; p != nil {
		if err := p.validate(policy.QuotaBytes); err != nil {
			return err
		}
	}

	if policy.ToolHistoryBytes < 0 || policy.ToolHistoryBytes > policy.QuotaBytes {
		return errors.New("sessions.tool_history_bytes must be nonnegative and within the assistant quota")
	}

	if policy.LiveReplayBytes < 0 || policy.LiveReplayBytes > maxRequestSize ||
		policy.LiveReplayBytes > 0 && (policy.MaxDetached == 0 || policy.MaxControlConnections == 0) {
		return errors.New("sessions.live_replay_bytes requires positive max_detached and max_control_connections and cannot exceed 16 MiB")
	}

	if policy.MaxControlConnections < 0 {
		return errors.New("sessions.max_control_connections must be nonnegative")
	}

	if memory := policy.Memory; memory != nil {
		if memory.MaxNotes < 1 || memory.MaxBytes < 1 || memory.MaxBytes > policy.QuotaBytes {
			return errors.New("sessions.memory requires positive max_notes and max_bytes within the assistant quota")
		}

		if recall := memory.Recall; recall != nil && (recall.MaxResults < 1 || recall.MaxResults > memory.MaxNotes ||
			recall.MaxBytes < 1 || recall.MaxBytes > memory.MaxBytes || recall.IndexBytes < 0 ||
			recall.IndexBytes > policy.QuotaBytes || recall.IndexBytes > 0 && recall.EmbeddingSpace == "") {
			return errors.New("sessions.memory.recall requires positive max_results and max_bytes within the note limits")
		}

		if evidence := memory.Evidence; evidence != nil && (evidence.MaxRevisions < 1 ||
			evidence.MaxBytes < 1 || evidence.MaxBytes > policy.QuotaBytes) {
			return errors.New("sessions.memory.evidence requires positive max_revisions and max_bytes within the assistant quota")
		}

		if err := memory.Validate(policy.QuotaBytes); err != nil {
			return err
		}
	}

	if reminders := policy.Reminders; reminders != nil && (reminders.MaxReminders < 1 || reminders.MaxBytes < 1 || reminders.MaxBytes > policy.QuotaBytes) {
		return errors.New("sessions.reminders requires positive max_reminders and max_bytes within the assistant quota")
	}

	if reminders := policy.Reminders; reminders != nil && reminders.MinInterval != 0 && reminders.MinInterval < minReminderInterval {
		return errors.New("sessions.reminders.min_interval must be at least one minute when enabled")
	}

	if files := policy.Attachments; files != nil && (files.MaxFiles < 1 || files.MaxFileBytes < 1 || files.MaxFileBytes > files.MaxBytes || files.MaxBytes > policy.QuotaBytes) {
		return errors.New("sessions.attachments requires positive max_files and max_file_bytes <= max_bytes within the assistant quota")
	}

	if policy.MaxChildren < 0 || policy.MaxChildren > 0 && policy.MaxDetached == 0 {
		return errors.New("sessions.max_children must be nonnegative and requires positive max_detached when enabled")
	}

	const minimumSnapshot = 128
	if policy.MaxDetached < 0 {
		return errors.New("sessions.max_detached must be nonnegative")
	}

	if queue := policy.DetachedQueue; queue != nil && (policy.MaxDetached == 0 ||
		queue.MaxWaiting < 1 || queue.MaxPerOwner < 1 || queue.MaxPerOwner > queue.MaxWaiting ||
		queue.MaxFollowups < 0 || queue.MaxFollowups > queue.MaxPerOwner) {
		return errors.New("sessions.detached_queue requires positive max_detached and max_per_owner, with 0 <= max_followups <= max_per_owner <= max_waiting")
	}

	if policy.IdleTTL <= 0 || policy.QuotaBytes < minimumSnapshot || policy.QuotaBytes >= math.MaxInt {
		return errors.New("sessions requires positive idle_ttl and quota_bytes of at least 128 bytes within the address space")
	}

	return nil
}

func (policy SessionPolicy) Initialize(store *apikey.AssistantStore) error {
	data, err := json.Marshal(sessionIndex{Version: sessionFormat, Sessions: make(map[string]*storedSession)})
	if err != nil {
		return err
	}

	return store.CreateState(int64(policy.QuotaBytes), data)
}

func (policy SessionPolicy) decode(data []byte, now time.Time) (sessionIndex, bool, error) {
	var index sessionIndex
	if codec.Decode(data, &index) != nil || index.Version != sessionFormat || index.Sessions == nil {
		return sessionIndex{}, false, errors.New("invalid or unsupported assistant state version")
	}

	if index.Devices == nil {
		index.Devices = make(map[string]*pairedDevice)
	}
	for id, d := range index.Devices {
		if d == nil || d.ID != id || d.Owner == "" || !apikey.ValidName(d.Key.ID) || !apikey.ValidName(d.Key.Username) || len(d.Receipts) > controlHistory {
			return sessionIndex{}, false, errors.New("invalid paired device")
		}
	}

	if !index.validFlows() {
		return sessionIndex{}, false, errors.New("invalid hosted workflow state")
	}

	if !index.validTrees() {
		return sessionIndex{}, false, errors.New("invalid managed worktree")
	}

	if !index.validIdentity() {
		return sessionIndex{}, false, errors.New("invalid assistant identity state")
	}

	if index.Notes == nil {
		index.Notes = make(map[string]storedNote)
	}
	if index.Vectors == nil {
		index.Vectors = make(map[string]memoryVector)
	}

	if index.Reports == nil {
		index.Reports = make(map[string]*storedReport)
	}

	for id, note := range index.Notes {
		if !note.valid(id) {
			return sessionIndex{}, false, errors.New("invalid assistant memory note")
		}
	}

	if !index.validMemory() {
		return sessionIndex{}, false, errors.New("invalid assistant memory or knowledge state")
	}

	if index.Work == nil {
		index.Work = make(workBoard)
	}

	if !index.Work.valid() {
		return sessionIndex{}, false, errors.New("invalid assistant work board")
	}

	if index.Reminders == nil {
		index.Reminders = make(map[string]storedReminder)
	}

	for id, item := range index.Reminders {
		if !item.valid(id) {
			return sessionIndex{}, false, errors.New("invalid assistant reminder")
		}
	}

	if index.Attachments == nil {
		index.Attachments = make(map[string]storedAttachment)
	}

	if err := index.initCoding(); err != nil {
		return sessionIndex{}, false, err
	}

	if err := index.initSkills(); err != nil {
		return sessionIndex{}, false, err
	}

	if !index.validAttachments() {
		return sessionIndex{}, false, errors.New("invalid assistant attachment")
	}

	changed := false
	for _, run := range index.Flows {
		if run.Gate != nil && !now.Before(run.Gate.Expires) {
			run.clearGate()
			run.touch(flowExpired)
			changed = true
		}
	}

	threads := make(map[[3]string]bool)
	for id, session := range index.Sessions {
		if session == nil || !apikey.ValidName(session.Owner) || !apikey.ValidName(session.Username) {
			return sessionIndex{}, false, errors.New("invalid assistant session owner")
		}

		chat := &session.Conversation
		if session.ContextStart < 0 || session.ContextStart > len(chat.Turns) || chat.Parent != "" && session.ContextStart != 0 {
			return sessionIndex{}, false, errors.New("invalid session context boundary")
		}

		chat.contextStart = session.ContextStart
		if chat.Project != "" && (chat.Agent == "" || !routeName.MatchString(chat.Project)) {
			return sessionIndex{}, false, errors.New("invalid assistant session project binding")
		}

		if chat.Agent != "" || chat.AgentRevision != "" {
			if !routeName.MatchString(chat.Agent) || !apikey.ValidName(chat.AgentRevision) {
				return sessionIndex{}, false, errors.New("invalid assistant session agent binding")
			}
		}

		if previous := session.ResponseID; previous != "" && (!strings.HasPrefix(previous, sessionResponsePrefix) || !apikey.ValidName(previous) || len(chat.Turns) == 0) {
			return sessionIndex{}, false, errors.New("invalid session response ID")
		}

		if draft := session.Draft; draft != nil && (!apikey.ValidName(draft.Revision) || strings.TrimSpace(draft.User) == "") {
			return sessionIndex{}, false, errors.New("invalid assistant session draft")
		}

		if chat.ID != id || !apikey.ValidName(id) || !apikey.ValidName(chat.Revision) || chat.Created.IsZero() ||
			chat.Updated.Before(chat.Created) || !chat.Expires.After(chat.Updated) {
			return sessionIndex{}, false, errors.New("invalid assistant session metadata")
		}

		seen := make(map[string]bool)
		cursors := make(map[string]bool)
		for _, turn := range chat.Turns {
			if turn.Cursor != "" && (!apikey.ValidName(turn.Cursor) || cursors[turn.Cursor]) {
				return sessionIndex{}, false, errors.New("invalid assistant turn cursor")
			}

			cursors[turn.Cursor] = true
			if !apikey.ValidName(turn.ID) || seen[turn.ID] || strings.TrimSpace(turn.User) == "" || strings.TrimSpace(turn.Assistant) == "" {
				return sessionIndex{}, false, errors.New("invalid assistant session turn")
			}

			seen[turn.ID] = true
		}

		for turn, fingerprint := range session.NoteDigests {
			digest, err := hex.DecodeString(fingerprint)
			if chat.Parent != "" || !seen[turn] || err != nil || len(digest) != sha256.Size {
				return sessionIndex{}, false, errors.New("invalid session note selection fingerprint")
			}
		}

		for turn, reasons := range session.Recalls {
			if session.NoteDigests[turn] == "" || !validReasons(reasons) {
				return sessionIndex{}, false, errors.New("invalid session recall receipt")
			}
		}

		if receipt := session.Receipt; receipt != nil && !receipt.valid(seen) {
			return sessionIndex{}, false, errors.New("invalid detached session receipt")
		}

		if !session.validThread(threads) || !session.validTools(seen) || !session.validFollowups(seen) {
			return sessionIndex{}, false, errors.New("invalid private conversation state")
		}

		if !session.validPending(seen) {
			return sessionIndex{}, false, errors.New("invalid pending session turn")
		}

		if expires := chat.Updated.Add(time.Duration(policy.IdleTTL)); expires.Before(chat.Expires) {
			chat.Expires = expires
			changed = true
		}

	}

	for _, session := range index.Sessions {
		chat := &session.Conversation
		if chat.Parent == "" {
			continue
		}

		parent := index.Sessions[chat.Parent]
		if parent == nil || parent.Owner != session.Owner || parent.Username != session.Username || parent.Conversation.Parent != "" ||
			chat.Agent == "" || chat.Project != "" || session.Receipt == nil || session.Draft != nil || session.ResponseID != "" ||
			len(chat.Turns) > 1 || len(chat.Turns) == 1 && session.Receipt.State != taskCompleted {
			return sessionIndex{}, false, errors.New("invalid child session")
		}

		if expiry := parent.Conversation.Expires; expiry.Before(chat.Expires) {
			chat.Expires = expiry
			changed = true
		}
	}

	for id, session := range index.Sessions {
		if !session.Conversation.Expires.After(now) {
			delete(index.Sessions, id)
			changed = true
		}
	}

	for id, job := range index.Reports {
		if job == nil || id == "" || job.ID != id || job.Owner == "" || job.Request == "" || job.Digest == "" || job.Expires.IsZero() {
			return sessionIndex{}, false, errors.New("invalid research job")
		}

		if job.State != reportRunning && !job.Expires.After(now) {
			delete(index.Reports, id)
			changed = true
		}
	}

	pruned, err := index.initMedia(now)
	if err != nil {
		return sessionIndex{}, false, err
	}
	changed = changed || pruned

	return index, changed, nil
}

func (policy SessionPolicy) access(store *apikey.AssistantStore, visit func(sessionIndex, time.Time) (bool, error)) error {
	return store.State(int64(policy.QuotaBytes), true, func(data []byte) ([]byte, error) {
		now := time.Now().UTC()
		index, expired, err := policy.decode(data, now)
		if err != nil {
			return nil, err
		}

		changed, err := visit(index, now)
		if err != nil {
			return nil, err
		}

		pruned := index.pruneVectors(policy)
		if !changed && !expired && !pruned {
			return nil, nil
		}

		encoded, err := json.Marshal(index)
		if err == nil && len(index.Vectors) != 0 && int64(len(encoded)) > int64(policy.QuotaBytes) {
			clear(index.Vectors)
			return json.Marshal(index)
		}

		return encoded, err
	})
}

func (policy SessionPolicy) Check(store *apikey.AssistantStore) error {
	return policy.access(store, func(sessionIndex, time.Time) (bool, error) { return false, nil })
}

func (policy SessionPolicy) Backup(store *apikey.AssistantStore, destination string) error {
	if err := policy.Check(store); err != nil {
		return err
	}

	return store.Backup(int64(policy.QuotaBytes), destination, func(data []byte) error {
		_, expired, err := policy.decode(data, time.Now())
		if expired {
			return errors.New("session expired during backup; retry")
		}

		return err
	})
}

func (policy SessionPolicy) Restore(store *apikey.AssistantStore, source, revision, rollback string) (string, bool, int, error) {
	result, err := policy.RestoreState(store, source, revision, rollback)
	return result.Revision, result.Replacing, result.Sessions, err
}
