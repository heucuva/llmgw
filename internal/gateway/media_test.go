package gateway

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/units"
)

func mediaFixture(t *testing.T) (*libraryFixture, *MediaPolicy, string) {
	t.Helper()
	f := newLibraryFixture(t, scopeMediaRead, scopeMediaWrite)
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeMediaRun, scopeTalk, scopeMediaRemote)
	f.config.Sessions.QuotaBytes = 4 << 20
	p := &MediaPolicy{MaxFiles: 8, MaxFileBytes: 1 << 20, MaxBytes: 2 << 20, MaxPixels: 1000000, MaxPages: 3,
		MaxDuration: units.Duration(5 * time.Second), TTL: units.Duration(time.Hour), MaxConcurrent: 3, Timeout: units.Duration(10 * time.Second),
		Pools: map[string]MediaPool{}, Tools: map[string]MediaTool{}}
	f.config.Sessions.Media = p
	return f, p, f.issue("alice", "local", false)
}

func mediaPool(operation, endpoint string) MediaPool {
	p := MediaPool{Protocol: "worker", Operation: operation, Model: "fixture", Users: []string{"alice"}, Endpoints: []string{endpoint}, Unit: "call", Capacity: 1}
	if operation == "speech" || operation == "realtime" {
		p.Voices = map[string]MediaVoice{"reader": {Voice: "marin", Instructions: "Be brief."}}
	}
	return p
}

func (f *libraryFixture) media(key, action string, in MediaRequest, status int) string {
	f.t.Helper()
	result, _ := f.request(key, "POST", "/v1/media/"+action, string(planJSON(in)), "", status)
	return result
}

func smallPNG(t *testing.T) []byte {
	t.Helper()
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 8, 12))); err != nil {
		t.Fatal(err)
	}
	return picture.Bytes()
}

