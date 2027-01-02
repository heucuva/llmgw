package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/apikey"
)

type MediaRequest struct {
	ID            string `json:"id,omitempty"`
	Name          string `json:"name,omitempty"`
	Type          string `json:"type,omitempty"`
	Data          []byte `json:"data,omitempty"`
	Pool          string `json:"pool,omitempty"`
	Prompt        string `json:"prompt,omitempty"`
	Persona       string `json:"persona,omitempty"`
	AllowRemote   bool   `json:"allow_remote,omitempty"`
	Activated     bool   `json:"activated,omitempty"`
	Session       string `json:"session,omitempty"`
	Turn          string `json:"turn,omitempty"`
	Revision      string `json:"revision,omitempty"`
	History       bool   `json:"allow_history,omitempty"`
	Agent         string `json:"agent,omitempty"`
	AgentRevision string `json:"agent_revision,omitempty"`
}

func (h *Handler) serveMedia(out http.ResponseWriter, req *http.Request) {
	if !h.beginRequest(out, req) {
		return
	}
	defer h.finishRequest()
	ctx, stop := context.WithCancel(req.Context())
	defer stop()
	done := make(chan struct{})
	h.mu.Lock()
	if h.media.closed || h.drained != nil {
		h.mu.Unlock()
		writeError(out, http.StatusServiceUnavailable, "media service stopping")
		return
	}

	if h.media.live == nil {
		h.media.live = make(map[chan struct{}]context.CancelFunc)
	}

	h.media.live[done] = stop
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.media.live, done)
		close(done)
		h.mu.Unlock()
	}()

	req = req.WithContext(ctx)
	out.Header().Set("Cache-Control", "no-store")
	out.Header().Set("X-Content-Type-Options", "nosniff")
	if req.Context().Value(webChatKey{}) == nil && !h.nativeSession(req) {
		writeError(out, 403, "owner media access required")
		return
	}
	var in MediaRequest
	if !readNativeSession(out, req, &in, int64(h.Runtime().RequestBytes)) {
		return
	}
	defer clear(in.Data)
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	action := req.PathValue("action")
	if action == "queue" || action == "delegate" {
		h.talkHandoff(out, req, entry, action, in)
		return
	}
	p := h.config.Sessions.Media
	until := time.Now().Add(time.Duration(p.Timeout))
	if grant, ok := ctx.Value(webChatKey{}).(webChatGrant); ok && grant.expires.Before(until) {
		until = grant.expires
	}

	if !entry.Expires.IsZero() && entry.Expires.Before(until) {
		until = entry.Expires
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	result, err := h.mediaAction(ctx, out, entry, action, in)
	switch {
	case err == nil:
		if result != nil {
			data, encodeErr := json.Marshal(result)
			defer clear(data)
			if encodeErr != nil || len(data) > int(h.Runtime().ReplyBytes) {
				writeError(out, 413, "media response exceeds reply limit")
				return
			}

			out.Header().Set("Content-Type", "application/json")
			if _, err := out.Write(data); err != nil {
				h.workLog("media client disconnected during delivery")
			}
		}

	case ctx.Err() != nil:
		writeError(out, 504, "media operation interrupted")
	case errors.Is(err, errMediaType):
		writeError(out, 422, err.Error())
	case errors.Is(err, errMediaBusy), errors.Is(err, accounting.ErrBudget):
		writeError(out, 429, err.Error())
	case errors.Is(err, errMediaLimit):
		writeError(out, 413, err.Error())
	case errors.Is(err, errMediaDenied):
		writeError(out, 403, err.Error())
	case errors.Is(err, errMediaTool), errors.Is(err, errLedgerUnavailable):
		writeError(out, 503, err.Error())
	case errors.Is(err, errMediaProvider):
		writeError(out, 502, err.Error())
	default:
		sessionError(out, err)
	}
}

func (h *Handler) stopMedia() {
	h.mu.Lock()
	h.media.closed = true
	live := maps.Clone(h.media.live)
	for _, cancel := range live {
		cancel()
	}
	h.mu.Unlock()

	for done := range live {
		<-done
	}
}

