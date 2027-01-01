// Package checkedfile confines local edits to existing, reviewed text files.
package checkedfile

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func Valid(path string) bool {
	if !filepath.IsLocal(path) || !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\:\x00") {
		return false
	}

	for element := range strings.SplitSeq(path, "/") {
		normal := strings.ToLower(strings.TrimRight(element, " ."))
		if normal == "" || normal == ".git" || normal == ".llmgw" || normal == ".env" || strings.HasPrefix(normal, ".env.") ||
			strings.HasSuffix(normal, ".runs") || strings.HasSuffix(normal, ".vault") || strings.HasSuffix(normal, ".unlock") {
			return false
		}
	}

	return true
}

func Check(root *os.Root, path string) (fs.FileInfo, error) {
	if !Valid(path) {
		return nil, errors.New("edit requires a project-relative path outside repository or workflow metadata")
	}

	var part string
	var info fs.FileInfo
	for element := range strings.SplitSeq(path, "/") {
		part = filepath.Join(part, element)
		var err error
		info, err = root.Lstat(part)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("missing or linked edit target %q", part)
		}
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}

	return info, nil
}

func Replace(root *os.Root, path string, mode fs.FileMode, before, after []byte) error {
	if _, err := Check(root, path); err != nil {
		return err
	}

	name := filepath.Join(filepath.Dir(path), ".llmgw-"+rand.Text())
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}

	defer root.Remove(name)
	_, err = file.Write(after)
	if err = errors.Join(err, file.Chmod(mode), file.Close()); err != nil {
		return err
	}

	info, err := Check(root, path)
	if err != nil || info.Size() != int64(len(before)) || info.Mode().Perm() != mode {
		return fmt.Errorf("edit conflict: %s", path)
	}

	source, err := root.Open(path)
	if err != nil {
		return err
	}

	current, err := io.ReadAll(io.LimitReader(source, int64(len(before))+1))
	if err = errors.Join(err, source.Close()); err != nil || !bytes.Equal(current, before) {
		return fmt.Errorf("file changed during workflow: %s", path)
	}

	return root.Rename(name, path)
}
