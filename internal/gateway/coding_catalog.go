package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type codingCandidate struct {
	ID       string `json:"-"`
	Title    string `json:"title"`
	Review   string `json:"review"`
	CanLoad  bool   `json:"can_import"`
	snapshot []codingText
}

type codexThread struct {
	ID      string `json:"id"`
	CWD     string `json:"cwd"`
	Preview string `json:"preview"`
	Turns   []struct {
		Items []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"items"`
	} `json:"turns"`
}

func (h *Handler) codingCatalog(ctx context.Context, entry apikey.Entry, action string, in CodingRequest) (any, error) {
	p := h.config.Sessions.Coding
	r, ok := p.target(entry.Username, in.CodingTarget)
	if !ok || r.Adapter == codingA2A {
		return nil, errWorkDenied
	}

	var owner string
	if err := h.router.options.Keys.WithOwner(entry, func(id string) error {
		owner = id
		return nil
	}); err != nil {
		return nil, err
	}

	run := &codingRun{handler: h, policy: p, runtime: r, entry: entry,
		session: codingSession{CodingView: CodingView{ID: rand.Text(), CodingTarget: in.CodingTarget}}}
	if err := h.reserveCoding(run); err != nil {
		return nil, err
	}
	defer run.release(false)
	defer context.AfterFunc(ctx, run.cancel)()
	items, err := run.catalog()
	if err != nil {
		return nil, err
	}

	// The native CLI may also list retained or inbound conversations.
	blocked := make(map[string]bool)
	err = h.codingAccess(entry, func(index sessionIndex, current string, _ time.Time) (bool, error) {
		if current != owner || run.ctx.Err() != nil {
			return false, errWorkDenied
		}

		for _, prior := range index.Coding {
			if prior.Runtime == in.Runtime && prior.Native != "" && !prior.visible(owner, entry.Username, p, false) {
				blocked[prior.Native] = true
			}
		}

		return false, nil
	})
	if err != nil {
		return nil, err
	}

	items = slices.DeleteFunc(items, func(item codingCandidate) bool { return blocked[item.ID] })
	var selected *codingCandidate
	seen := make(map[string]bool)
	for i := range items {
		c := &items[i]
		if seen[c.ID] || c.ID == "" || len(c.ID) > 512 || strings.ContainsAny(c.ID, "\r\n\x00") {
			return nil, errCodingProtocol
		}
		seen[c.ID] = true
		c.Review = workDigest([]any{owner, entry.ID, r, in.CodingTarget, c.ID, c.Title, c.snapshot})
		if c.Review == in.Review {
			selected = c
		}
	}
	if action == "catalog" {
		if len(planJSON(items)) > int(p.MaxBytes) {
			return nil, errWorkspaceBudget
		}
		return map[string]any{"sessions": items}, nil
	}
	if selected == nil {
		return nil, errSessionChanged
	}
	if action == "import" {
		if !selected.CanLoad {
			return nil, errCodingUnsupported
		}
		if err := run.loadSnapshot(selected); err != nil {
			return nil, err
		}
		if len(selected.snapshot) == 0 || len(planJSON(selected.snapshot)) > int(p.MaxBytes) {
			return nil, errWorkspaceBudget
		}
	}

	var result CodingView
	err = h.codingAccess(entry, func(index sessionIndex, current string, _ time.Time) (bool, error) {
		if current != owner || run.ctx.Err() != nil {
			return false, errWorkDenied
		}
		for _, prior := range index.Coding {
			if prior.Runtime != in.Runtime || prior.Native != selected.ID {
				continue
			}

			if !prior.visible(owner, entry.Username, p, false) {
				return false, errSessionChanged
			}

			if action == "attach" && !prior.ReadOnly {
				return false, errTurnConflict
			}
		}

		s, err := index.addCoding(owner, r, p, in.CodingTarget, in.Thread, false)
		if err != nil {
			return false, err
		}
		if action == "attach" {
			s.Native = selected.ID
		} else {
			s.ReadOnly, s.Snapshot = true, selected.snapshot
		}
		result = s.CodingView
		return true, nil
	})
	return result, err
}

func (run *codingRun) catalog() ([]codingCandidate, error) {
	if run.runtime.Adapter == codingClaude {
		return run.claudeCatalog()
	}

	var args []string
	if run.runtime.Adapter == codingCodex {
		args = []string{"app-server"}
	}
	if _, err := run.launch(args...); err != nil {
		return nil, err
	}

	var result []codingCandidate
	params := map[string]any{"cwd": run.cwd()}
	var load bool
	if run.proc.acp {
		caps, err := run.initACP()
		if err != nil {
			return nil, err
		}
		load = caps.Agent.Load
		if caps.Agent.Sessions.List == nil || !load && caps.Agent.Sessions.Resume == nil {
			return nil, errCodingUnsupported
		}
	} else if err := run.initCodex(); err != nil {
		return nil, err
	}

	for page := 0; page < run.policy.MaxSessions; page++ {
		var next string
		if run.proc.acp {
			var list struct {
				Sessions []struct {
					SessionID string `json:"sessionId"`
					Title     string `json:"title"`
					CWD       string `json:"cwd"`
				} `json:"sessions"`
				NextCursor string `json:"nextCursor"`
			}
			if err := run.rpc("session/list", params, &list, nil); err != nil {
				return nil, err
			}
			for _, s := range list.Sessions {
				if s.CWD == run.cwd() {
					result = append(result, codingCandidate{ID: s.SessionID, Title: s.Title, CanLoad: load})
				}
			}
			next = list.NextCursor
		} else {
			var list struct {
				Data       []codexThread `json:"data"`
				NextCursor string        `json:"nextCursor"`
			}
			if err := run.rpc("thread/list", params, &list, nil); err != nil {
				return nil, err
			}
			for _, t := range list.Data {
				if t.CWD == run.cwd() {
					result = append(result, codingCandidate{ID: t.ID, Title: t.Preview, CanLoad: true})
				}
			}
			next = list.NextCursor
		}
		if len(result) > run.policy.MaxSessions || len(planJSON(result)) > int(run.policy.MaxBytes) {
			return nil, errWorkspaceBudget
		}
		if next == "" {
			return result, nil
		}
		params["cursor"] = next
	}
	return nil, errWorkspaceBudget
}

func (run *codingRun) loadSnapshot(c *codingCandidate) error {
	switch run.runtime.Adapter {
	case codingACP:
		left := int(run.policy.MaxBytes)
		params := map[string]any{"sessionId": c.ID, "cwd": run.cwd(), "mcpServers": []any{}}
		return run.rpc("session/load", params, nil, func(msg codingRPC) error {
			if msg.Method != "session/update" {
				return nil
			}
			item, err := readACPUpdate(msg.Params, c.ID)
			if err != nil {
				return err
			}
			if item.Text != "" {
				left -= len(planJSON(item))
				if left < 0 {
					return errWorkspaceBudget
				}
				c.snapshot = append(c.snapshot, item)
			}
			return nil
		})
	case codingCodex:
		var response struct {
			Thread codexThread `json:"thread"`
		}
		if err := run.rpc("thread/read", map[string]any{"threadId": c.ID, "includeTurns": true}, &response, nil); err != nil {
			return err
		}
		if response.Thread.ID != c.ID || response.Thread.CWD != run.cwd() {
			return errCodingProtocol
		}
		for _, turn := range response.Thread.Turns {
			for _, item := range turn.Items {
				switch item.Type {
				case "agentMessage":
					c.snapshot = append(c.snapshot, codingText{"assistant", item.Text})
				case "userMessage":
					for _, block := range item.Content {
						if block.Type == "text" {
							c.snapshot = append(c.snapshot, codingText{"user", block.Text})
						}
					}
				}
			}
		}
	}
	return nil
}

var claudeLog = regexp.MustCompile(`^[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}\.jsonl$`)

func (run *codingRun) claudeCatalog() ([]codingCandidate, error) {
	base := filepath.Join(run.runtime.Home, ".claude", "projects")
	if _, err := runtimePath(base, true); err != nil {
		return nil, errWorkspace
	}
	left := int64(run.policy.MaxBytes)
	var items []codingCandidate
	err := filepath.WalkDir(base, func(path string, file os.DirEntry, err error) error {
		if err != nil || run.ctx.Err() != nil {
			return errWorkspace
		}
		if file.IsDir() && path != base && filepath.Dir(path) != base {
			return filepath.SkipDir
		}
		if !file.Type().IsRegular() || !claudeLog.MatchString(file.Name()) {
			return nil
		}
		size, err := runtimePath(path, false)
		if err != nil || size > left || len(items) >= run.policy.MaxSessions {
			return errWorkspaceBudget
		}
		left -= size
		f, err := os.Open(path)
		if err != nil {
			return errWorkspace
		}
		defer f.Close()
		item := codingCandidate{ID: strings.TrimSuffix(file.Name(), ".jsonl"), CanLoad: true}
		scanner := bufio.NewScanner(io.LimitReader(f, size))
		scanner.Buffer(nil, int(run.policy.MaxBytes))
		for scanner.Scan() {
			var row struct {
				CWD, SessionID, Type string
				IsSidechain          bool
				Message              struct{ Content json.RawMessage }
			}
			if json.Unmarshal(scanner.Bytes(), &row) != nil {
				return errCodingProtocol
			}
			if row.Type != "user" && row.Type != "assistant" || row.IsSidechain {
				continue
			}
			if row.CWD != run.cwd() || row.SessionID != item.ID {
				return nil
			}
			var text string
			if json.Unmarshal(row.Message.Content, &text) != nil {
				var parts []struct{ Type, Text string }
				if err := json.Unmarshal(row.Message.Content, &parts); err != nil {
					return errCodingProtocol
				}
				for _, part := range parts {
					if part.Type == "text" {
						text += part.Text
					}
				}
			}
			if text != "" {
				item.snapshot = append(item.snapshot, codingText{row.Type, text})
			}
		}
		if scanner.Err() != nil {
			return errCodingProtocol
		}
		if len(item.snapshot) != 0 {
			item.Title = strings.Join(strings.Fields(item.snapshot[0].Text), " ")
			items = append(items, item)
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, errWorkspace
	}
	return items, err
}
