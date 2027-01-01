package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"hash"
	"slices"
	"strings"
	"sync"

	"github.com/heucuva/llmgw/internal/apikey"
)

type messagesReplay struct {
	mu      sync.Mutex
	entries []messagesRecord
	size    int
}

type messagesRecord struct {
	key    [sha256.Size]byte
	blocks json.RawMessage
}

type coordinatorReplayKey struct{}

type coordinatorReplay struct {
	prompt       string
	instructions string
}

type messagesTurn struct {
	coordinator coordinatorReplay
	cache       *messagesReplay
	prefix      hash.Hash
	bytes       int
	entries     int
}

func (worker Endpoint) newMessagesTurn(ctx context.Context, key string) *messagesTurn {
	if worker.messagesCache == nil {
		return nil
	}

	identity, _ := ctx.Value(identityKey{}).(apikey.Entry)
	prefix := sha256.New()
	prefix.Write(planJSON([]string{identity.ID, identity.Username, worker.Name, worker.Protocol, worker.Model, worker.BaseURL, worker.KeyEnv, worker.Account}))
	account := sha256.Sum256([]byte(key))
	prefix.Write(account[:])
	settings := worker.settings()
	coordinator, _ := ctx.Value(coordinatorReplayKey{}).(coordinatorReplay)
	return &messagesTurn{coordinator: coordinator, cache: worker.messagesCache, prefix: prefix, bytes: int(settings.ReplyBytes), entries: settings.HistoryPrefixes}
}

func (turn *messagesTurn) key(blocks []messageBlock) ([sha256.Size]byte, bool) {
	var text strings.Builder
	var tools []messageBlock
	for _, block := range blocks {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			block.Signature = ""
			tools = append(tools, block)
		}
	}

	turn.prefix.Write(planJSON([]any{"assistant", text.String(), tools}))
	return [sha256.Size]byte(turn.prefix.Sum(nil)), len(tools) > 0
}

func (turn *messagesTurn) restore(system []messageBlock, messages []nativeMessage) {
	if turn == nil {
		return
	}

	if prompt := turn.coordinator.prompt; prompt != "" && len(system) > 0 && system[0].Text == prompt {
		turn.prefix.Write([]byte("coordinator"))
		system = slices.Clone(system)
		system[0].Text = turn.coordinator.instructions
	}

	turn.prefix.Write(planJSON(system))
	for index, message := range messages {
		if message.Role != "assistant" {
			turn.prefix.Write(planJSON(message))
			continue
		}

		key, tools := turn.key(message.Content)
		if !tools {
			continue
		}

		turn.cache.mu.Lock()
		var saved json.RawMessage
		for _, record := range turn.cache.entries {
			if record.key == key {
				saved = record.blocks
				break
			}
		}
		turn.cache.mu.Unlock()

		var blocks []messageBlock
		if saved != nil && json.Unmarshal(saved, &blocks) == nil {
			messages[index].Content = blocks
		}
	}
}

func (turn *messagesTurn) remember(reply messagesReply) {
	if turn == nil || reply.Stop != "tool_use" || !slices.ContainsFunc(reply.Content, func(block messageBlock) bool {
		return block.Signature != "" || block.Type == "redacted_thinking" && block.Data != ""
	}) {
		return
	}

	key, tools := turn.key(reply.Content)
	blocks := planJSON(reply.Content)
	if !tools || len(blocks) > turn.bytes || turn.entries < 1 {
		return
	}

	cache := turn.cache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.entries = slices.DeleteFunc(cache.entries, func(record messagesRecord) bool {
		if record.key == key {
			cache.size -= len(record.blocks)
			return true
		}

		return false
	})
	for len(cache.entries) >= turn.entries || cache.size > turn.bytes-len(blocks) {
		cache.size -= len(cache.entries[0].blocks)
		cache.entries = slices.Delete(cache.entries, 0, 1)
	}

	cache.entries = append(cache.entries, messagesRecord{key: key, blocks: blocks})
	cache.size += len(blocks)
}
