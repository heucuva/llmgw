// Package migration converts selected offline exports to inert review records.
package migration

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type Record struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	Text string `json:"text,omitempty"`
	Role string `json:"role,omitempty"`
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$`)

func text(value any, report *Report) string {
	if s, ok := value.(string); ok {
		return s
	}
	blocks, _ := value.([]any)
	var parts []string
	for _, block := range blocks {
		obj, _ := block.(map[string]any)
		switch obj["type"] {
		case "text", "input_text", "output_text":
			if s, ok := obj["text"].(string); ok {
				parts = append(parts, s)
				continue
			}
		}
		report.Unsupported++
	}
	return strings.Join(parts, "\n")
}

func Preview(format, kind, target string, raw []byte, existing []string) (Report, Stage, error) {
	r := Report{Format: format, Mapped: make(map[string]int), Reauthorize: []string{"accounts", "owners", "channels", "tools", "schedules"}}
	stage := Stage{Version: 1, Format: format}
	bad := errors.New("unsupported or malformed migration export")
	if !slices.Contains([]string{"openclaw", "claude", "codex", "hermes"}, format) || len(raw) == 0 || len(raw) > 16<<20 || !utf8.Valid(raw) {
		return r, stage, bad
	}
	seen := make(map[string]bool)
	for _, name := range existing {
		seen[strings.ToLower(name)] = true
	}
	add := func(rec Record) {
		if rec.Name != "" {
			if !identifier.MatchString(rec.Name) {
				r.Unsupported++
				return
			}
			key := strings.ToLower(rec.Name)
			if seen[key] {
				r.Conflicts++
				return
			}
			seen[key] = true
		}
		if rec.Name == "" && strings.TrimSpace(rec.Text) == "" {
			r.Unsupported++
			return
		}
		stage.Records = append(stage.Records, rec)
		r.Mapped[rec.Kind]++
	}
	var visit func(any, int)
	visit = func(value any, depth int) {
		if depth > 12 || len(stage.Records) > 50000 {
			r.Unsupported++
			return
		}
		if rows, ok := value.([]any); ok {
			for _, row := range rows {
				visit(row, depth+1)
			}
			return
		}
		row, ok := value.(map[string]any)
		if !ok {
			r.Unsupported++
			return
		}
		if item, ok := row["message"].(map[string]any); ok {
			visit(item, depth+1)
			return
		}
		if item, ok := row["payload"].(map[string]any); ok && row["type"] == "response_item" {
			visit(item, depth+1)
			return
		}
		role, _ := row["role"].(string)
		if role == "" {
			role, _ = row["sender"].(string)
		}
		switch role {
		case "human":
			role = "user"
		case "ai":
			role = "assistant"
		}
		if role != "" {
			if role != "assistant" && role != "user" {
				r.Unsupported++
				return
			}
			body := text(row["content"], &r)
			if body == "" {
				body = text(row["text"], &r)
			}
			for key := range row {
				if !slices.Contains([]string{"role", "sender", "content", "text", "type"}, key) {
					r.Unsupported++
				}
			}
			add(Record{Kind: "message", Role: role, Text: body})
			return
		}
		for _, key := range []string{"messages", "chat_messages", "sessions", "conversations"} {
			if nested, ok := row[key]; ok {
				visit(nested, depth+1)
			}
		}
		if format == "openclaw" {
			if agents, ok := row["agents"].(map[string]any); ok {
				defaults, _ := agents["defaults"].(map[string]any)
				model := defaults["model"]
				if m, ok := model.(map[string]any); ok {
					model = m["primary"]
					r.Unsupported += max(0, len(m)-1)
				}
				for key := range defaults {
					if key != "model" {
						r.Unsupported++
					}
				}
				for key := range agents {
					if key != "defaults" && key != "list" {
						r.Unsupported++
					}
				}
				if name, ok := model.(string); ok {
					add(Record{Kind: "default_model", Name: name})
				}
				list, _ := agents["list"].([]any)
				for _, v := range list {
					a, _ := v.(map[string]any)
					name, _ := a["id"].(string)
					add(Record{Kind: "agent", Name: name})
					r.Unsupported += max(0, len(a)-1)
				}
			}
			if models, ok := row["models"].(map[string]any); ok {
				providers, _ := models["providers"].(map[string]any)
				names := make([]string, 0, len(providers))
				for name := range providers {
					names = append(names, name)
				}
				slices.Sort(names)
				for _, name := range names {
					provider, _ := providers[name].(map[string]any)
					list, _ := provider["models"].([]any)
					for _, item := range list {
						model, _ := item.(map[string]any)
						id, _ := model["id"].(string)
						if id == "" {
							r.Unsupported++
							continue
						}
						add(Record{Kind: "model", Name: name + "/" + id})
						r.Unsupported += max(0, len(model)-1)
					}
					r.Unsupported += max(0, len(provider)-1)
				}
			}
		}
		for key := range row {
			if !slices.Contains([]string{"messages", "chat_messages", "sessions", "conversations"}, key) && !(format == "openclaw" && (key == "agents" || key == "models")) {
				r.Unsupported++
			}
		}
	}
	switch kind {
	case "memory", "skill":
		if bytes.IndexByte(raw, 0) >= 0 {
			return r, stage, bad
		}
		add(Record{Kind: kind, Text: string(raw)})
	case "json", "jsonl":
		remaining := raw
		for len(remaining) != 0 {
			line := remaining
			remaining = nil
			if kind == "jsonl" {
				line, remaining, _ = bytes.Cut(line, []byte("\n"))
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var value any
			if json.Unmarshal(line, &value) != nil {
				return r, stage, bad
			}
			visit(value, 0)
		}
	default:
		return r, stage, bad
	}
	if len(stage.Records) > 50000 {
		return r, stage, bad
	}
	meta, err := json.Marshal([]any{stage.Version, format, kind, target, existing, stage.Records})
	if err != nil {
		return r, stage, err
	}
	hash := sha256.New()
	hash.Write(meta)
	hash.Write(raw)
	r.Revision = fmt.Sprintf("%x", hash.Sum(nil))
	return r, stage, nil
}
