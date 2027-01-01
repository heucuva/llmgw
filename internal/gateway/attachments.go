package gateway

import (
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

var (
	errAttachmentExists = errors.New("attachment name already in use")
	errAttachmentLarge  = errors.New("attachment exceeds max_file_bytes")
	errAttachmentQuota  = errors.New("attachment quota reached")
)

type AttachmentPolicy struct {
	MaxFiles     int            `json:"max_files"`
	MaxFileBytes units.ByteSize `json:"max_file_bytes"`
	MaxBytes     units.ByteSize `json:"max_bytes"`
}

type storedAttachment struct {
	Owner    string     `json:"owner"`
	Username string     `json:"username"`
	File     attachment `json:"file"`
}

type attachmentInfo struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Revision string    `json:"revision"`
	Created  time.Time `json:"created_at"`
	Bytes    int       `json:"bytes"`
}

type attachment struct {
	attachmentInfo
	Text string `json:"text"`
}

func validAttachmentName(name string) bool {
	const maxNameBytes = 255
	return name != "" && name != "." && name != ".." && len(name) <= maxNameBytes && strings.TrimSpace(name) == name &&
		!strings.ContainsAny(name, `\/:`) && utf8.ValidString(name) && strings.IndexFunc(name, func(char rune) bool { return !unicode.IsPrint(char) }) < 0
}

func (index sessionIndex) validAttachments() bool {
	names := make(map[[3]string]bool, len(index.Attachments))
	for id, stored := range index.Attachments {
		file := stored.File
		key := [3]string{stored.Owner, stored.Username, file.Name}
		if !apikey.ValidName(stored.Owner) || !apikey.ValidName(stored.Username) || file.ID != id || !apikey.ValidName(id) ||
			!apikey.ValidName(file.Revision) || file.Created.IsZero() || !validAttachmentName(file.Name) || names[key] ||
			file.Bytes != len(file.Text) || !utf8.ValidString(file.Text) || strings.ContainsRune(file.Text, 0) {
			return false
		}

		names[key] = true
	}

	return true
}

func (index sessionIndex) listAttachments(owner, username string) []attachmentInfo {
	items := make([]attachmentInfo, 0)
	for _, stored := range index.Attachments {
		if stored.Owner == owner && stored.Username == username {
			items = append(items, stored.File.attachmentInfo)
		}
	}

	slices.SortFunc(items, func(left, right attachmentInfo) int { return strings.Compare(left.Name, right.Name) })
	return items
}

func (index sessionIndex) addAttachment(policy AttachmentPolicy, item storedAttachment) error {
	size := units.ByteSize(len(item.File.Text))
	if size > policy.MaxFileBytes {
		return errAttachmentLarge
	}

	if _, exists := index.Attachments[item.File.ID]; exists {
		return errAttachmentExists
	}

	count := 1
	for _, other := range index.Attachments {
		if other.Owner != item.Owner || other.Username != item.Username {
			continue
		}

		if other.File.Name == item.File.Name {
			return errAttachmentExists
		}

		count++
		size += units.ByteSize(other.File.Bytes)
	}

	if count > policy.MaxFiles || size > policy.MaxBytes {
		return errAttachmentQuota
	}

	index.Attachments[item.File.ID] = item
	return nil
}
