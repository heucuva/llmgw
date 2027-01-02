// Package setup runs trusted, local-only workflows. They are never registered
// as inference or project workflows and cannot be replaced by profile data.
package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/pipeline"
	"github.com/heucuva/llmgw/internal/profile"
)

var (
	ErrCanceled = errors.New("setup canceled")
	ErrChanged  = errors.New("profile changed during setup; start again")
)

type Prompt struct {
	Flow          string        `json:"flow"`
	Stage         string        `json:"stage"`
	ID            string        `json:"id"`
	Title         string        `json:"title"`
	Default       string        `json:"default,omitempty"`
	ChoiceButtons []Choice      `json:"choice_buttons,omitempty"`
	Multiline     bool          `json:"multiline,omitempty"`
	Models        []modelRow    `json:"models,omitempty"`
	Edit          *modelEdit    `json:"edit,omitempty"`
	Destinations  []Destination `json:"destinations,omitempty"`
	Review        *Review       `json:"review,omitempty"`
}

type Destination struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

type Choice struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

func choice(value, label, description string) Choice {
	return Choice{Value: value, Label: label, Description: description}
}

// Review exposes only the settings needed for confirmation, not the profile or credentials.
type Review struct {
	Listen      string       `json:"listen"`
	AllowRemote bool         `json:"allow_remote"`
	RequireKeys bool         `json:"require_keys"`
	Passphrase  bool         `json:"passphrase,omitempty"`
	AdminMode   string       `json:"admin_mode,omitempty"`
	Web         bool         `json:"web"`
	KeyEnvs     []string     `json:"key_envs,omitempty"`
	MissingEnvs []string     `json:"missing_envs,omitempty"`
	Notes       []string     `json:"notes,omitempty"`
	Pools       []ReviewPool `json:"pools"`
	Backup      bool         `json:"backup"`
}

type ReviewPool struct {
	Name    string        `json:"name"`
	Tasks   []string      `json:"tasks,omitempty"`
	Members []ReviewModel `json:"members"`
}

type ReviewModel struct {
	Name       string `json:"name"`
	Model      string `json:"model"`
	Rank       int    `json:"rank,omitempty"`
	Capability int    `json:"capability,omitempty"`
}

type Options struct {
	Path, Output string
	ModelTable   bool
	Authorize    func(gateway.Config, []byte) error
	Ask          func(Prompt) (string, error)
	// ReadPassphrase uses a hidden terminal prompt, never a replayable answer.
	ReadPassphrase func(create bool) ([]byte, error)
	// Configure supplies scripted answers in place of interactive questions.
	Configure  func(*gateway.Config) error
	BeforeSave func(previous, next gateway.Config) error
}

type Result struct {
	Flow        string
	Config      gateway.Config
	Backup      string
	Destination string
	KeyName     string
	ListenerKey []byte `json:"-"`
	MissingEnvs []string
}

type session struct {
	Options
	Result
	original   []byte
	previous   gateway.Config
	action     string
	mode       string
	stage      string
	notes      []string
	mapped     map[string]poolUse
	localChat  map[string]bool
	hostedChat map[string]bool
}

type stage struct {
	name string
	run  func() error
}

func (step stage) Node() (string, []string) { return step.name, nil }

func (step stage) Validate() error {
	if step.run == nil {
		return errors.New("missing setup action")
	}

	return nil
}

func (s *session) execute(ctx context.Context, name string, steps ...stage) error {
	ordered, err := pipeline.Compile(name, steps)
	if err != nil {
		return err
	}

	s.Flow = name
	for _, step := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}

		s.stage = step.name
		if err := step.run(); err != nil {
			return err
		}
	}

	return nil
}

// Run activates setup only for this invocation, including the selected child.
func Run(ctx context.Context, options Options) (Result, error) {
	if options.Authorize == nil || options.Ask == nil && options.Configure == nil {
		return Result{}, errors.New("setup requires authorization and an input source")
	}

	s := &session{Options: options}
	s.Destination = options.Path
	err := s.execute(ctx, "setup",
		stage{"detect", s.detect},
		stage{"select", s.selectFlow},
		stage{"dispatch", func() error { return s.dispatch(ctx) }})
	if err != nil {
		return Result{}, err
	}

	return s.Result, nil
}

