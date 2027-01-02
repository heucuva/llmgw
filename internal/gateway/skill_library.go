package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/checkedfile"
	"github.com/heucuva/llmgw/internal/units"
)

type SkillPolicy struct {
	Roots        []SkillRoot    `json:"roots,omitempty"`
	MaxSkills    int            `json:"max_skills"`
	MaxVersions  int            `json:"max_versions"`
	MaxBytes     units.ByteSize `json:"max_bytes"`
	ContextBytes units.ByteSize `json:"context_bytes"`
}

type SkillRoot struct {
	Source    string              `json:"source"`
	Directory string              `json:"directory"`
	Users     []string            `json:"users"`
	Agents    []string            `json:"agents,omitempty"`
	Project   string              `json:"project,omitempty"`
	Pins      map[string]SkillPin `json:"pins"`
}

type SkillPin struct {
	SHA256       string            `json:"sha256"`
	Resources    map[string]string `json:"resources,omitempty"`
	Platforms    []string          `json:"platforms,omitempty"`
	Dependencies map[string]string `json:"dependencies,omitempty"`
	Override     bool              `json:"override,omitempty"`
}

var skillSources = []string{"bundled", "managed", "personal", "workspace"}

func (p SkillPolicy) validate(quota units.ByteSize) error {
	if p.MaxSkills < 1 || p.MaxVersions < 2 || p.MaxBytes < 1 || p.ContextBytes < 1 || p.ContextBytes > p.MaxBytes || p.MaxBytes > quota {
		return errors.New("skills require positive count and byte limits within assistant storage and at least two versions")
	}
	for _, root := range p.Roots {
		if !slices.Contains(skillSources, root.Source) || ValidateLocalPath(root.Directory) != nil || len(root.Users) == 0 ||
			root.Source == "personal" && len(root.Users) != 1 || root.Source == "workspace" && (root.Project == "" || len(root.Agents) == 0) {
			return errors.New("invalid skill root, user, agent or project boundary")
		}
		for name, pin := range root.Pins {
			if !skillName.MatchString(name) || !runtimeDigest.MatchString(pin.SHA256) {
				return errors.New("invalid skill pin")
			}
			for file, digest := range pin.Resources {
				if !checkedfile.Valid(file) || file == skillFilename || !runtimeDigest.MatchString(digest) {
					return errors.New("invalid skill resource")
				}
			}
			for path, digest := range pin.Dependencies {
				if validatePinnedFile(path, digest) != nil {
					return errors.New("invalid skill dependency")
				}
			}
		}
	}
	return nil
}

type skillReference struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}
type skillVersion struct {
	Revision string    `json:"revision"`
	Text     string    `json:"text"`
	Source   string    `json:"source"`
	Created  time.Time `json:"created"`
}
type learnedSkill struct {
	Owner    string            `json:"owner"`
	User     string            `json:"user"`
	Name     string            `json:"name"`
	Draft    *skillVersion     `json:"draft,omitempty"`
	Versions []skillVersion    `json:"versions,omitempty"`
	Readers  map[string]string `json:"readers,omitempty"`
}
type skillRule struct {
	Policy        string         `json:"policy"`
	Owner         string         `json:"owner"`
	User          string         `json:"user"`
	Agent         string         `json:"agent"`
	AgentRevision string         `json:"agent_revision"`
	Project       string         `json:"project"`
	Trigger       string         `json:"trigger"`
	Skill         skillReference `json:"skill"`
}
type skillView struct {
	skillReference
	Name      string            `json:"name"`
	Source    string            `json:"source"`
	Reason    string            `json:"skipped,omitempty"`
	Text      string            `json:"text,omitempty"`
	Resources map[string]string `json:"resources,omitempty"`
}

func (index *sessionIndex) initSkills() error {
	if index.Skills == nil {
		index.Skills = make(map[string]*learnedSkill)
	}
	if index.SkillRules == nil {
		index.SkillRules = make(map[string]skillRule)
	}
	for id, s := range index.Skills {
		if s == nil || id == "" || s.Owner == "" || s.User == "" || !skillName.MatchString(s.Name) || s.Draft == nil && len(s.Versions) == 0 {
			return errors.New("invalid private skill")
		}
		for _, v := range s.Versions {
			if v.Revision == "" || v.Text == "" {
				return errors.New("invalid skill version")
			}
		}
	}
	for _, r := range index.SkillRules {
		if r.Owner == "" || r.Agent == "" || r.Trigger == "" || r.Skill.Revision == "" {
			return errors.New("invalid skill activation")
		}
	}
	return nil
}

