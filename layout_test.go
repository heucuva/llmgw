package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Parse source directly so platform-specific declarations are checked on every host.
func TestExportedStructLayout(t *testing.T) {
	files := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		name := entry.Name()
		if path != "." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "vendor" || name == "testdata") {
			if entry.IsDir() {
				return filepath.SkipDir
			}

			return nil
		}

		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return err
		}

		if ast.IsGenerated(file) {
			return nil
		}

		var first string
		for _, decl := range file.Decls {
			group, ok := decl.(*ast.GenDecl)
			if !ok || group.Tok != token.TYPE {
				continue
			}

			for _, spec := range group.Specs {
				typ := spec.(*ast.TypeSpec)
				if _, ok := ast.Unparen(typ.Type).(*ast.StructType); !ok || !typ.Name.IsExported() {
					continue
				}

				if first != "" {
					t.Errorf("%s: move %s to its own file; this file already declares %s", files.Position(typ.Pos()), typ.Name, first)
				} else {
					first = typ.Name.Name
				}
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