// Inspect authorizes the profile before issuing a browser link. The wizard
// binds that approval to the exact bytes inspected, not just the path.
func (options Options) Inspect() (gateway.Config, []byte, error) {
	s := session{Options: options}
	err := s.detect()
	return s.previous, s.original, err
}

func (s *session) detect() error {
	info, err := os.Lstat(s.Path)
	if errors.Is(err, os.ErrNotExist) && s.Output == "" {
		s.action = "new"
		return nil
	}

	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() {
		return errors.New("setup requires a regular profile file")
	}

	s.original, err = os.ReadFile(s.Path)
	if err != nil {
		return err
	}

	s.previous, err = gateway.DecodeForSetup(s.Path, s.original)
	if err != nil {
		return fmt.Errorf("cannot safely read the existing profile; correct its syntax before setup: %w", err)
	}

	if s.previous.Admin != nil {
		if err := s.previous.Admin.Validate(s.previous.APIKeys); err != nil {
			return err
		}
	}

	if err := s.Authorize(s.previous, s.original); err != nil {
		return err
	}

	s.action = "edit"
	return nil
}

func (s *session) selectFlow() error {
	if s.Configure != nil {
		s.mode = "full"
		if s.original != nil {
			return s.previous.Validate()
		}

		return nil
	}

	if s.original != nil {
		title, fallback := "Existing profile found", "edit"
		if err := s.previous.Validate(); err != nil {
			title, fallback = "Profile needs attention: "+err.Error(), "repair"
		}

		action, err := s.ask("action", title, fallback,
			choice("repair", "Repair profile", "Restore missing defaults and fix broken pool assignments."),
			choice("edit", "Edit profile", "Start with your saved settings and change what you need."),
			choice("new", "Start over", "Reset routing but keep listener, administration and provider access settings."))
		if err != nil {
			return err
		}

		s.action = action
		if action == "repair" {
			return nil
		}
	}

	mode, err := s.ask("mode", "Choose setup depth", "quick",
		choice("quick", "Quick setup", "Choose a provider, models and workflow pools."),
		choice("full", "Full setup", "Also configure access, workspace, routing and runtime settings."))
	s.mode = mode
	return err
}

func (s *session) dispatch(ctx context.Context) error {
	if s.action == "new" {
		s.Config = gateway.DefaultConfig()
		// Reset routing, not the credentials protecting the existing profile.
		s.Config.Admin, s.Config.APIKeys = s.previous.Admin, s.previous.APIKeys
		s.Config.ListenerAccess = s.previous.ListenerAccess
		s.Config.AssistantVault = s.previous.AssistantVault
		s.Config.Sessions = s.previous.Sessions
		s.Config.Agents = s.previous.Agents
		s.Config.AgentTemplates, s.Config.AgentTeams = s.previous.AgentTemplates, s.previous.AgentTeams
		s.Config.AgentCards = s.previous.AgentCards
		s.Config.ManagedTools = s.previous.ManagedTools
		s.Config.Research = s.previous.Research
		s.Config.Notifications = s.previous.Notifications
		s.Config.ProviderVault, s.Config.ProviderAccounts = s.previous.ProviderVault, s.previous.ProviderAccounts
		s.Config.DefaultProviderAccount, s.Config.UserProviderAccounts = s.previous.DefaultProviderAccount, s.previous.UserProviderAccounts
	} else {
		s.Config = s.previous.WithPools()
	}

	name := s.mode + "-" + s.action
	var steps []stage
	switch {
	case s.action == "repair":
		name = "repair"
		steps = []stage{{"restore", s.repair}}
	case s.Configure != nil:
		steps = []stage{{"configure", func() error { return s.Configure(&s.Config) }}}
	default:
		steps = []stage{{"models", s.models}}
		if s.mode == "full" {
			steps = append(steps, stage{"gateway", s.gatewaySettings}, stage{"policies", s.policies})
		}

		steps = append(steps, stage{"mapping", s.mapping})
	}

	steps = append(steps, stage{"review", s.review}, stage{"save", s.save})
	return s.execute(ctx, name, steps...)
}