func TestMediaOwnerLifecycle(t *testing.T) {
	f, p, alice := mediaFixture(t)
	bob := f.issue("bob", "local", false)
	p.MaxFiles = 2
	p.MaxFileBytes = 256
	f.start()
	upload := MediaRequest{Name: "private.png", Type: mediaPNG, Data: smallPNG(t)}
	var file MediaInfo
	if json.Unmarshal([]byte(f.media(alice, "upload", upload, 200)), &file) != nil || file.Bytes != len(upload.Data) || file.SHA256 != fmt.Sprintf("%x", sha256.Sum256(upload.Data)) {
		t.Fatal("upload provenance")
	}
	ref := MediaRequest{ID: file.ID}
	f.media(bob, "get", ref, 404)
	f.media(bob, "delete", ref, 404)
	if list := f.media(bob, "list", MediaRequest{}, 200); list != "[]" {
		t.Fatal("foreign owner list")
	}
	f.request(alice, "POST", "/v1/media/get", string(planJSON(ref)), "", 403, "Origin")
	var reply struct{ Data []byte }
	if json.Unmarshal([]byte(f.media(alice, "get", ref, 200)), &reply) != nil || !bytes.Equal(reply.Data, upload.Data) {
		t.Fatal("bytes did not survive vault roundtrip")
	}
	f.media(alice, "upload", MediaRequest{Name: "wrong.png", Type: mediaPNG, Data: []byte("wrong")}, 422)
	f.media(alice, "upload", MediaRequest{Name: "large", Type: mediaText, Data: bytes.Repeat([]byte("x"), 257)}, 413)
	f.media(alice, "upload", MediaRequest{Name: "wrong", Type: "application/x-unknown", Data: upload.Data}, 422)
	f.media(alice, "convert", MediaRequest{ID: file.ID, Type: mediaJPEG, Name: "large.jpg"}, 413)
	f.media(alice, "upload", MediaRequest{Name: "memo", Type: mediaText, Data: []byte("first\fsecond")}, 200)
	f.media(alice, "upload", upload, 413)
	if err := f.config.Sessions.access(f.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		file := index.Media[ref.ID]
		file.Info.Created = now.Add(-2 * time.Hour)
		file.Info.Expires = now.Add(-time.Minute)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	f.media(alice, "get", ref, 404)
	var list []MediaInfo
	if json.Unmarshal([]byte(f.media(alice, "list", MediaRequest{}, 200)), &list) != nil || len(list) != 1 {
		t.Fatal("expiration")
	}
	ref.ID = list[0].ID
	if !strings.Contains(f.media(alice, "extract", ref, 200), `"page":2,"text":"second"`) {
		t.Fatal("lost page reference")
	}
	f.media(alice, "delete", ref, 200)
	f.media(alice, "get", ref, 404)
}

func TestMediaFormats(t *testing.T) {
	_, p, _ := mediaFixture(t)
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	doc, err := w.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(doc, `<w:document xmlns:w="urn:word"><w:body><w:p><w:t>first</w:t><w:br w:type="page"/><w:t>second</w:t></w:p></w:body></w:document>`)
	if err != nil || w.Close() != nil {
		t.Fatal("docx fixture")
	}
	pages, err := p.pages(t.Context(), mediaDOCX, archive.Bytes())
	if err != nil || len(pages) != 2 || pages[0] != "first" || strings.TrimSpace(pages[1]) != "second" {
		t.Fatal("DOCX", err)
	}
	jpg, err := p.convert(t.Context(), &storedMedia{Info: MediaInfo{Type: mediaPNG}, Data: smallPNG(t)}, mediaJPEG)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.inspect(t.Context(), mediaJPEG, jpg); err != nil {
		t.Fatal(err)
	}
	p.MaxPixels = 10
	if _, err = p.inspect(t.Context(), mediaJPEG, jpg); err == nil {
		t.Fatal("pixel limit")
	}
	for _, bad := range [][]byte{nil, MediaWAV(nil), MediaWAV([]byte{1}), MediaWAV(make([]byte, 6*48000))} {
		if _, err := p.inspect(t.Context(), mediaWAV, bad); err == nil {
			t.Fatal("invalid or overlong WAV")
		}
	}
}

func TestMediaPinnedTools(t *testing.T) {
	f, p, key := mediaFixture(t)
	for _, name := range []string{"ffmpeg", "ffprobe", "pdftotext"} {
		path := os.Getenv("LLMGW_TEST_" + strings.ToUpper(name))
		if path == "" {
			t.Skip("requires explicit trusted FFmpeg, ffprobe and pdftotext paths")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		p.Tools[name] = MediaTool{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pdf := `%PDF-1.4
1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj
2 0 obj << /Type /Pages /Kids [3 0 R 3 0 R] /Count 2 >> endobj
3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >> endobj
4 0 obj << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> endobj
5 0 obj << /Length 39 >> stream
BT /F1 12 Tf 20 80 Td (Example) Tj ET
endstream
endobj
trailer << /Size 6 /Root 1 0 R >>
%%EOF`
	pages, err := p.pages(ctx, mediaPDF, []byte(pdf))
	if err != nil || len(pages) != 2 || strings.TrimSpace(pages[1]) != "Example" {
		t.Fatalf("Poppler: %q %v", pages, err)
	}
	movie, err := p.tool(ctx, "ffmpeg", nil, "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=32x32:r=10", "-t", "1", "-c:v", "mpeg4", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "pipe:1")
	if err != nil {
		t.Fatal("movie fixture", err)
	}
	duration, err := p.inspect(ctx, mediaMP4, movie)
	if err != nil || duration < 0.9 || duration > 1.1 {
		t.Fatal("probe", duration, err)
	}
	frame, err := p.convert(ctx, &storedMedia{Info: MediaInfo{Type: mediaMP4}, Data: movie}, mediaPNG)
	if err != nil {
		t.Fatal("video preview", err)
	}
	if _, err = p.picture(frame, mediaPNG); err != nil {
		t.Fatal(err)
	}
	sound, err := p.convert(ctx, &storedMedia{Info: MediaInfo{Type: mediaWAV}, Data: MediaWAV(make([]byte, 48000))}, mediaWAV)
	if err != nil || len(sound) != 48044 {
		t.Fatal("PCM conversion", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Operation string
			Data      []byte
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			t.Error("worker input")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch in.Operation {
		case "movie":
			json.NewEncoder(w).Encode(mediaAnswer{Type: mediaMP4, Data: movie})
		case "music":
			json.NewEncoder(w).Encode(mediaAnswer{Type: mediaWAV, Data: sound})
		case "video":
			if !bytes.Equal(in.Data, movie) {
				t.Error("video input")
			}
			json.NewEncoder(w).Encode(mediaAnswer{Text: "red"})
		default:
			t.Error("wrong pool")
		}
	}))
	defer server.Close()
	for _, op := range []string{"music", "movie", "video"} {
		pool := mediaPool(op, server.URL)
		pool.Unit = "second"
		p.Pools[op] = pool
	}

	stop := f.start()
	for _, op := range []string{"music", "movie"} {
		var info MediaInfo
		result := f.media(key, "run", MediaRequest{Pool: op, Prompt: "example", Name: op}, 200)
		if json.Unmarshal([]byte(result), &info) != nil || info.Charge == nil || info.Charge.Quantity < 0.9 || info.Charge.EstimatedUSD != nil {
			t.Fatal("generation accounting")
		}
		if op == "movie" && !strings.Contains(f.media(key, "run", MediaRequest{ID: info.ID, Pool: "video", Prompt: "color?"}, 200), "red") {
			t.Fatal("video understanding")
		}
	}
	stop()

	pin := p.Tools["ffmpeg"]
	pin.SHA256 = strings.Repeat("0", 64)
	p.Tools["ffmpeg"] = pin
	if _, err = p.tool(ctx, "ffmpeg", nil, "-version"); err != errMediaTool {
		t.Fatal("tool pin ignored")
	}
}

func TestMediaPoolsAndTalk(t *testing.T) {
	f, p, alice := mediaFixture(t)
	var calls atomic.Int32
	picture := smallPNG(t)
	audio := MediaWAV(bytes.Repeat([]byte{23, 48}, 12000))
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/stt", "/edit":
			field := "file"
			want := audio
			if r.URL.Path == "/edit" {
				field, want = "image", picture
			}
			part, _, err := r.FormFile(field)
			if err != nil {
				t.Error(err)
				return
			}
			defer part.Close()
			data, err := io.ReadAll(part)
			if err != nil || !bytes.Equal(data, want) || r.FormValue("model") != "fixture" {
				t.Error("multipart shape")
			}
			if field == "file" {
				io.WriteString(w, `{"text":"recognized"}`)
				return
			}
			fallthrough
		case "/image":
			json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": picture}}})
		case "/vision":
			body, _ := io.ReadAll(r.Body)
			if !bytes.Contains(body, []byte("data:image/png;base64,")) {
				t.Error("vision request")
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"description"}}]}`)
		case "/tts":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["voice"] != "marin" || body["instructions"] != "Be brief." || body["response_format"] != "pcm" {
				t.Error("persona")
			}
			w.Header().Set("Content-Type", "audio/pcm")
			w.Write(audio[44:])
		case "/fail":
			w.WriteHeader(503)
		default:
			var body struct {
				Operation string
				Data      []byte
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Operation != "audio" || !bytes.Equal(audio, body.Data) {
				t.Error("worker payload")
			}
			json.NewEncoder(w).Encode(mediaAnswer{Text: r.URL.Path})
		}
	}))
	defer worker.Close()
	for name, op := range map[string]string{"stt": "transcribe", "tts": "speech", "edit": "edit", "image": "image", "vision": "vision"} {
		pool := mediaPool(op, worker.URL+"/"+name)
		pool.Protocol = "openai"
		pool.Unit = map[string]string{"stt": "second", "tts": "character", "image": "image", "edit": "image", "vision": "call"}[name]
		pool.USD = new(0.25)
		p.Pools[name] = pool
	}
	replicas := mediaPool("audio", worker.URL+"/first")
	replicas.Endpoints = append(replicas.Endpoints, worker.URL+"/second", worker.URL+"/fail")
	p.Pools["inspect"] = replicas
	p.Pools["cloud"] = mediaPool("image", "https://media.example.com/generate")
	f.config.AllowRemote = true
	f.start()
	f.media(alice, "run", MediaRequest{Pool: "cloud", Prompt: "test", Name: "x"}, 403)
	f.media(alice, "listen", MediaRequest{Pool: "stt", Data: audio}, 403)
	f.media(alice, "say", MediaRequest{Pool: "tts", Activated: true, Prompt: "hello", Persona: "missing"}, 422)
	if calls.Load() != 0 {
		t.Fatal("calls before consent")
	}
	heard := f.media(alice, "listen", MediaRequest{Pool: "stt", Activated: true, Data: audio}, 200)
	if !strings.Contains(heard, `"text":"recognized"`) || !strings.Contains(heard, `"estimated_usd":0.125`) {
		t.Fatal("STT pricing")
	}
	spoken := f.media(alice, "say", MediaRequest{Pool: "tts", Activated: true, Prompt: "a\u00e9", Persona: "reader"}, 200)
	if !strings.Contains(spoken, `"estimated_usd":0.5`) || !strings.Contains(spoken, base64.StdEncoding.EncodeToString(audio)) {
		t.Fatal("speech pricing/format")
	}
	if f.media(alice, "list", MediaRequest{}, 200) != "[]" {
		t.Fatal("Talk audio retained")
	}
	var img, clip MediaInfo
	if json.Unmarshal([]byte(f.media(alice, "run", MediaRequest{Pool: "image", Prompt: "draw", Name: "gen.png"}, 200)), &img) != nil || img.Charge.Unit != "image" {
		t.Fatal("image generation")
	}
	f.media(alice, "run", MediaRequest{Pool: "edit", Prompt: "edit", ID: img.ID, Name: "edit.png"}, 200)
	if !strings.Contains(f.media(alice, "run", MediaRequest{Pool: "vision", Prompt: "describe", ID: img.ID}, 200), "description") {
		t.Fatal("image understanding")
	}
	if json.Unmarshal([]byte(f.media(alice, "upload", MediaRequest{Type: mediaWAV, Name: "file.wav", Data: audio}, 200)), &clip) != nil {
		t.Fatal("audio file")
	}
	in := MediaRequest{ID: clip.ID, Pool: "inspect", Prompt: "analyze"}
	for _, part := range []string{"/first", "/second"} {
		if !strings.Contains(f.media(alice, "run", in, 200), part) {
			t.Fatal("replica rotation")
		}
	}
	before := calls.Load()
	f.media(alice, "run", in, 502)
	if calls.Load() != before+1 {
		t.Fatal("retried after submission")
	}
}

func TestMediaPredictions(t *testing.T) {
	var endpoint string
	polled, canceled := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/file" {
			if r.Header.Get("Authorization") != "" {
				t.Error("leaked key")
			}
			w.Header().Set("Content-Type", mediaWAV)
			w.Write(MediaWAV(make([]byte, 4800)))
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing prediction credential")
		}
		switch r.URL.Path {
		case "/predictions":
			var body struct {
				Version string
				Input   map[string]string
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Version != strings.Repeat("a", 64) {
				t.Error("model pin")
			}
			switch body.Input["prompt"] {
			case "wait":
				io.WriteString(w, `{"id":"task","status":"processing"}`)
			case "private":
				io.WriteString(w, `{"id":"task","status":"succeeded","output":"http://127.0.0.1:1/private"}`)
			default:
				fmt.Fprintf(w, `{"id":"task","status":"succeeded","output":[%q]}`, endpoint+"/file")
			}
		case "/predictions/task":
			close(polled)
			<-r.Context().Done()
		case "/predictions/task/cancel":
			close(canceled)
			io.WriteString(w, `{"id":"task","status":"canceled"}`)
		default:
			t.Error("unexpected prediction destination")
		}
	}))
	defer server.Close()
	endpoint = server.URL
	pool := mediaPool("music", server.URL+"/predictions")
	pool.Protocol, pool.Model = "replicate", strings.Repeat("a", 64)
	if err := pool.validate(); err != nil {
		t.Fatal(err)
	}
	client := mediaProvider{pool: pool, endpoint: pool.Endpoints[0], limit: 65536, key: "fixture"}
	if result, err := client.predict(t.Context(), "song"); err != nil || len(result.Data) != 4844 {
		t.Fatal("prediction", err)
	}
	if _, err := client.predict(t.Context(), "private"); err == nil {
		t.Fatal("unapproved output")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	go func() {
		select {
		case <-polled:
			cancel()
		case <-ctx.Done():
		}
	}()
	if _, err := client.predict(ctx, "wait"); err == nil {
		t.Fatal("cancel ignored")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("no cancellation")
	}
}

func TestTalkReviewedHandoff(t *testing.T) {
	f, _, key := mediaFixture(t)
	cfg := &f.config
	cfg.ListenerAccess.Users["alice"] = append(cfg.ListenerAccess.Users["alice"], scopeSessionDelegate, scopeSessionDetach, scopeSessionQueue)
	cfg.Sessions.MaxDetached, cfg.Sessions.MaxChildren = 1, 2
	cfg.Sessions.DetachedQueue = &DetachedQueuePolicy{MaxWaiting: 2, MaxPerOwner: 1}
	cfg.Agents = map[string]AgentProfile{
		"lead":   {Users: []string{"alice"}, Instructions: "private parent", Delegates: []string{"review"}},
		"review": {Users: []string{"alice"}, Instructions: "reviewer"},
	}
	started, release := make(chan string, 2), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || bytes.Contains(data, []byte("UklGR")) {
			t.Error("invalid handoff")
		}
		if strings.HasPrefix(r.URL.Path, "/classify/") {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}
		started <- string(data)
		select {
		case <-release:
			io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	cfg.Classification = workloadOnlyConfig().Classification
	cfg.Model("classifier").BaseURL = server.URL + "/classify"
	cfg.Model(DefaultName).BaseURL = server.URL
	f.start()
	create := func(body string) conversation {
		raw, _ := f.request(key, "POST", "/v1/sessions", body, "", 201)
		var session conversation
		if json.Unmarshal([]byte(raw), &session) != nil || session.ID == "" {
			t.Fatal("missing conversation")
		}
		return session
	}
	parent := create(string(planJSON(map[string]string{"agent": "lead", "agent_revision": cfg.Agents["lead"].revision()})))
	next := create("{}")
	in := MediaRequest{Session: parent.ID, Turn: "task", Revision: parent.Revision, Agent: "review", AgentRevision: "obsolete", Prompt: "reviewed transcript"}
	f.media(key, "delegate", in, 403)
	in.Activated = true
	f.media(key, "delegate", in, 403)
	in.AgentRevision = cfg.Agents["review"].revision()
	f.media(key, "delegate", in, 202)
	wait := func(want string) {
		t.Helper()
		select {
		case data := <-started:
			if !strings.Contains(data, want) || strings.Contains(data, "private parent") {
				t.Fatal("wrong task or hidden parent context")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing task")
		}
	}
	wait("reviewed transcript")
	in = MediaRequest{Session: next.ID, Revision: next.Revision, Turn: "long", Prompt: "queued text", Activated: true, Data: MediaWAV(make([]byte, 4800))}
	f.media(key, "queue", in, 403)
	in.Data = nil
	if !strings.Contains(f.media(key, "queue", in, 202), "queued") {
		t.Fatal("not enqueued")
	}
	close(release)
	wait("queued text")
}

func TestTalkProviderInterrupt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	observed := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				observed <- false
				return
			}
			var event struct{ Type string }
			if json.Unmarshal(data, &event) != nil {
				t.Error("event")
				return
			}
			switch event.Type {
			case "session.update":
				if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated"}`)); err != nil {
					t.Error(err)
					return
				}
			case "response.create":
				cancel()
			case "response.cancel":
				observed <- true
				return
			}
		}
	}))
	defer server.Close()
	client := mediaProvider{pool: mediaPool("realtime", server.URL), endpoint: server.URL, limit: 65536}
	if _, err := client.stream(ctx, make([]byte, 4800), nil, "reader", new(sessionTurn), func(TalkEvent) error { return nil }, time.Second); err == nil {
		t.Fatal("interruption not reported")
	}
	select {
	case ok := <-observed:
		if !ok {
			t.Fatal("socket closed without cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("missing response.cancel")
	}
}

func TestTalkRealtime(t *testing.T) {
	f, p, alice := mediaFixture(t)
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		n := connections.Add(1)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		send := func(data string) {
			if err := conn.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
				t.Error(err)
			}
		}
		var history []string
		var audio, committed bool
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			var event struct {
				Type  string
				Audio []byte
			}
			if json.Unmarshal(raw, &event) != nil {
				t.Error("malformed event")
				return
			}
			switch event.Type {
			case "session.update":
				if !bytes.Contains(raw, []byte(`"turn_detection":null`)) || r.URL.Query().Get("model") != "fixture" {
					t.Error("server gating or model")
				}
				send(`{"type":"session.updated"}`)
			case "conversation.item.create":
				history = append(history, string(raw))
			case "input_audio_buffer.append":
				audio = len(event.Audio) > 0
			case "input_audio_buffer.commit":
				committed = audio
			case "response.create":
				if !committed || n != 2 && len(history) != 0 || n == 2 && (len(history) != 2 || !strings.Contains(history[0], "spoken")) {
					t.Error("consent or gating")
				}
				send(`{"type":"response.output_audio.delta","delta":"AQIDBA=="}`)
				send(`{"type":"response.output_audio_transcript.delta","delta":"rep"}`)
				if n == 3 {
					return
				}
				send(`{"type":"response.output_audio_transcript.done","transcript":"reply"}`)
				send(`{"type":"response.done","response":{"status":"completed"}}`)
				send(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"spoken"}`)
				return
			}
		}
	}))
	defer server.Close()
	pool := mediaPool("realtime", server.URL)
	pool.Protocol = "openai"
	p.Pools["voice"] = pool
	f.start()
	body, _ := f.request(alice, "POST", "/v1/sessions", "{}", "", 201)
	var chat conversation
	if json.Unmarshal([]byte(body), &chat) != nil || chat.ID == "" {
		t.Fatal("chat")
	}
	in := MediaRequest{Session: chat.ID, Turn: "first", Revision: chat.Revision, Pool: "voice", Persona: "reader", Activated: true, Data: MediaWAV(make([]byte, 9600))}
	for i := range 3 {
		body = f.media(alice, "realtime", in, 200)
		if i == 2 {
			if !strings.Contains(body, "interrupted") || strings.Contains(body, `"event":"done"`) {
				t.Fatal("partial response committed")
			}
			break
		}
		if !strings.Contains(body, `"audio":"AQIDBA=="`) || !strings.Contains(body, `"event":"done"`) {
			t.Fatal("no streamed audio or completion", body)
		}
		body, _ = f.request(alice, "GET", "/v1/sessions/"+chat.ID, "", "", 200)
		if json.Unmarshal([]byte(body), &chat) != nil || len(chat.Turns) != i+1 || chat.Turns[i].User != "spoken" || chat.Turns[i].Assistant != "reply" {
			t.Fatal("unsynchronized exchange")
		}
		f.media(alice, "realtime", in, 412)
		in.Revision = chat.Revision
		f.media(alice, "realtime", in, 409)
		in.History = i == 0
		in.Turn = fmt.Sprintf("next%d", i)
	}
	if connections.Load() != 3 {
		t.Fatal("unexpected reconnect or replay")
	}
	if err := f.config.Sessions.access(f.options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
		if len(index.Media) != 0 || len(index.Sessions[chat.ID].Conversation.Turns) != 2 || bytes.Contains(planJSON(index), []byte("AQIDBA==")) || len(planJSON(index)) >= len(in.Data) {
			t.Fatal("retained audio or interrupted turn")
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
}
