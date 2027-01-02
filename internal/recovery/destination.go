package recovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
)

var errObject = errors.New("recovery object is unavailable or failed authentication")

func verify(data, pass []byte) error {
	plain, err := apikey.OpenRecovery(data, pass)
	if err != nil {
		return errObject
	}
	defer clear(plain)
	instance, whole, err := Unpack(plain)
	if err != nil || !whole {
		return errObject
	}
	defer clear(instance.Core)
	if _, _, err := UnpackCore(instance.Core); err != nil {
		return errObject
	}

	return nil
}

func transfer(ctx context.Context, method, destination string, data []byte, transport http.RoundTripper) ([]byte, error) {
	u, err := url.Parse(destination)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("expected an explicit HTTPS object URL without credentials")
	}
	req, err := http.NewRequestWithContext(ctx, method, destination, bytes.NewReader(data))
	if err != nil {
		return nil, errObject
	}
	if method == "PUT" {
		req.Header.Set("If-None-Match", "*")
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	client := http.Client{Transport: transport, Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errObject
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errObject
	}
	if method == "PUT" {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxArchive+1))
	if err != nil || len(body) > MaxArchive {
		return nil, errObject
	}
	return body, nil
}

func Copy(ctx context.Context, source, target string, pass []byte, transport http.RoundTripper) (string, error) {
	var data []byte
	var err error
	if strings.Contains(source, "://") {
		if strings.Contains(target, "://") {
			return "", errObject
		}
		data, err = transfer(ctx, "GET", source, nil, transport)
	} else if File(source) == recoveryPresent {
		data, err = gateway.ReadLocalFile(source, MaxArchive)
	} else {
		return "", errObject
	}
	if err != nil || verify(data, pass) != nil {
		return "", errObject
	}
	id := Revision(data)
	if strings.Contains(target, "://") {
		if _, err := transfer(ctx, "PUT", target, data, transport); err != nil {
			return "", err
		}
		stored, err := transfer(ctx, "GET", target, nil, transport)
		if err != nil || !bytes.Equal(data, stored) {
			return "", errObject
		}
	} else {
		if Path(target, true) != recoveryPresent {
			return "", errObject
		}
		path := filepath.Join(target, id+".llmgw")
		if err := apikey.WriteRecoveryFile(path, data); err != nil {
			return "", err
		}
		stored, err := gateway.ReadLocalFile(path, MaxArchive)
		if err != nil || !bytes.Equal(data, stored) {
			return "", errObject
		}
	}
	return id, nil
}

type Retention struct {
	Revision string   `json:"revision"`
	Remove   []string `json:"remove"`
	Applied  bool     `json:"applied"`
}

func Prune(dir string, keep int, pass []byte, apply string) (Retention, error) {
	var report Retention
	if keep < 1 || Path(dir, true) != recoveryPresent {
		return report, errors.New("expected an absolute snapshot directory and positive keep count")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return report, err
	}
	type object struct {
		Name    string
		Written time.Time
	}
	var objects []object
	for _, entry := range entries {
		name := entry.Name()
		id, ok := strings.CutSuffix(name, ".llmgw")
		if !ok || len(id) != 64 {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return report, errObject
		}
		data, err := gateway.ReadLocalFile(filepath.Join(dir, name), MaxArchive)
		if err != nil || Revision(data) != id || verify(data, pass) != nil {
			return report, errObject
		}
		objects = append(objects, object{name, info.ModTime()})
	}
	slices.SortStableFunc(objects, func(a, b object) int { return b.Written.Compare(a.Written) })
	encoded, err := json.Marshal([]any{dir, keep, objects})
	if err != nil {
		return report, err
	}
	report.Revision = Revision(encoded)
	for _, entry := range objects[min(keep, len(objects)):] {
		report.Remove = append(report.Remove, entry.Name)
	}
	if apply == "" {
		return report, nil
	}
	if report.Revision != apply {
		return report, errors.New("retention preview changed")
	}
	for _, name := range report.Remove {
		path := filepath.Join(dir, name)
		current, err := gateway.ReadLocalFile(path, MaxArchive)
		if err != nil || Revision(current)+".llmgw" != name {
			return report, errObject
		}
		if err := os.Remove(path); err != nil {
			return report, err
		}
	}
	report.Applied = true
	return report, nil
}
