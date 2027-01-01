package workflow

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
	"github.com/heucuva/llmgw/internal/codec"
)

type edit struct {
	Path  string  `json:"path"`
	Old   string  `json:"old"`
	New   *string `json:"new"`
	patch *gitdiff.File
}

func parseEdits(text string) ([]edit, error) {
	text = strings.TrimLeft(text, " \t\r\n")
	if strings.HasPrefix(text, "```") && strings.HasSuffix(strings.TrimSpace(text), "```") {
		_, text, _ = strings.Cut(strings.TrimSuffix(strings.TrimSpace(text), "```"), "\n")
	}

	var edits []edit
	switch {
	case strings.HasPrefix(text, "["):
		if err := codec.Decode([]byte(text), &edits); err != nil {
			return nil, err
		}
	case strings.HasPrefix(text, "{"):
		var proposal struct {
			Edits []edit `json:"edits"`
		}
		if err := codec.Decode([]byte(text), &proposal); err != nil || proposal.Edits == nil {
			return nil, errors.New("expected a JSON edits array")
		}

		edits = proposal.Edits
	default:
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}

		patches, header, err := gitdiff.Parse(strings.NewReader(text))
		if err != nil || strings.TrimSpace(header) != "" || len(patches) == 0 {
			return nil, errors.New("expected a unified diff or JSON edits")
		}

		for _, patch := range patches {
			if patch.IsNew || patch.IsDelete || patch.IsCopy || patch.IsRename || patch.IsBinary || patch.OldName != patch.NewName ||
				patch.OldMode != patch.NewMode || len(patch.TextFragments) == 0 {
				return nil, errors.New("only existing text files can be patched")
			}

			edits = append(edits, edit{Path: patch.NewName, patch: patch})
		}
	}

	return edits, nil
}

type change struct {
	path          string
	mode          fs.FileMode
	before, after []byte
}

func checkPath(root *os.Root, name string) (fs.FileInfo, error) {
	if !filepath.IsLocal(name) || !fs.ValidPath(name) || strings.ContainsAny(name, `\:`) {
		return nil, errors.New("edit requires a project-relative path with forward slashes")
	}

	var part string
	var info fs.FileInfo
	for _, element := range strings.Split(name, "/") {
		normal := strings.ToLower(strings.TrimRight(element, " ."))
		if normal == ".git" || normal == ".llmgw" || normal == ".env" || strings.HasPrefix(normal, ".env.") ||
			strings.HasSuffix(normal, ".runs") || strings.HasSuffix(normal, ".vault") || strings.HasSuffix(normal, ".unlock") {
			return nil, errors.New("cannot edit repository or workflow metadata")
		}

		part = filepath.Join(part, element)
		var err error
		info, err = root.Lstat(part)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("missing or linked edit target %q", part)
		}
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", name)
	}

	return info, nil
}

func (change *change) replace(root *os.Root, before, after []byte) error {
	name := filepath.Join(filepath.Dir(change.path), ".llmgw-"+rand.Text())
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}

	defer root.Remove(name)
	_, err = file.Write(after)
	if err = errors.Join(err, file.Chmod(change.mode), file.Close()); err != nil {
		return err
	}

	info, err := checkPath(root, change.path)
	if err != nil || info.Size() != int64(len(before)) || info.Mode().Perm() != change.mode {
		return fmt.Errorf("edit conflict: %s", change.path)
	}

	current, err := root.ReadFile(change.path)
	if err != nil || !bytes.Equal(current, before) {
		return fmt.Errorf("file changed during workflow: %s", change.path)
	}

	return root.Rename(name, change.path)
}

func (plan *Plan) apply(step Step, text string, verify func() (string, error)) (string, error) {
	return plan.applyChecked(step, text, nil, verify)
}

func (plan *Plan) applyChecked(step Step, text string, review func([]*change) error, verify func() (string, error)) (string, error) {
	edits, err := parseEdits(text)
	if err != nil {
		return "", err
	}

	if len(edits) == 0 {
		return "No changes", nil
	}

	root, err := os.OpenRoot(plan.Directory)
	if err != nil {
		return "", err
	}

	defer root.Close()
	limit := int64(plan.runner.Runtime.ReplyBytes)
	byPath := make(map[string]*change)
	var changes []*change
	for _, edit := range edits {
		if scope := plan.Args["scope"]; plan.Name == Review && scope != "" {
			relative, err := filepath.Rel(scope, edit.Path)
			if err != nil || !filepath.IsLocal(relative) {
				return "", errors.New("edit outside review scope")
			}
		}

		file := byPath[edit.Path]
		if file == nil {
			info, err := checkPath(root, edit.Path)
			if err != nil {
				return "", err
			}

			if info.Size() > limit {
				return "", errors.New("edit set exceeds runtime.reply_bytes")
			}

			for _, path := range plan.runner.protected {
				if protected, err := os.Stat(path); err == nil && os.SameFile(info, protected) {
					return "", errors.New("cannot edit the active profile or vault files")
				}
			}

			original, err := root.ReadFile(edit.Path)
			if err != nil || !utf8.Valid(original) || bytes.IndexByte(original, 0) >= 0 {
				return "", fmt.Errorf("cannot read text file %s", edit.Path)
			}

			limit -= int64(len(original))
			file = &change{path: edit.Path, mode: info.Mode().Perm(), before: original, after: original}
			byPath[edit.Path] = file
			changes = append(changes, file)
		}

		if edit.patch != nil {
			var updated bytes.Buffer
			if err := gitdiff.Apply(&updated, bytes.NewReader(file.after), edit.patch); err != nil {
				return "", fmt.Errorf("patch %s: %w", file.path, err)
			}

			file.after = updated.Bytes()
		} else {
			if edit.New == nil || edit.Old == "" || bytes.Count(file.after, []byte(edit.Old)) != 1 {
				return "", fmt.Errorf("expected new and exactly one old match in %s", edit.Path)
			}

			file.after = bytes.Replace(file.after, []byte(edit.Old), []byte(*edit.New), 1)
		}

		if !utf8.Valid(file.after) || bytes.IndexByte(file.after, 0) >= 0 {
			return "", errors.New("edit result must be UTF-8 text")
		}
	}

	if step.ApprovalTTL > 0 {
		if review == nil {
			return "", errors.New("apply requires operator review")
		}

		if err := review(changes); err != nil {
			return "", err
		}
	}

	rollback := func(written int, cause error) error {
		for index := written - 1; index >= 0; index-- {
			file := changes[index]
			if err := file.replace(root, file.after, file.before); err != nil {
				cause = errors.Join(cause, fmt.Errorf("rollback incomplete: %w", err))
			}
		}

		return cause
	}
	for index, file := range changes {
		if err := file.replace(root, file.before, file.after); err != nil {
			return "", rollback(index, err)
		}
	}

	output, err := verify()
	if err != nil && (step.RollbackOnFailure == nil || *step.RollbackOnFailure) {
		return output, rollback(len(changes), fmt.Errorf("verification failed: %w", err))
	}

	return fmt.Sprintf("Applied %d file(s)\n%s", len(changes), output), err
}
