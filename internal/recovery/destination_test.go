package recovery

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
)

func TestOffsiteAndRetention(t *testing.T) {
	pass := []byte("disposable archive pass")
	profile, err := gateway.DefaultConfig().ProfileJSON()
	if err != nil {
		t.Fatal(err)
	}
	core := binary.LittleEndian.AppendUint32([]byte{0}, uint32(len(profile)))
	core = append(core, profile...)
	core = append(core, make([]byte, 4*(len(Slots(0))-1))...)
	plain, _, err := Pack(core, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, mount := t.TempDir(), t.TempDir()
	invalid, _, err := Pack([]byte{255}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := apikey.SealRecovery(invalid, pass)
	if err != nil || verify(sealed, pass) == nil {
		t.Fatal("accepted incompatible instance", err)
	}
	var mu sync.Mutex
	var object []byte
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "PUT" {
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("no overwrite protection")
			}
			body, err := io.ReadAll(r.Body)
			if err != nil || bytes.Contains(body, profile) {
				t.Error("unencrypted upload")
			}
			object = body
			return
		}
		w.Write(object)
	}))
	defer server.Close()
	for range 2 {
		sealed, err := apikey.SealRecovery(plain, pass)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, Revision(sealed))
		if err := os.WriteFile(path, sealed, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Copy(t.Context(), path, server.URL, pass, server.Client().Transport); err != nil {
			t.Fatal(err)
		}
		if _, err := Copy(t.Context(), server.URL, mount, pass, server.Client().Transport); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := Prune(mount, 1, pass, "")
	if err != nil || len(plan.Remove) != 1 {
		t.Fatal(plan, err)
	}
	if _, err := Prune(mount, 1, pass, "stale"); err == nil {
		t.Fatal("allowed stale removal")
	}
	if _, err := Prune(mount, 1, pass, plan.Revision); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(mount); err != nil || len(files) != 1 {
		t.Fatal("incorrect retention")
	}
}