func (h *Handler) mediaAction(ctx context.Context, out http.ResponseWriter, entry apikey.Entry, action string, in MediaRequest) (any, error) {
	p := h.config.Sessions.Media
	can := func(scope string) bool { return h.router.permissions.allows(entry.Username, scope) }
	if action == "capabilities" {
		agents := map[string]string{}
		if can(scopeSessionDelegate) && can(scopeSessionDetach) && can(scopeTalk) && in.Session != "" {
			err := h.withSessionContext(ctx, entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
				session := index.Sessions[in.Session]
				if session == nil || session.Owner != owner || session.Username != entry.Username || !can(scopeSessionRead) {
					return false, errSessionMissing
				}

				for _, name := range h.router.agents[session.Conversation.Agent].Delegates {
					revision := h.router.agents[name].revision()
					if h.router.checkAgent(conversation{Agent: name, AgentRevision: revision}, entry.Username) == nil {
						agents[name] = revision
					}
				}

				return false, nil
			})
			if err != nil {
				return nil, err
			}
		}

		pools := map[string]any{}
		for name, pool := range p.Pools {
			if slices.Contains(pool.Users, entry.Username) {
				pools[name] = map[string]any{"operation": pool.Operation, "remote": pool.remote(), "unit": pool.Unit, "usd_per_unit": pool.USD,
					"personas": slices.Sorted(maps.Keys(pool.Voices))}
			}
		}
		return map[string]any{"pools": pools, "agents": agents, "queue": can(scopeSessionDetach) && can(scopeSessionQueue) && h.config.Sessions.DetachedQueue != nil,
			"max_file_bytes": int(p.MaxFileBytes), "max_seconds": time.Duration(p.MaxDuration).Seconds(),
			"write": can(scopeMediaWrite), "run": can(scopeMediaRun), "talk": can(scopeTalk), "remote": can(scopeMediaRemote)}, nil
	}
	talk := action == "listen" || action == "say" || action == "realtime"
	if talk && (!in.Activated || !can(scopeTalk)) || (action == "upload" || action == "delete" || action == "convert") && !can(scopeMediaWrite) ||
		(action == "run" || action == "convert" || action == "extract") && !can(scopeMediaRun) {
		return nil, errMediaDenied
	}
	if action != "upload" && action != "listen" && action != "realtime" && in.Data != nil || talk && in.ID != "" {
		return nil, errMediaType
	}
	var source *storedMedia
	var value any
	var room bool
	err := h.withSessionContext(ctx, entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		if action == "run" {
			room = index.mediaSpace(p, owner, entry.Username, 1)
		}

		if action == "list" {
			files := []MediaInfo{}
			for _, file := range index.Media {
				if file.owned(owner, entry.Username) {
					files = append(files, file.Info)
				}
			}
			slices.SortFunc(files, func(a, b MediaInfo) int { return b.Created.Compare(a.Created) })
			value = files
			return false, nil
		}
		if in.ID != "" {
			source = index.Media[in.ID]
			if !source.owned(owner, entry.Username) {
				return false, errSessionMissing
			}
		}
		if action == "get" || action == "delete" || action == "extract" || action == "convert" {
			if source == nil {
				return false, errSessionMissing
			}
			if action == "get" {
				value = map[string]any{"file": source.Info, "data": source.Data}
			}
			if action == "delete" {
				delete(index.Media, in.ID)
				value = struct{}{}
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil || value != nil {
		return value, err
	}
	var pool MediaPool
	if action == "run" || talk {
		var ok bool
		pool, ok = p.Pools[in.Pool]
		if !ok || !slices.Contains(pool.Users, entry.Username) || pool.remote() && (!in.AllowRemote || !can(scopeMediaRemote)) {
			return nil, errMediaDenied
		}
		if action == "listen" && pool.Operation != "transcribe" || action == "say" && pool.Operation != "speech" || (action == "realtime") != (pool.Operation == "realtime") {
			return nil, errMediaType
		}
		if action == "listen" || action == "realtime" {
			_, duration, err := waveSamples(in.Data, true)
			if err != nil || duration > time.Duration(p.MaxDuration).Seconds() || len(in.Data) > int(p.MaxFileBytes) {
				return nil, errMediaType
			}
			source = &storedMedia{Info: MediaInfo{Type: mediaWAV, Duration: duration}, Data: in.Data}
		}
		if !pool.accepts(in, source) {
			return nil, errMediaType
		}
		if !talk && pool.binary() && (!can(scopeMediaWrite) || !validAttachmentName(in.Name)) {
			return nil, errMediaDenied
		}

		if !talk && pool.binary() && !room {
			return nil, errMediaLimit
		}

		if h.router.permissions[entry.Username].admit(time.Now()) > 0 {
			return nil, errMediaBusy
		}
	} else if in.Pool != "" || !slices.Contains([]string{"upload", "convert", "extract"}, action) {
		return nil, errMediaType
	}
	endpoint, release, err := h.media.acquire(p, in.Pool)
	if err != nil {
		return nil, err
	}
	var charge *MediaCharge
	defer func() { release(charge) }()
	info := MediaInfo{Name: in.Name, Type: in.Type, Operation: action, Source: in.ID}
	data := in.Data
	switch action {
	case "extract":
		pages, err := p.pages(ctx, source.Info.Type, source.Data)
		if err != nil {
			return nil, err
		}
		if err := h.checkMediaSource(ctx, entry, in.ID); err != nil {
			return nil, err
		}

		var result []any
		for i, text := range pages {
			result = append(result, map[string]any{"page": i + 1, "text": text})
		}
		return map[string]any{"source": source.Info, "pages": result}, nil
	case "convert":
		data, err = p.convert(ctx, source, in.Type)
		if err != nil {
			return nil, err
		}
	case "upload":
		if source != nil {
			return nil, errMediaType
		}
	default:
		client, err := pool.client(endpoint, int64(p.MaxFileBytes))
		if err != nil {
			return nil, err
		}
		if h.operations != nil {
			finish, err := h.operations.media(entry.Username, in.Pool, pool.Model, &charge)
			if err != nil {
				return nil, err
			}
			defer finish()
		}
		if action == "realtime" {
			charge, err = h.realtime(ctx, out, entry, in, client, source.Info.Duration)
			return nil, err
		}
		answer, err := client.submit(ctx, in, source)
		if err != nil {
			return nil, err
		}
		if !pool.binary() || talk {
			if err := h.checkMediaSource(ctx, entry, in.ID); err != nil {
				return nil, err
			}
		}

		if !pool.binary() {
			if len(answer.Data) > 0 || strings.TrimSpace(answer.Text) == "" || len(answer.Text) > int(p.MaxFileBytes) {
				return nil, errMediaProvider
			}
			charge = pool.charge(in.Pool, in.Prompt, source.Info.Duration)
			return map[string]any{"source": in.ID, "text": answer.Text, "charge": charge}, nil
		}
		if !pool.output(answer.Type) {
			return nil, errMediaProvider
		}
		info.Type, info.Operation, data = answer.Type, pool.Operation, answer.Data
	}
	if !talk && !validAttachmentName(info.Name) {
		return nil, errMediaType
	}
	info.Duration, err = p.inspect(ctx, info.Type, data)
	if err != nil {
		return nil, err
	}
	if in.Pool != "" {
		charge = pool.charge(in.Pool, in.Prompt, info.Duration)
		info.Charge = charge
	}
	if talk {
		return map[string]any{"data": data, "type": info.Type, "charge": charge}, nil
	}
	err = h.withSessionContext(ctx, entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if source != nil && !index.Media[in.ID].owned(owner, entry.Username) {
			return false, errSessionChanged
		}
		var err error
		info, err = index.storeMedia(p, owner, entry.Username, now, info, data)
		return err == nil, err
	})
	return info, err
}

func (h *Handler) checkMediaSource(ctx context.Context, entry apikey.Entry, id string) error {
	return h.withSessionContext(ctx, entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if id != "" && !index.Media[id].owned(owner, entry.Username) {
			return false, errSessionChanged
		}

		return false, ctx.Err()
	})
}

