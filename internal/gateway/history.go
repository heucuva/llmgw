package gateway

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
	"strings"
	"sync"
)

const (
	maxClassificationPrefixes = 512
	maxActiveHistories        = 128
)

type historyKey [sha256.Size]byte

type userHistory struct {
	history classificationHistory
	recent  uint64
}

func (gateway *router) historyFor(identity string) *classificationHistory {
	if identity == "" {
		return &gateway.history
	}

	gateway.historyMu.Lock()
	defer gateway.historyMu.Unlock()
	if gateway.users == nil {
		gateway.users = make(map[string]*userHistory)
	}

	user := gateway.users[identity]
	if user == nil {
		settings := Runtime{}.WithDefaults()
		if gateway.workers != nil {
			settings = gateway.workers.runtime
		}

		if len(gateway.users) >= settings.HistoryUsers {
			var oldest string
			for name, current := range gateway.users {
				if oldest == "" || current.recent < gateway.users[oldest].recent {
					oldest = name
				}
			}

			delete(gateway.users, oldest)
		}

		user = &userHistory{}
		user.history.capacity = settings.HistoryPrefixes
		gateway.users[identity] = user
	}

	gateway.historyTick++
	user.recent = gateway.historyTick
	return &user.history
}

type classificationHistory struct {
	mu       sync.Mutex
	starts   map[historyKey]classificationRecord
	recent   []historyKey
	capacity int
	next     int
	readAt   map[historyKey]readIssue
	readKeys []historyKey
}

type readIssue struct {
	second   int64
	workflow string
}

func (timeline *readTimeline) readSeconds(keys []historyKey, now int64) ([]int64, int) {
	history := timeline.history
	seconds := make([]int64, len(keys))
	history.mu.Lock()
	defer history.mu.Unlock()
	last := keys[len(keys)-1]
	if timeline.workflow == classifyRouting {
		// A tool-result turn isn't classified again. Keep its issuing workflow.
		timeline.workflow = history.readAt[last].workflow
	}

	first := 0
	second := now
	for index := len(keys) - 1; index >= 0; index-- {
		key := keys[index]
		if key == (historyKey{}) {
			continue
		}

		issue, known := history.readAt[key]
		if issue.workflow != timeline.workflow {
			// Only the contiguous tail of this run can consume its allowance.
			first = index + 1
			break
		}

		if known {
			second = min(second, issue.second)
		}

		seconds[index] = second
	}

	if _, known := history.readAt[last]; !known && timeline.workflow == "" {
		history.rememberReadLocked(last, readIssue{second: now})
	}

	return seconds, first
}

func (history *classificationHistory) rememberReadLocked(key historyKey, issue readIssue) {
	if history.readAt == nil {
		history.readAt = make(map[historyKey]readIssue)
		if history.capacity == 0 {
			history.capacity = maxClassificationPrefixes
		}
	}

	if _, known := history.readAt[key]; !known {
		if len(history.readKeys) >= history.capacity {
			delete(history.readAt, history.readKeys[0])
			history.readKeys = history.readKeys[1:]
		}

		history.readKeys = append(history.readKeys, key)
	}

	history.readAt[key] = issue
}

type classificationRecord struct {
	start int
	work  Workload
	facts requestFacts
}

type classificationInput struct {
	classificationRecord
	choices *workflowChoices
	key     historyKey
	match   historyKey
	mode    string
	text    string
}

func (history *classificationHistory) lookup(key historyKey) (classificationRecord, bool) {
	history.mu.Lock()
	defer history.mu.Unlock()
	start, ok := history.starts[key]
	return start, ok
}

func (history *classificationHistory) prepare(api string, task taskInput) classificationInput {
	input := classificationInput{mode: "history"}
	digest := sha256.New()
	io.WriteString(digest, api)
	var size [8]byte
	for index, turn := range task.turns {
		io.WriteString(digest, turn.role)
		binary.LittleEndian.PutUint64(size[:], uint64(len(turn.text)))
		digest.Write(size[:])
		io.WriteString(digest, turn.text)
		digest.Sum(input.key[:0])
		record, ok := history.lookup(input.key)
		if !ok {
			continue
		}

		input.match = input.key
		if index == len(task.turns)-1 {
			input.classificationRecord, input.mode = record, "replay"
		} else {
			input.start, input.mode = index+1, "delta"
		}
	}

	input.text = task.classifierText(input.start)
	return input
}

func (history *classificationHistory) remember(input classificationInput) {
	history.mu.Lock()
	defer history.mu.Unlock()
	if history.starts == nil {
		history.starts = make(map[historyKey]classificationRecord)
		if history.capacity == 0 {
			history.capacity = maxClassificationPrefixes
		}

		history.recent = make([]historyKey, history.capacity)
	}

	if _, exists := history.starts[input.key]; exists {
		return
	}

	delete(history.starts, history.recent[history.next])
	history.recent[history.next] = input.key
	history.next = (history.next + 1) % len(history.recent)
	history.starts[input.key] = input.classificationRecord
}

func (task taskInput) classifierText(start int) string {
	turns := task.turns[start:]
	var text strings.Builder
	for index, turn := range turns {
		if start > 0 && turn.role == "assistant" {
			continue
		}

		if text.Len() == 0 && index == len(turns)-1 && turn.role == "user" {
			return turn.text
		}

		if text.Len() > 0 {
			text.WriteByte('\n')
		}

		text.WriteString(turn.role)
		text.WriteString(": ")
		text.WriteString(turn.text)
	}

	if text.Len() == 0 {
		return userRequest(task.user)
	}

	return text.String()
}
