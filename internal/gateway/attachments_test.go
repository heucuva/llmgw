package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAttachmentState(t *testing.T) {
	config, _ := sessionFixture(t)
	policy := config.Sessions
	for _, invalid := range []AttachmentPolicy{
		{MaxFileBytes: 1, MaxBytes: 2}, {MaxFiles: 1, MaxBytes: 2}, {MaxFiles: 1, MaxFileBytes: 3, MaxBytes: 2},
		{MaxFiles: 1, MaxFileBytes: 1, MaxBytes: policy.QuotaBytes + 1},
	} {
		policy.Attachments = &invalid
		if config.Validate() == nil {
			t.Fatal("accepted invalid attachment limits")
		}
	}

	policy.Attachments = &AttachmentPolicy{MaxFiles: 2, MaxFileBytes: 4, MaxBytes: 6}
	for _, extension := range []string{".json", ".yaml"} {
		for _, explicit := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "profile"+extension)
			config.ExplicitDefaults = explicit
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if err != nil || loaded.Sessions == nil || loaded.Sessions.Attachments == nil || *loaded.Sessions.Attachments != *policy.Attachments {
				t.Fatal("lost attachment limits", err)
			}
		}
	}

	for _, name := range []string{"", ".", "..", "a:b", "../a", `dir\a`, "a\nfile", " a", "a ", strings.Repeat("a", 256)} {
		if validAttachmentName(name) {
			t.Fatal("accepted non-leaf filename", name)
		}
	}

	now := time.Now().UTC()
	index, changed, err := policy.decode([]byte(`{"version":1,"sessions":{}}`), now)
	if err != nil || changed {
		t.Fatal("older state requires migration", err)
	}

	add := func(owner, id, name, text string) error {
		info := attachmentInfo{ID: id, Name: name, Revision: "revision", Created: now, Bytes: len(text)}
		return index.addAttachment(*policy.Attachments, storedAttachment{Owner: owner, Username: "alice", File: attachment{attachmentInfo: info, Text: text}})
	}
	if add("old", "first", "b.txt", "text") != nil || add("old", "second", "b.txt", "new") != errAttachmentExists ||
		add("old", "second", "a.txt", "\u20ac\u20ac") != errAttachmentLarge || add("old", "second", "a.txt", "\u20ac") != errAttachmentQuota ||
		add("old", "second", "a.txt", "ab") != nil || add("old", "third", "c.txt", "") != errAttachmentQuota ||
		add("new", "fourth", "a.txt", "new") != nil {
		t.Fatal("incorrect attachment limits or owner isolation")
	}

	snapshot := func() []byte {
		t.Helper()
		data, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}

		return data
	}
	policy.Attachments = nil
	index, changed, err = policy.decode(snapshot(), now.Add(24*time.Hour))
	if err != nil || changed || len(index.Attachments) != 3 || index.Attachments["first"].File.Text != "text" {
		t.Fatal("disabled attachments not preserved", err)
	}

	if list := index.listAttachments("old", "alice"); len(list) != 2 || list[0].ID != "second" || list[1].ID != "first" {
		t.Fatal("wrong attachment order or owner")
	}

	duplicate := index.Attachments["fourth"]
	duplicate.Owner = "old"
	index.Attachments["fourth"] = duplicate
	if _, _, err := policy.decode(snapshot(), now); err == nil {
		t.Fatal("accepted duplicate filename in restored state")
	}
}