func (s *session) ask(id, title, fallback string, choices ...Choice) (string, error) {
	return s.askPrompt(Prompt{
		ID:            id,
		Title:         title,
		Default:       fallback,
		ChoiceButtons: choices,
	})
}

func (s *session) askPrompt(prompt Prompt) (string, error) {
	prompt.Flow, prompt.Stage = s.Flow, s.stage
	answer, err := s.Ask(prompt)
	if err != nil {
		return "", err
	}

	answer = strings.TrimSpace(answer)
	if answer == "" {
		answer = prompt.Default
	}

	if len(prompt.ChoiceButtons) == 0 {
		return answer, nil
	}

	for index, option := range prompt.ChoiceButtons {
		if strings.EqualFold(answer, option.Value) || answer == fmt.Sprint(index+1) {
			return option.Value, nil
		}
	}

	return "", fmt.Errorf("%s: select one of the listed options", prompt.ID)
}

func (s *session) review() error {
	for name := range s.localChat {
		model := s.Config.Model(name)
		if model != nil && model.BaseURL == fmt.Sprintf("http://127.0.0.1:%d/v1", s.Config.Runtime.WithDefaults().OllamaPort) {
			return errors.New("local Chat server must use a different address from the managed Ollama server")
		}
	}

	if err := s.Config.Validate(); err != nil {
		return fmt.Errorf("profile check failed: %w", err)
	}

	if s.Configure != nil {
		return nil
	}

	review := &Review{
		Listen:      s.Config.Listen,
		AllowRemote: s.Config.AllowRemote,
		RequireKeys: s.Config.APIKeys != nil,
		Passphrase:  s.Config.APIKeys != nil && s.Config.APIKeys.UnlockFile == "",
		Notes:       s.notes,
		Backup:      s.original != nil && s.Output == "",
	}

	if admin := s.Config.Admin; admin != nil {
		review.AdminMode, review.Web = admin.WithDefaults().Mode, admin.Web
	}

	for _, group := range s.Config.Pools {
		if group.Disabled || len(group.Members) == 0 {
			continue
		}

		use, mapped := s.mapped[group.Name]
		pool := ReviewPool{Name: group.Name, Tasks: slices.Sorted(slices.Values(use.tasks))}
		for _, member := range group.Members {
			model := s.Config.Model(member.Model)
			if member.Disabled || model.Disabled || model.Remote && !review.AllowRemote {
				continue
			}

			keyEnv := model.KeyEnv
			if model.Account != "" {
				keyEnv = s.Config.ProviderAccounts[model.Account].KeyEnv
			}

			if keyEnv != "" && !slices.Contains(review.KeyEnvs, keyEnv) {
				review.KeyEnvs = append(review.KeyEnvs, keyEnv)
				if os.Getenv(keyEnv) == "" {
					review.MissingEnvs = append(review.MissingEnvs, keyEnv)
				}
			}

			entry := ReviewModel{Name: model.Name, Model: model.Model}
			if mapped {
				entry.Rank = len(pool.Members) + 1
				entry.Capability = use.score(*model, expert).level
			}

			pool.Members = append(pool.Members, entry)
		}

		if len(pool.Members) != 0 {
			review.Pools = append(review.Pools, pool)
		}
	}

	s.MissingEnvs = review.MissingEnvs
	answer, err := s.askPrompt(Prompt{
		ID:      "confirm",
		Title:   "Save configuration?",
		Default: "no",
		ChoiceButtons: []Choice{
			choice("yes", "Yes", "Choose the file format before saving."),
			choice("no", "No", "Exit without saving"),
		},
		Review: review,
	})
	if err != nil {
		return err
	}

	if answer != "yes" {
		return ErrCanceled
	}

	return s.chooseFormat()
}