func (root SkillRoot) inspect(name string, limit int64) skillView {
	v := skillView{Name: name, Source: root.Source, skillReference: skillReference{ID: root.Source + ":" + name}}
	pin, ok := root.Pins[name]
	if !ok {
		v.Reason = "unreviewed"
		return v
	}
	if len(pin.Platforms) > 0 && !slices.Contains(pin.Platforms, runtime.GOOS) {
		v.Reason = "unsupported platform"
		return v
	}
	for path, digest := range pin.Dependencies {
		if _, err := readPinnedFile(path, digest, limit); err != nil {
			v.Reason = "missing or changed dependency"
			return v
		}
	}
	base := filepath.Join(root.Directory, name)
	if _, err := runtimePath(base, true); err != nil {
		v.Reason = "missing or linked directory"
		return v
	}
	path := filepath.Join(base, skillFilename)
	data, err := readPinnedFile(path, pin.SHA256, limit)
	if err != nil {
		v.Reason = "missing, oversized or changed SKILL.md"
		return v
	}
	report, err := inspectSkillBytes(path, pin.SHA256, data)
	if err != nil || len(report.Unsupported) > 0 || len(report.Unchecked) > 0 {
		v.Reason = "unsupported metadata, requirements or malformed skill"
		return v
	}
	limit -= int64(len(data))
	resources := make(map[string]string)
	for file, digest := range pin.Resources {
		path := filepath.Join(base, filepath.FromSlash(file))
		if _, err := runtimePath(path, false); err != nil {
			v.Reason = "missing or linked resource"
			return v
		}
		value, err := readPinnedFile(path, digest, limit)
		if err != nil || !utf8.Valid(value) || strings.ContainsRune(string(value), 0) {
			v.Reason = "invalid or changed resource"
			return v
		}
		limit -= int64(len(value))
		resources[file] = string(value)
	}
	v.Revision = workDigest([]any{root.Source, root.Project, root.Directory, root.Users, root.Agents, name, pin})
	v.Text, v.Resources = string(data), resources
	return v
}