func TestAttachmentHTTP(t *testing.T) {
	const (
		base = "/v1/attachments"
		body = `{"name":"notes.txt","text":"private\nfile"}`
	)
	fixture := newLibraryFixture(t, scopeAttachmentRead, scopeAttachmentWrite)
	issue, start, request := fixture.issue, fixture.start, fixture.request
	alice := issue("alice", "desktop", false)
	bob := issue("bob", "client", false)
	stop := start()
	request(alice, "GET", base, "", "", 404)
	stop()
	fixture.config.Sessions.Attachments = &AttachmentPolicy{MaxFiles: 1, MaxFileBytes: 12, MaxBytes: 12}
	start()
	request("", "GET", base, "", "", 401)
	request(issue("other", "client", false), "GET", base, "", "", 403)
	reader, writer := issue("reader", "client", false), issue("writer", "client", false)
	request(reader, "GET", base, "", "", 200)
	request(reader, "POST", base, body, "", 403)
	request(writer, "POST", base, body, "", 403)
	request(writer, "GET", base, "", "", 403)
	request(alice, "POST", base+"?file=elsewhere", body, "", 403)
	for _, header := range []string{"Origin", "Sec-Fetch-Mode", "Forwarded"} {
		request(alice, "POST", base, body, "", 403, header)
	}

	for _, invalid := range []string{
		`{"name":"file"}`, `{"name":"file","text":null}`, `{"name":"../file","text":"test"}`,
		`{"name":"file","text":"\u0000"}`, `{"name":"file","text":"` + "\xff" + `"}`,
		`{"name":"file","text":"a","text":"b"}`, `{"owner":"bob",` + body[1:], `{"url":"example.org",` + body[1:],
	} {
		request(alice, "POST", base, invalid, "", 400)
	}

	request(alice, "POST", base, `{"name":"large","text":"1234567890123"}`, "", 413)
	created, headers := request(alice, "POST", base, body, "", 201)
	var metadata attachmentInfo
	if json.Unmarshal([]byte(created), &metadata) != nil || metadata.Name != "notes.txt" || metadata.Bytes != 12 || metadata.Created.IsZero() ||
		metadata.ID == "" || metadata.Revision == "" || strings.Contains(created, "private") || strings.Contains(created, "alice") {
		t.Fatal("unexpected attachment metadata")
	}

	path, tag := headers.Get("Location"), headers.Get("ETag")
	if path != base+"/"+metadata.ID || tag != `"`+metadata.Revision+`"` {
		t.Fatal("missing attachment location or revision")
	}

	request(alice, "POST", base, body, "", 409)
	request(alice, "POST", base, `{"name":"other","text":""}`, "", 507)
	request(alice, "PUT", path, body, tag, 405)
	request(bob, "GET", path, "", "", 404)
	request(bob, "DELETE", path, "", tag, 404)
	request(bob, "POST", base, body, "", 201)
	request(reader, "DELETE", path, "", tag, 403)
	request(writer, "DELETE", path, "", tag, 403)
	request(alice, "DELETE", path, `{}`, tag, 400)
	request(alice, "DELETE", path, "", "", 412)
	request(alice, "DELETE", path, "", "*", 412)
	request(alice, "DELETE", path, "", tag, 412, "If-Match")
	request(alice, "DELETE", path, "", tag, 412, "If-None-Match")
	list, _ := request(alice, "GET", base, "", "", 200)
	if strings.TrimSpace(list) != `{"data":[`+strings.TrimSpace(created)+`]}` {
		t.Fatal("list disclosed text or other owners")
	}

	data, read := request(alice, "GET", path, "", "", 200)
	var file attachment
	if json.Unmarshal([]byte(data), &file) != nil || file.attachmentInfo != metadata || file.Text != "private\nfile" || read.Get("ETag") != tag {
		t.Fatal("stored attachment changed")
	}

	request(alice, "DELETE", path, "", tag, 204)
	request(alice, "GET", path, "", "", 404)
	_, next := request(alice, "POST", base, body, "", 201)
	if next.Get("Location") == path || next.Get("ETag") == tag {
		t.Fatal("reused a deleted identity")
	}

	request(alice, "DELETE", next.Get("Location"), "", tag, 412)
}

