package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
)

func main() {
	if err := generate(); err != nil {
		log.Fatal(err)
	}
}

func generate() error {
	vendor, err := os.MkdirTemp("", "llmgw-notices-*")
	if err != nil {
		return err
	}

	defer os.RemoveAll(vendor)
	cmd := exec.Command("go", "mod", "vendor", "-o", vendor)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}

	var notices bytes.Buffer
	include := func(source fs.FS, name, label string) error {
		text, err := fs.ReadFile(source, name)
		if err != nil {
			return err
		}

		fmt.Fprintf(&notices, "=== %s ===\n\n", label)
		notices.Write(text)
		notices.WriteString("\n\n")
		return nil
	}

	for _, name := range []string{"LICENSE", "PATENTS"} {
		if err := include(os.DirFS(runtime.GOROOT()), name, runtime.Version()+"/"+name); err != nil {
			return err
		}
	}

	modules := os.DirFS(vendor)
	err = fs.WalkDir(modules, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		base := strings.TrimSuffix(entry.Name(), path.Ext(entry.Name()))
		switch strings.ToUpper(base) {
		case "LICENSE", "LICENCE", "COPYING", "COPYRIGHT", "NOTICE", "PATENTS":
			return include(modules, name, name)
		}

		return nil
	})
	if err != nil {
		return err
	}

	const outputDir = "build/out"
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return err
	}

	return os.WriteFile(outputDir+"/go-notices.txt", notices.Bytes(), 0644)
}
