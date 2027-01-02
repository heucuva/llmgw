package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func purposeFixture(t *testing.T) *memoryFixture {
	t.Helper()
	f := newMemoryFixture(t)
	f.config.Purposes = map[string]ModelPurpose{"rank": {Pool: "simple", Users: []string{"alice"}, APIs: []string{ChatAPI, ResponsesAPI}, Decisions: true}}
	f.config.Model(DefaultName).Vision = true
	f.config.OpenAIFiles = &FileInputPolicy{Pool: "simple", PDFModels: []string{DefaultName}, MaxFiles: 2, MaxBytes: 32, Private: true}
	users := f.config.ListenerAccess.Users
	users["alice"] = append(users["alice"], scopeModels, scopeFileRoute, scopeDecide)
	users["bob"] = append(users["bob"], scopeChat, scopeModels)
	return f
}

func TestPurposeDecisions(t *testing.T) {
	f := purposeFixture(t)
	f.config.Prompts.Decision = "Rank fixture items."
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if req.URL.Path != "/"+ChatAPI || !strings.Contains(string(body), `"strict":true`) ||
			!strings.Contains(string(body), "Rank fixture items.") || strings.Contains(string(body), "purpose:") {
			t.Error("expected direct schema-constrained Chat")
		}

		answer := `[1,0]`
		if strings.Contains(string(body), "invalid") {
			answer = `[1,1]`
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"value\":`+answer+`}"}}],"usage":{"prompt_tokens":5,"completion_tokens":4}}`)
	}))
	defer provider.Close()
	f.config.Model(DefaultName).BaseURL = provider.URL
	defer f.start()()
	f.request(f.alice, "GET", "/v1/models/purpose:rank", "", "", 200)
	f.request(f.bob, "GET", "/v1/models/purpose:rank", "", "", 404)
	const query = `{"purpose":"rank","kind":"rerank","query":"sort","items":["a","b"]}`
	const path = "/v1/decisions"
	f.request(f.bob, "POST", path, query, "", 403)
	f.request(f.alice, "POST", path, query, "", 403, WorkflowHeader)
	f.request(f.alice, "POST", path, strings.Replace(query, "rerank", "unknown", 1), "", 400)
	f.request(f.alice, "POST", path, strings.Replace(query, "sort", "invalid", 1), "", 502)
	result, _ := f.request(f.alice, "POST", path, query, "", 200)
	if strings.TrimSpace(result) != `{"value":[1,0]}` || f.drain() != "" {
		t.Fatal("unexpected decision or classifier request", result)
	}

	for kind, pair := range map[string][2]string{"choice": {"1", "2"}, "score": {"0.2", "1.01"}, "boolean": {"false", "null"}, "rerank": {"[1,0]", "[0,null]"}} {
		input := decisionInput{Kind: kind, Items: []string{"a", "b"}}
		if !input.valid(json.RawMessage(pair[0])) || input.valid(json.RawMessage(pair[1])) {
			t.Error(kind)
		}
	}
}

func TestPurposeFiles(t *testing.T) {
	f := purposeFixture(t)
	f.config.Prompts.TextAttachment = "Fixture attachment:"
	f.config.ListenerAccess.Users["bob"] = append(f.config.ListenerAccess.Users["bob"], scopeFileRoute)
	defer f.start()()
	created, _ := f.request(f.alice, "POST", "/v1/attachments", `{"name":"note","text":"private-input"}`, "", 201)
	var info attachmentInfo
	if json.Unmarshal([]byte(created), &info) != nil {
		t.Fatal("missing file")
	}

	const path = "/v1/chat/completions"
	request := func(file string) string {
		return `{"messages":[{"role":"user","content":[{"type":"file","file":{` + file + `}}]}]}`
	}
	body := request(`"file_id":"llmgw:` + info.ID + `:` + info.Revision + `"`)
	f.request(f.alice, "POST", path, body, "", 403)
	send := func(key, body string, status int) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), "POST", f.server.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(fileRoutingHeader, "true")
		resp, err := f.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer resp.Body.Close()
		if resp.StatusCode != status {
			data, _ := io.ReadAll(resp.Body)
			t.Fatalf("got %d, want %d: %s", resp.StatusCode, status, data)
		}
	}
	send(f.bob, body, 404)
	send(f.alice, strings.Replace(body, info.Revision, "stale", 1), 404)
	for _, invalid := range []string{`"file_url":"https://example.org"`, `"file_data":"data:text/plain;base64,/w=="`, `"file_data":"data:application/pdf;base64,YQ=="`} {
		f.request(f.alice, "POST", path, request(invalid), "", 400)
	}
	f.request(f.alice, "POST", path, request(`"file_data":"data:text/plain;base64,`+strings.Repeat("YWFh", 11)+`"`), "", 413)
	if f.drain() != "" {
		t.Fatal("denied input reached worker")
	}

	send(f.alice, body, 200)
	data := f.drain()
	if strings.Count(data, "private-input") != 1 || !strings.Contains(data, `Fixture attachment: \"private-input\"`) ||
		strings.Contains(data, info.ID) || !strings.Contains(data, `"store":false`) {
		t.Fatal("invalid private payload")
	}

	f.request(f.alice, "POST", path, request(`"file_data":"data:application/pdf;base64,JVBERi0xLjQ="`), "", 200)
	if !strings.Contains(f.drain(), "JVBERi0xLjQ=") {
		t.Fatal("PDF not delivered")
	}
}

