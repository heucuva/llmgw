package gateway

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/heucuva/llmgw/extension"
)

const hubLimit = 4_000_000

type HubArtifact struct {
	Family      string
	Name        string
	Version     string
	DisplayName string
	Changelog   string
	SHA256      string
}

var hubVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
var hubName = regexp.MustCompile(`^(@[a-z0-9-]+/)?[a-z0-9]+(-[a-z0-9]+)*$`)

func (a HubArtifact) validate(data []byte) error {
	if !hubName.MatchString(a.Name) || !hubVersion.MatchString(a.Version) || len(data) > hubLimit ||
		extension.Digest(data) != a.SHA256 {
		return errors.New("expected a versioned artifact matching the reviewed SHA-256")
	}
	if a.Family == "skill" {
		if strings.Contains(a.Name, "/") {
			return errors.New("expected an unscoped skill slug")
		}
		report, err := inspectSkillBytes(filepath.Join(a.Name, skillFilename), a.SHA256, data)
		if err != nil || len(report.Unsupported)+len(report.Unchecked) > 0 {
			return errors.New("only standalone instruction skills are supported")
		}
		return nil
	}
	if a.Family != "template" {
		return errors.New("unsupported artifact family")
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer reader.Close()
	plain, err := io.ReadAll(io.LimitReader(reader, hubLimit+1))
	if err != nil || len(plain) > hubLimit {
		return errors.New("invalid or oversized template")
	}
	stream := bytes.NewReader(plain)
	archive := tar.NewReader(stream)
	parts := map[string][]byte{}
	for {
		file, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil || file.Typeflag != tar.TypeReg || file.Mode&0111 != 0 || parts[file.Name] != nil ||
			file.Name != "package/package.json" && file.Name != "package/CLAW.md" {
			return errors.New("only inert two-file templates are supported")
		}
		parts[file.Name], err = io.ReadAll(archive)
		if err != nil {
			return err
		}
	}
	if len(bytes.Trim(plain[len(plain)-stream.Len():], "\x00")) != 0 {
		return errors.New("unexpected trailing archive content")
	}
	var meta struct {
		Name     string `json:"name"`
		Version  string `json:"version"`
		OpenClaw struct {
			Template string `json:"template"`
		} `json:"openclaw"`
	}
	if jsonv2.Unmarshal(parts["package/package.json"], &meta, jsonv2.RejectUnknownMembers(true)) != nil ||
		meta.Name != a.Name || meta.Version != a.Version || meta.OpenClaw.Template != "CLAW.md" {
		return errors.New("unexpected template package metadata")
	}
	fields, err := skillFrontmatter(parts["package/CLAW.md"])
	if err != nil || len(fields) != 2 || fields["schemaVersion"] == nil || fields["schemaVersion"].Value != "1" || fields["agent"] == nil {
		return errors.New("expected schemaVersion 1 and a prompt-only agent")
	}
	agent, err := skillMapping(fields["agent"])
	if err != nil || len(agent) != 3 {
		return errors.New("invalid template agent")
	}
	for _, key := range []string{"id", "name", "description"} {
		if node := agent[key]; node == nil || node.ShortTag() != "!!str" || strings.TrimSpace(node.Value) == "" {
			return errors.New("invalid template agent field")
		}
	}
	return nil
}

func (a HubArtifact) ClawHub(ctx context.Context, action, query, token string, data []byte) ([]byte, error) {
	return a.exchange(ctx, "https://clawhub.ai", action, query, token, data)
}

func (a HubArtifact) exchange(ctx context.Context, base, action, query, token string, data []byte) ([]byte, error) {
	if a.Family != "skill" && a.Family != "template" {
		return nil, errors.New("only skills and prompt-only templates are supported")
	}
	method, path := http.MethodGet, "/api/v1/"
	var body bytes.Buffer
	var contentType string
	switch action {
	case "search":
		if strings.TrimSpace(query) == "" {
			return nil, errors.New("a search query is required")
		}
		path += "packages/search?family=" + a.Family + "&q=" + url.QueryEscape(query)
	case "import":
		if !hubName.MatchString(a.Name) || !hubVersion.MatchString(a.Version) || !runtimeDigest.MatchString(a.SHA256) {
			return nil, errors.New("expected exact name, version and digest")
		}
		if a.Family == "template" {
			path += "packages/" + url.PathEscape(a.Name) + "/versions/" + a.Version + "/artifact/download"
		} else {
			path += "skills/" + url.PathEscape(a.Name) + "/file?path=SKILL.md&version=" + a.Version
		}
	case "publish":
		if token == "" || a.DisplayName == "" || a.Changelog == "" {
			return nil, errors.New("publication requires credentials, display name and changelog")
		}
		if err := a.validate(data); err != nil {
			return nil, err
		}
		method = http.MethodPost
		writer := multipart.NewWriter(&body)
		payload := map[string]any{"version": a.Version, "displayName": a.DisplayName, "changelog": a.Changelog, "tags": []string{"latest"}}
		field, name := "files", skillFilename
		if a.Family == "template" {
			path += "packages"
			field, name = "clawpack", "template.tgz"
			payload["family"], payload["name"], payload["expectedArtifactSha256"] = a.Family, a.Name, a.SHA256
		} else {
			path += "skills"
			payload["slug"] = a.Name
		}
		if err := writer.WriteField("payload", string(planJSON(payload))); err != nil {
			return nil, err
		}
		part, err := writer.CreateFormFile(field, name)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(data); err != nil {
			return nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		if body.Len() > hubLimit {
			return nil, errors.New("publication exceeds direct multipart limit")
		}
		contentType = writer.FormDataContentType()
	default:
		return nil, errors.New("unknown ClawHub action")
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, &body)
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("ClawHub returned HTTP %d", response.StatusCode)
	}
	result, err := io.ReadAll(io.LimitReader(response.Body, hubLimit+1))
	if err != nil || len(result) > hubLimit {
		return nil, errors.New("invalid or oversized ClawHub reply")
	}
	if action == "import" {
		if err := a.validate(result); err != nil {
			return nil, err
		}
	} else if !json.Valid(result) {
		return nil, errors.New("invalid ClawHub response")
	}
	return result, nil
}