func (s *session) chooseFormat() error {
	ext := filepath.Ext(s.Path)
	yamlPath, jsonPath := s.Path+".yaml", s.Path+".json"
	switch strings.ToLower(ext) {
	case ".yaml", ".yml":
		yamlPath, jsonPath = s.Path, strings.TrimSuffix(s.Path, ext)+".json"
	case ".json":
		yamlPath, jsonPath = strings.TrimSuffix(s.Path, ext)+".yaml", s.Path
	}

	describe := func(path string) string {
		if s.original != nil && path != s.Path {
			return "Switch to " + filepath.Base(path) + " and keep the original as a verified backup."
		}

		return "Save as " + filepath.Base(path) + "."
	}
	var choices []Choice
	fallback := "yaml"
	if s.original != nil {
		fallback = "existing"
		choices = append(choices, choice("existing", "Existing format", "Keep the current file and format: "+filepath.Base(s.Path)))
	}

	choices = append(choices, choice("yaml", "YAML", describe(yamlPath)), choice("json", "JSON", describe(jsonPath)))
	format, err := s.ask("format", "Choose a configuration file format", fallback, choices...)
	if err != nil {
		return err
	}

	switch format {
	case "yaml":
		s.Destination = yamlPath
	case "json":
		s.Destination = jsonPath
	}

	return nil
}

func (s *session) save() error {
	check := func() error {
		info, err := os.Lstat(s.Path)
		if s.original == nil && os.IsNotExist(err) {
			return nil
		}

		if s.original == nil || err != nil || !info.Mode().IsRegular() {
			return ErrChanged
		}

		current, err := os.ReadFile(s.Path)
		if err != nil || !bytes.Equal(current, s.original) {
			return ErrChanged
		}

		return nil
	}
	if s.original != nil {
		if err := check(); err != nil {
			return err
		}
	}

	if s.Output != "" {
		s.Destination = s.Output
		return s.Config.SaveNew(s.Output)
	}

	if s.Destination != s.Path {
		if _, err := os.Lstat(s.Destination); err == nil {
			return fmt.Errorf("%s already exists; choose another format: %w", filepath.Base(s.Destination), os.ErrExist)
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	if s.original != nil && s.Configure == nil {
		backup, err := profile.VerifiedBackup(s.Path, "setup", s.original)
		if err != nil {
			return fmt.Errorf("backup failed: %w", err)
		}

		s.Backup = backup
	}

	if s.BeforeSave != nil {
		if err := s.BeforeSave(s.previous, s.Config); err != nil {
			return err
		}
	}

	if err := check(); err != nil {
		return err
	}

	if s.Configure == nil && s.Config.APIKeys != nil {
		store, err := s.prepareListener()
		if err != nil {
			return fmt.Errorf("prepare listener vault: %w", err)
		}

		// Passphrase entry and initialization can outlast the last revision check.
		if err := check(); err != nil {
			return err
		}

		if err := s.writeProfile(check); err != nil {
			return err
		}

		s.KeyName, s.ListenerKey, err = initialKey(store)
		if err != nil {
			return fmt.Errorf("profile saved to %s but listener key setup failed: %w", s.Destination, err)
		}

		return nil
	}

	return s.writeProfile(check)
}

func (s *session) writeProfile(check func() error) error {
	if s.original == nil {
		return s.Config.SaveNew(s.Destination)
	}

	if s.Destination == s.Path {
		return s.Config.Save(s.Path)
	}

	if err := s.Config.SaveNew(s.Destination); err != nil {
		return err
	}

	if _, err := gateway.Load(s.Destination); err != nil {
		return errors.Join(fmt.Errorf("verify converted profile: %w", err), os.Remove(s.Destination))
	}

	if err := check(); err != nil {
		return errors.Join(err, os.Remove(s.Destination))
	}

	if err := os.Remove(s.Path); err != nil {
		return errors.Join(fmt.Errorf("retire original profile: %w", err), os.Remove(s.Destination))
	}

	return nil
}
