package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

type personalWorkflow struct {
	Description string         `json:"description"`
	Steps       []WorkflowStep `json:"steps"`
	SharedWith  []string       `json:"shared_with,omitempty"`
	Disabled    bool           `json:"disabled,omitempty"`
}

type personalCatalog map[string]personalWorkflow

var (
	errWorkflowExists = errors.New("workflow already exists")
	errNoWorkflow     = errors.New("workflow not found")
)

func (flow personalWorkflow) validate(name string, maxSteps int) error {
	if !routeName.MatchString(name) || strings.TrimSpace(flow.Description) == "" || len(flow.Steps) == 0 || len(flow.Steps) > maxSteps {
		return errors.New("invalid workflow name, description or step count")
	}

	for _, step := range flow.Steps {
		if step.Type != queryStage || strings.TrimSpace(step.Prompt) == "" {
			return errors.New("personal workflows require text queries")
		}
	}

	_, err := inference.Compile(name, flow.Steps, nil)
	return err
}

func personalDefinition(data []byte, maxSteps int) (string, personalWorkflow, error) {
	var draft struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Steps       []string `json:"steps"`
	}
	if err := codec.Decode(data, &draft); err != nil {
		return "", personalWorkflow{}, errors.New("expected a workflow name, description and text steps")
	}

	flow := personalWorkflow{Description: strings.TrimSpace(draft.Description)}
	for index, prompt := range draft.Steps {
		step := WorkflowStep{Name: fmt.Sprintf("step_%d", index+1), Type: queryStage, Prompt: strings.TrimSpace(prompt)}
		if index > 0 {
			step.DependsOn = []string{flow.Steps[index-1].Name}
		}

		flow.Steps = append(flow.Steps, step)
	}

	return draft.Name, flow, flow.validate(draft.Name, maxSteps)
}

func withPersonalCatalog(keys *apikey.Store, write bool, visit func(personalCatalog) error) error {
	return keys.WorkflowDefinitions(write, func(data []byte) ([]byte, error) {
		catalog := make(personalCatalog)
		if data != nil && (codec.Decode(data, &catalog) != nil || catalog == nil) {
			return nil, errors.New("invalid personal workflow catalog")
		}

		if err := visit(catalog); err != nil || !write {
			return nil, err
		}

		return planJSON(catalog), nil
	})
}

func (gateway *router) personalWorkflows(entry apikey.Entry) (personalCatalog, error) {
	if gateway.options.Keys == nil || entry.ID == "" || entry.Username == "" {
		return nil, nil
	}

	visible := make(personalCatalog)
	err := withPersonalCatalog(gateway.options.Keys, false, func(catalog personalCatalog) error {
		for id, flow := range catalog {
			owner, name, ok := strings.Cut(id, "/")
			if !ok || flow.Disabled || owner != entry.Username && !slices.Contains(flow.SharedWith, entry.Username) {
				continue
			}

			if flow.validate(name, gateway.planning.MaxComponents) == nil {
				visible[id] = flow
			}
		}

		return nil
	})
	return visible, err
}

func (handler *Handler) updatePersonalWorkflow(out http.ResponseWriter, req *http.Request) {
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	name := req.PathValue("name")
	handler.mu.Lock()
	keys := handler.router.options.Keys
	enabled := *handler.router.registry.Enabled && *handler.router.registry.Personal
	limit := handler.router.workers.runtime.RequestBytes
	handler.mu.Unlock()
	if !enabled || entry.ID == "" || entry.Username == "" || !routeName.MatchString(name) {
		writeError(out, http.StatusForbidden, "a named listener user and a personal workflow are required")
		return
	}

	var change struct {
		SharedWith []string `json:"shared_with"`
		Disabled   *bool    `json:"disabled"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(limit)))
	if err != nil || codec.Decode(data, &change) != nil || change.SharedWith == nil && change.Disabled == nil {
		writeError(out, http.StatusBadRequest, "expected shared_with or disabled")
		return
	}

	if len(change.SharedWith) > 0 {
		entries, err := keys.List()
		if err != nil {
			writeError(out, http.StatusServiceUnavailable, "listener vault unavailable")
			return
		}

		users := make(map[string]bool)
		now := time.Now()
		for _, other := range entries {
			if other.Username != "" && other.Username != entry.Username && !other.Expired(now) {
				users[other.Username] = true
			}
		}

		for _, username := range change.SharedWith {
			if !users[username] {
				writeError(out, http.StatusBadRequest, "invalid or duplicate sharing recipient")
				return
			}

			delete(users, username)
		}
	}

	err = withPersonalCatalog(keys, true, func(catalog personalCatalog) error {
		id := entry.Username + "/" + name
		flow, ok := catalog[id]
		if !ok {
			return errNoWorkflow
		}

		if change.SharedWith != nil {
			flow.SharedWith = change.SharedWith
		}

		if change.Disabled != nil {
			flow.Disabled = *change.Disabled
		}

		catalog[id] = flow
		return nil
	})
	switch {
	case errors.Is(err, errNoWorkflow):
		writeError(out, http.StatusNotFound, errNoWorkflow.Error())
	case err != nil:
		writeError(out, http.StatusServiceUnavailable, "workflow catalog unavailable")
	default:
		out.WriteHeader(http.StatusNoContent)
	}
}