func TestPurposeFileSDK(t *testing.T) {
	dir := os.Getenv("LLMGW_OPENAI_SDK_DIR")
	if dir == "" {
		t.Skip("set LLMGW_OPENAI_SDK_DIR to a directory with openai installed")
	}

	f := purposeFixture(t)
	responses := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		data, _ := io.ReadAll(req.Body)
		if req.URL.Path != "/responses" || !strings.Contains(string(data), `"type":"input_text"`) || !strings.Contains(string(data), "sample-input") ||
			strings.Contains(string(data), "file_data") || !strings.Contains(string(data), `"store":false`) {
			t.Error("unexpected Responses input")
		}

		io.WriteString(out, `{"id":"resp_fixture","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`)
	}))
	defer responses.Close()
	m := f.config.Model(DefaultName)
	m.APIs = []string{ChatAPI}
	other := *m
	other.Name, other.BaseURL, other.APIs = "responses-only", responses.URL, []string{ResponsesAPI}
	f.config.Models = append(f.config.Models, other)
	group := f.config.Pool("simple")
	group.Members = append(group.Members, Member{Model: other.Name})
	defer f.start()()
	const script = `
const assert = require('node:assert/strict');
const {OpenAI} = require('openai');
const api = new OpenAI({baseURL:process.argv[1],apiKey:process.env.FIXTURE_KEY,maxRetries:0});
(async () => {
  const model = 'purpose:rank';
  assert.equal((await api.models.retrieve(model)).id, model);
  const file_data = 'data:text/plain;base64,'+Buffer.from('sample-input').toString('base64');
  await api.chat.completions.create({model, messages:[{role:'user',content:[{type:'file',file:{file_data}}]}],
    tools:[{type:'function',function:{name:'read',parameters:{type:'object'}}}],tool_choice:{type:'function',function:{name:'read'}}});
  const response = await api.responses.create({model,input:[{role:'user',content:[{type:'input_file',file_data,filename:'example.txt'}]}]});
  assert.equal(response.output_text,'answer');
})().catch(e=>{console.error(e.status,e.message);process.exitCode=1});`
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "-e", script, f.server.URL+"/v1")
	cmd.Dir, cmd.Env = dir, []string{"SystemRoot=" + os.Getenv("SystemRoot"), "FIXTURE_KEY=" + f.alice}
	output, err := cmd.CombinedOutput()
	data := f.drain()
	if err != nil || !strings.Contains(data, `"tool_choice"`) || strings.Count(data, "sample-input") != 1 {
		t.Fatalf("SDK file/choice: %v %s", err, output)
	}
}