func (index sessionIndex) skillViews(policy SkillPolicy, owner, user, agent, project string) ([]skillView, error) {
	var views []skillView
	active := make(map[string]int)
	for _, source := range skillSources {
		for _, root := range policy.Roots {
			if root.Source != source || !slices.Contains(root.Users, user) || len(root.Agents) > 0 && !slices.Contains(root.Agents, agent) ||
				root.Project != "" && project != root.Project {
				continue
			}
			names := make(map[string]bool)
			for name := range root.Pins {
				names[name] = true
			}
			if _, err := runtimePath(root.Directory, true); err != nil {
				return nil, errWorkspace
			}
			dir, err := os.Open(root.Directory)
			if err != nil {
				return nil, errWorkspace
			}
			items, err := dir.ReadDir(policy.MaxSkills + 1)
			dir.Close()
			if len(items) > policy.MaxSkills {
				return nil, errWorkspaceBudget
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, errWorkspace
			}
			for _, item := range items {
				if item.IsDir() && skillName.MatchString(item.Name()) {
					names[item.Name()] = true
				}
			}
			for _, name := range slices.Sorted(maps.Keys(names)) {
				v := root.inspect(name, int64(policy.MaxBytes))
				if prior, ok := active[name]; ok && v.Reason == "" {
					if !root.Pins[name].Override || views[prior].Source == v.Source {
						v.Reason = "shadowing denied"
					} else {
						views[prior].Reason = "superseded"
					}
				}
				if v.Reason == "" {
					active[name] = len(views)
				}
				views = append(views, v)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(index.Skills)) {
		s := index.Skills[id]
		private := s.Owner == owner && s.User == user
		if !private && s.Readers[user] != owner {
			continue
		}
		if len(s.Versions) > 0 {
			v := s.Versions[len(s.Versions)-1]
			source := "shared"
			if private {
				source = "learned"
			}
			views = append(views, skillView{skillReference: skillReference{id, v.Revision}, Name: s.Name, Source: source, Text: v.Text})
		}
		if private && s.Draft != nil {
			views = append(views, skillView{skillReference: skillReference{id, s.Draft.Revision}, Name: s.Name, Source: "draft", Reason: "review required"})
		}
	}
	return views, nil
}

func (handler *Handler) skillBinding(user string) string {
	access := handler.config.ListenerAccess
	return workDigest([]any{access.effectiveScopes(user), access.profile(user), handler.config.Sessions.Skills})
}

func (index sessionIndex) skillContext(p SkillPolicy, owner, user, binding string, chat conversation, prompt string, requested []skillReference) (string, error) {
	refs := slices.Clone(requested)
	for _, key := range slices.Sorted(maps.Keys(index.SkillRules)) {
		rule := index.SkillRules[key]
		if rule.Policy == binding && rule.Owner == owner && rule.User == user && rule.Agent == chat.Agent && rule.Project == chat.Project && rule.AgentRevision == chat.AgentRevision &&
			strings.Contains(prompt, rule.Trigger) && !slices.Contains(refs, rule.Skill) {
			refs = append(refs, rule.Skill)
		}
	}
	if len(refs) == 0 {
		return "", nil
	}
	if len(refs) > p.MaxSkills {
		return "", errWorkspaceBudget
	}
	views, err := index.skillViews(p, owner, user, chat.Agent, chat.Project)
	if err != nil {
		return "", err
	}
	var selected []skillView
	for i, ref := range refs {
		at := slices.IndexFunc(views, func(v skillView) bool { return v.skillReference == ref && v.Reason == "" })
		if at < 0 || slices.Contains(refs[:i], ref) {
			return "", errWorkspaceChanged
		}
		selected = append(selected, views[at])
	}
	data := planJSON(selected)
	if int64(len(data)) > int64(p.ContextBytes) {
		return "", errWorkspaceBudget
	}
	return string(data), nil
}

type skillRequest struct {
	skillReference
	Name         string   `json:"name,omitempty"`
	Text         string   `json:"text,omitempty"`
	Session      string   `json:"session,omitempty"`
	Turn         string   `json:"turn,omitempty"`
	Turns        []string `json:"turns,omitempty"`
	Recipient    string   `json:"recipient,omitempty"`
	Trigger      string   `json:"trigger,omitempty"`
	AllowRouting bool     `json:"allow_routing,omitempty"`
}

func (index sessionIndex) skillDestination(owner, user string, in skillRequest, limit int) error {
	if in.ID != "" {
		s := index.Skills[in.ID]
		if s == nil || s.Owner != owner || s.User != user {
			return errSessionMissing
		}

		if in.Name != "" && in.Name != s.Name {
			return errWorkInput
		}

		if s.Draft != nil {
			if in.Revision != s.Draft.Revision {
				return errSessionChanged
			}
		} else if in.Revision != s.Versions[len(s.Versions)-1].Revision {
			return errSessionChanged
		}

		return nil
	}

	if !skillName.MatchString(in.Name) || utf8.RuneCountInString(in.Name) > skillNameLimit || in.Revision != "" {
		return errWorkInput
	}

	for _, item := range index.Skills {
		if item.Owner == owner {
			limit--
			if limit <= 0 {
				return errWorkspaceBudget
			}
		}
	}

	return nil
}

type skillLesson struct {
	prompt string
	text   string
	source string
}

func (in skillRequest) lesson(chat conversation, limit int64) (skillLesson, error) {
	ids := in.Turns
	if in.Turn != "" {
		if ids != nil {
			return skillLesson{}, errWorkInput
		}

		ids = []string{in.Turn}
	}

	if len(ids) == 0 || in.Session == "" {
		return skillLesson{}, errWorkInput
	}

	positions := make(map[string]int)
	for i, id := range ids {
		if _, seen := positions[id]; seen || id == "" {
			return skillLesson{}, errWorkInput
		}

		positions[id] = i
	}

	// Project only committed text and preserve the caller's order, not transcript order.
	pairs := make([][2]string, len(ids))
	answers := make([]string, len(ids))
	for _, turn := range chat.Turns {
		i, selected := positions[turn.ID]
		if !selected {
			continue
		}

		if memorySecret(turn.User) || memorySecret(turn.Assistant) {
			return skillLesson{}, errWorkInput
		}

		pairs[i] = [2]string{turn.User, turn.Assistant}
		answers[i] = turn.Assistant
		delete(positions, turn.ID)
	}

	if len(positions) != 0 {
		return skillLesson{}, errSessionMissing
	}

	prompt := planJSON(pairs)
	if int64(len(prompt)) > limit {
		return skillLesson{}, errWorkspaceBudget
	}

	digest := workDigest([]any{chat.ID, chat.Agent, chat.AgentRevision, chat.Project, ids, pairs})
	return skillLesson{
		prompt: string(prompt),
		text:   strings.Join(answers, "\n\n"),
		source: chat.ID + ":" + strings.Join(ids, ",") + ":" + digest,
	}, nil
}

func skillError(out http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errWorkInput):
		writeError(out, 400, "invalid skill request")
	case errors.Is(err, errWorkDenied):
		writeError(out, 403, "skill access denied")
	default:
		sessionError(out, err)
	}
}