func (p MediaPool) binary() bool {
	return slices.Contains([]string{"image", "edit", "speech", "music", "movie"}, p.Operation)
}

func (p MediaPool) output(kind string) bool {
	switch p.Operation {
	case "image", "edit":
		return kind == mediaJPEG || kind == mediaPNG
	case "speech":
		return kind == mediaWAV
	case "music":
		return strings.HasPrefix(kind, "audio/")
	case "movie":
		return strings.HasPrefix(kind, "video/")
	}
	return false
}

func (p MediaPool) accepts(in MediaRequest, file *storedMedia) bool {
	if len(in.Prompt) > 65536 || strings.ContainsRune(in.Prompt, 0) || len(p.Voices) > 0 && p.Voices[in.Persona].Voice == "" {
		return false
	}
	if p.Operation != "transcribe" && p.Operation != "realtime" && strings.TrimSpace(in.Prompt) == "" {
		return false
	}
	switch p.Operation {
	case "image", "speech", "music", "movie":
		return file == nil
	case "vision", "edit":
		return file != nil && strings.HasPrefix(file.Info.Type, "image/")
	case "transcribe", "audio", "realtime":
		return file != nil && strings.HasPrefix(file.Info.Type, "audio/")
	case "video":
		return file != nil && strings.HasPrefix(file.Info.Type, "video/")
	}
	return false
}

type talkHandoffKey struct{}

func (h *Handler) talkHandoff(out http.ResponseWriter, req *http.Request, entry apikey.Entry, action string, in MediaRequest) {
	can := func(scope string) bool { return h.router.permissions.allows(entry.Username, scope) }
	if !in.Activated || in.Data != nil || in.ID != "" || !can(scopeTalk) || !can(scopeSessionRead) || !can(scopeSessionWrite) || !can(scopeSessionDetach) || !can(scopeChat) ||
		!apikey.ValidName(in.Session) || !apikey.ValidName(in.Turn) || !apikey.ValidName(in.Revision) || strings.TrimSpace(in.Prompt) == "" ||
		action == "delegate" && (!can(scopeSessionDelegate) || h.config.Sessions.MaxChildren == 0) ||
		action == "queue" && (h.config.Sessions.DetachedQueue == nil || !can(scopeSessionQueue)) {
		writeError(out, 403, "reviewed transcript and handoff permission required")
		return
	}
	if h.router.permissions[entry.Username].admit(time.Now()) > 0 {
		writeError(out, 429, "request limit reached")
		return
	}
	turn := map[string]any{"id": in.Turn, "user": in.Prompt}
	next := h.serveSessionTurn
	if action == "delegate" {
		next = h.delegateSession
		turn["agent"], turn["agent_revision"] = in.Agent, in.AgentRevision
	} else {
		turn["detach"], turn["queue"] = true, true
	}
	r := req.Clone(context.WithValue(req.Context(), talkHandoffKey{}, true))
	r.SetPathValue("id", in.Session)
	r.Header.Set("If-Match", `"`+in.Revision+`"`)
	r.Body = io.NopCloser(bytes.NewReader(planJSON(turn)))
	next(out, r)
}