func TestAttachmentRecovery(t *testing.T) {
	const (
		base = "/v1/attachments"
		body = `{"name":"diary.txt","text":"private-attachment"}`
	)
	fixture := newLibraryFixture(t, scopeAttachmentRead, scopeAttachmentWrite)
	config, options := &fixture.config, fixture.options
	request := fixture.request
	config.Sessions.Attachments = &AttachmentPolicy{MaxFiles: 2, MaxFileBytes: 32, MaxBytes: 48}
	alice := fixture.issue("alice", "desktop", false)
	stop := fixture.start()
	chatData, chatHeader := request(alice, "POST", "/v1/sessions", `{}`, "", 201)
	var chat conversation
	if json.Unmarshal([]byte(chatData), &chat) != nil || chat.ID == "" {
		t.Fatal("missing test conversation")
	}

	_, header := request(alice, "POST", base, body, "", 201)
	path, tag := header.Get("Location"), header.Get("ETag")
	if data, read := request(alice, "GET", "/v1/sessions/"+chat.ID, "", "", 200); read.Get("ETag") != chatHeader.Get("ETag") || strings.Contains(data, "diary.txt") || strings.Contains(data, "private-attachment") {
		t.Fatal("upload affected an unrelated session")
	}

	stop()
	archive := filepath.Join(t.TempDir(), "snapshot")
	config.Sessions.Attachments = nil
	if err := config.Sessions.Backup(options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{archive, config.AssistantVault.AssistantStatePath()} {
		if data, err := os.ReadFile(file); err != nil || strings.Contains(string(data), "private-attachment") || strings.Contains(string(data), "diary.txt") {
			t.Fatal("missing or plaintext attachment state", err)
		}
	}

	config.Sessions.Attachments = &AttachmentPolicy{MaxFiles: 1, MaxFileBytes: 2, MaxBytes: 2}
	stop = fixture.start()
	sibling := fixture.issue("alice", "other", false)
	replacement := fixture.issue("alice", "desktop", true)
	request(alice, "GET", path, "", "", 401)
	for _, key := range []string{sibling, replacement} {
		if data, read := request(key, "GET", path, "", "", 200); !strings.Contains(data, "private-attachment") || read.Get("ETag") != tag {
			t.Fatal("owner lost attachment after restart, rotation or smaller caps")
		}
	}

	request(replacement, "POST", base, `{"name":"x","text":"a"}`, "", 507)
	request(sibling, "DELETE", path, "", tag, 204)
	stop()
	preview, err := config.Sessions.RestoreState(options.Assistant, archive, "", "")
	if err != nil || preview.Applied || preview.Attachments != 1 || preview.Sessions != 1 {
		t.Fatal("invalid attachment restore preview", err)
	}

	restored, err := config.Sessions.RestoreState(options.Assistant, archive, preview.Revision, archive+".previous")
	if err != nil || !restored.Applied || restored.Attachments != 1 {
		t.Fatal("attachment restore failed", err)
	}

	stop = fixture.start()
	request(replacement, "GET", path, "", "", 200)
	for _, key := range []string{"desktop", "other"} {
		if err := options.Keys.DeleteFor("alice", key); err != nil {
			t.Fatal(err)
		}
	}

	reissued := fixture.issue("alice", "desktop", false)
	request(reissued, "GET", path, "", "", 404)
	stop()
	review, err := config.RelinkSession(options.Assistant, options.Keys, "alice", "", "")
	if err != nil || len(review) != 1 || review[0].ID != chat.ID {
		t.Fatal("missing recovery preview", err)
	}

	if _, err := config.RelinkSession(options.Assistant, options.Keys, "alice", chat.ID, review[0].Revision); err != nil {
		t.Fatal(err)
	}

	fixture.start()
	request(reissued, "GET", "/v1/sessions/"+chat.ID, "", "", 200)
	request(reissued, "GET", path, "", "", 404)
	if list, _ := request(reissued, "GET", base, "", "", 200); strings.TrimSpace(list) != `{"data":[]}` {
		t.Fatal("session relink transferred attachment metadata")
	}

	request(reissued, "POST", base, `{"name":"diary.txt","text":"x"}`, "", 201)
}
