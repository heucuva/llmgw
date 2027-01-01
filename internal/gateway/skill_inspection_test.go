package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSkillInspection(t *testing.T) {
	const base = "---\nname: check-data\ndescription: Check data.\n"
	const body = "---\nPrivate instructions [file](missing.md)\n---\n"
	dir := filepath.Join(t.TempDir(), "check-data")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "SKILL.md")
	write := func(text string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}

		digest := sha256.Sum256([]byte(text))
		return hex.EncodeToString(digest[:])
	}

	text := strings.ReplaceAll(base+"license: Private.txt\nmetadata: {author: Private}\n"+body, "\n", "\r\n")
	pin := write(text)
	for _, checksum := range []string{"", strings.ToUpper(pin)} {
		report, err := InspectSkill(path, checksum, int64(len(text)))
		if err != nil || report.Name != "check-data" || report.Description != "Check data." || report.Bytes != len(text) || report.SHA256 != pin {
			t.Fatal("incorrect offline report", err)
		}

		if len(report.Unsupported) != 0 || len(report.Unchecked) != 0 {
			t.Fatal("unexpected compatibility findings")
		}
	}

	if _, err := InspectSkill(path, "", int64(len(text)-1)); err == nil {
		t.Fatal("ignored size limit")
	}

	const limit = 4096
	write(base + "compatibility: Private\nallowed-tools: Private\nmetadata: {vendor: {run: Private}, tag: Private}\nextra: Private\n" + body)
	report, err := InspectSkill(path, "", limit)
	if err != nil || !slices.Equal(report.Unsupported, []string{"extra", "metadata.vendor"}) || !slices.Equal(report.Unchecked, []string{"allowed-tools", "compatibility"}) {
		t.Fatal("incorrect metadata compatibility report", err)
	}

	encoded, err := json.Marshal(report)
	if err != nil || strings.Contains(string(encoded), "Private") {
		t.Fatal("report included private field or instruction text")
	}

	for _, invalid := range []string{
		"name: check-data\n" + body, base, base + "---\n  ", base + body + "\xff", base + body + "\x00",
		"---\nname: check-data\n" + body, "---\ndescription: Text\n" + body,
		strings.Replace(base, "check-data", "other", 1) + body,
		strings.Replace(base, "Check data.", strings.Repeat("a", 1025), 1) + body,
		base + "name: check-data\n" + body, base + "license: [Private]\n" + body,
		base + "metadata: {test: abc, test: def}\n" + body, base + "metadata: {version: 1}\n" + body,
		base + "compatibility: " + strings.Repeat("x", 501) + "\n" + body,
		base + "allowed-tools: true\n" + body, base + "<<: {other: private}\n" + body,
		base + "extra: &ref Private\ncopy: *ref\n" + body, base + "...\n--- # second\nextra: Private\n" + body,
	} {
		write(invalid)
		if result, err := InspectSkill(path, "", limit); err == nil || result != nil {
			t.Fatalf("unexpected acceptance: %q", invalid)
		}
	}

	write("not YAML")
	if _, err := InspectSkill(path, pin, limit); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal("pin was not verified before parsing", err)
	}
}
