package service

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceIsolation(t *testing.T) {
	dir := t.TempDir()
	s, err := New(filepath.Join(dir, "gateway binary"), filepath.Join(dir, "A&B $x %h.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := New(s.Executable, filepath.Join(dir, "another.yaml"))
	if err != nil || other.Name == s.Name {
		t.Fatal("profile collision")
	}
	unit, err := s.Unit("linux")
	if err != nil || !strings.Contains(unit, "$$x %%h") {
		t.Fatal("unescaped systemd expansion")
	}
	plist, err := s.Unit("darwin")
	var decoded struct {
		Dict struct {
			Args []string `xml:"array>string"`
		} `xml:"dict"`
	}
	if err != nil || xml.Unmarshal([]byte(plist), &decoded) != nil || len(decoded.Dict.Args) != 4 || decoded.Dict.Args[3] != s.Profile {
		t.Fatal("invalid launchd arguments")
	}
	path := filepath.Join(dir, "unit")
	if err := s.Register(path, unit, false); err != nil {
		t.Fatal(err)
	}
	if s.Register(path, plist, false) == nil || s.Register(path, plist, true) == nil {
		t.Fatal("conflicting unit replaced")
	}
	if err := s.Register(path, unit, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unit retained")
	}
}