func (handler *Handler) serveSkills(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}
	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var in skillRequest
	if !readNativeSession(out, req, &in, int64(handler.Runtime().RequestBytes)) {
		return
	}
	action := req.PathValue("action")
	if req.URL.Path == "/v1/skills/generate" {
		action = "generate"
	}
	can := func(scope string) bool { return handler.router.permissions.allows(entry.Username, scope) }
	policy := *handler.config.Sessions.Skills
	session := func(index sessionIndex, owner string) (conversation, error) {
		if in.Session == "" {
			return conversation{}, nil
		}

		s := index.Sessions[in.Session]
		if !can(scopeSessionRead) || s == nil || s.Owner != owner || s.Username != entry.Username {
			return conversation{}, errSessionMissing
		}

		return s.Conversation, handler.router.checkAgent(s.Conversation, entry.Username)
	}

	var result any
	var reviewed string
	if action == "generate" {
		if !can(scopeChat) || !can(scopeSkillWrite) || !can(scopeSessionRead) {
			writeError(out, 403, "skill generation not permitted")
			return
		}
		if !in.AllowRouting || in.Text != "" {
			writeError(out, 400, "explicit skill generation consent required")
			return
		}

		var prompt string
		model := ModelID
		err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
			if err := index.skillDestination(owner, entry.Username, in, policy.MaxSkills); err != nil {
				return false, err
			}

			chat, err := session(index, owner)
			if err != nil {
				return false, err
			}

			lesson, err := in.lesson(chat, int64(policy.MaxBytes))
			if err != nil {
				return false, err
			}

			if chat.Agent != "" {
				model = agentPrefix + chat.Agent
			}

			prompt, reviewed = lesson.prompt, lesson.source
			return false, nil
		})
		if err != nil {
			skillError(out, err)
			return
		}

		data, status := handler.router.sessionGeneration(req.Context(), ChatAPI, model, map[string]json.RawMessage{
			"messages": planJSON([]planTurn{textTurn("system", "Draft reusable skill instructions from the quoted conversation. No commands, secrets, or private details."), textTurn("user", prompt)}),
		})
		defer clear(data)
		generated, status := sessionChatAnswer(data, status)
		if status != 200 {
			writeError(out, status, "draft generation failed")
			return
		}
		in.Text = generated
	}
	var recipient string
	visit := func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		chat, err := session(index, owner)
		if err != nil {
			return false, err
		}

		s := index.Skills[in.ID]
		owned := s != nil && s.Owner == owner && s.User == entry.Username
		switch action {
		case "list", "preview", "auto":
			views, err := index.skillViews(policy, owner, entry.Username, chat.Agent, chat.Project)
			if err != nil {
				return false, err
			}
			if action == "list" {
				for i := range views {
					views[i].Text, views[i].Resources = "", nil
				}
				var rules []skillRule
				for _, r := range index.SkillRules {
					if r.Owner == owner && r.User == entry.Username {
						r.Owner = ""
						rules = append(rules, r)
					}
				}
				result = map[string]any{"skills": views, "automatic": rules}
				return false, nil
			}
			for _, v := range views {
				if v.skillReference != in.skillReference || v.Reason != "" {
					continue
				}
				if action == "preview" {
					result = v
					return false, nil
				}
				if !can(scopeSkillUse) || !in.AllowRouting || chat.Agent == "" || strings.TrimSpace(in.Trigger) == "" || len(in.Trigger) > 256 {
					return false, errWorkDenied
				}
				key := workDigest([]string{owner, chat.Agent, chat.Project, in.ID})
				index.SkillRules[key] = skillRule{Owner: owner, User: entry.Username, Agent: chat.Agent, AgentRevision: chat.AgentRevision,
					Project: chat.Project, Trigger: in.Trigger, Skill: in.skillReference, Policy: handler.skillBinding(entry.Username)}
				result = in.skillReference
				return true, nil
			}
			return false, errSessionMissing
		case "off":
			key := workDigest([]string{owner, chat.Agent, chat.Project, in.ID})
			delete(index.SkillRules, key)
			result = struct{}{}
			return true, nil
		case "history":
			if !owned {
				return false, errSessionMissing
			}
			result = map[string]any{"versions": s.Versions, "draft": s.Draft, "readers": slices.Sorted(maps.Keys(s.Readers))}
			return false, nil
		}
		if !can(scopeSkillWrite) {
			return false, errWorkDenied
		}
		if action == "draft" || action == "generate" {
			if err := index.skillDestination(owner, entry.Username, in, policy.MaxSkills); err != nil {
				return false, err
			}

			source := "manual"
			if in.Session != "" {
				lesson, err := in.lesson(chat, int64(policy.MaxBytes))
				if reviewed != "" && reviewed != lesson.source {
					return false, errSessionChanged
				}

				if err != nil {
					return false, err
				}

				if in.Text == "" {
					in.Text = lesson.text
				}

				source = action + ":" + lesson.source
			} else if in.Turn != "" || in.Turns != nil {
				return false, errWorkInput
			} else if s != nil && s.Draft != nil {
				source = s.Draft.Source
			}

			if strings.TrimSpace(in.Text) == "" || int64(len(in.Text)) > int64(policy.MaxBytes) || memorySecret(in.Text) {
				return false, errWorkInput
			}

			if s == nil {
				in.ID = rand.Text()
				s = &learnedSkill{Owner: owner, User: entry.Username, Name: in.Name}
				index.Skills[in.ID] = s
			}

			s.Draft = &skillVersion{rand.Text(), in.Text, source, now}
			result = map[string]any{"id": in.ID, "draft": s.Draft}
			return true, nil
		}
		if !owned {
			return false, errSessionMissing
		}
		if action == "publish" || action == "discard" {
			if s.Draft == nil || s.Draft.Revision != in.Revision {
				return false, errSessionChanged
			}
			if action == "publish" {
				s.Versions = append(s.Versions, *s.Draft)
				s.Versions = s.Versions[max(0, len(s.Versions)-policy.MaxVersions):]
				s.Readers = nil
			}
			s.Draft = nil
		} else {
			if len(s.Versions) == 0 || s.Versions[len(s.Versions)-1].Revision != in.Revision {
				return false, errSessionChanged
			}
			switch action {
			case "undo":
				if s.Draft != nil {
					return false, errSessionChanged
				}
				s.Versions = s.Versions[:len(s.Versions)-1]
				s.Readers = nil
				if n := len(s.Versions); n > 0 {
					s.Versions[n-1].Revision = rand.Text()
				}
			case "share":
				if !can(scopeSkillShare) || recipient == "" || !handler.router.permissions.allows(in.Recipient, scopeSkillRead) {
					return false, errWorkDenied
				}
				if s.Readers == nil {
					s.Readers = make(map[string]string)
				}
				s.Readers[in.Recipient] = recipient
			case "revoke":
				delete(s.Readers, in.Recipient)
			default:
				return false, errWorkInput
			}
		}
		if len(s.Versions) == 0 {
			delete(index.Skills, in.ID)
		}
		if action == "publish" || action == "undo" || action == "revoke" {
			for key, rule := range index.SkillRules {
				if rule.Skill.ID == in.ID && (action != "revoke" || rule.User == in.Recipient) {
					delete(index.SkillRules, key)
				}
			}
		}
		result = struct{}{}
		return true, nil
	}
	var err error
	if action == "share" {
		options := handler.router.options
		err = options.Keys.WithSharingOwners(entry, in.Recipient, func(owner, reader string, _ []apikey.Entry) error {
			recipient = reader
			p := handler.config.Sessions
			return p.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) { return visit(index, owner, now, *p) })
		})
	} else {
		err = handler.withSessions(entry, visit)
	}
	if err != nil {
		skillError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(result)
}
