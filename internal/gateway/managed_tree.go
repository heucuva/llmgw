package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/checkedfile"
)

var (
	errManagedConflict = errors.New("worktree or publication target changed")
	errManagedRollback = errors.New("verification failed; rollback incomplete, inspect target")
	errManagedVerify   = errors.New("verification failed; original restored")
)

type treeFile struct {
	Base string      `json:"base"`
	Mode fs.FileMode `json:"mode"`
	Edit *string     `json:"edit,omitempty"`
}

func (file treeFile) text() string {
	if file.Edit != nil {
		return *file.Edit
	}

	return file.Base
}

type managedTree struct {
	Owner    string              `json:"owner"`
	User     string              `json:"user"`
	Project  string              `json:"project"`
	Binding  string              `json:"binding"`
	Revision string              `json:"revision"`
	Files    map[string]treeFile `json:"files"`
}

func (index *sessionIndex) validTrees() bool {
	if index.Trees == nil {
		index.Trees = make(map[string]*managedTree)
	}

	for id, tree := range index.Trees {
		if tree == nil || !apikey.ValidName(id) || !apikey.ValidName(tree.Owner) || !apikey.ValidName(tree.User) ||
			!routeName.MatchString(tree.Project) || tree.Binding == "" || !apikey.ValidName(tree.Revision) || len(tree.Files) == 0 {
			return false
		}

		for name, file := range tree.Files {
			if !routeName.MatchString(name) || file.Mode != file.Mode.Perm() || strings.ContainsRune(file.Base+file.text(), 0) {
				return false
			}
		}
	}

	return true
}

func (project TreeProject) open() (*os.Root, error) {
	info, err := os.Lstat(project.Root)
	if err != nil || !info.IsDir() {
		return nil, errToolMissing
	}

	root, err := os.OpenRoot(project.Root)
	if err != nil {
		return nil, errToolMissing
	}

	return root, nil
}

func snapshotFile(root *os.Root, path string, remaining int64) (treeFile, error) {
	info, err := checkedfile.Check(root, path)
	if err != nil {
		return treeFile{}, errToolMissing
	}

	if info.Size() > remaining {
		return treeFile{}, errManagedSize
	}

	file, err := root.Open(path)
	if err != nil {
		return treeFile{}, errToolMissing
	}

	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, remaining+1))
	defer clear(data)
	text := string(data)
	if err != nil || !utf8.Valid(data) || strings.ContainsRune(text, 0) || memorySecret(text) {
		return treeFile{}, errToolMissing
	}

	if int64(len(text)) > remaining {
		return treeFile{}, errManagedSize
	}

	return treeFile{Base: text, Mode: info.Mode().Perm()}, nil
}

func (tree *managedTree) fits(policy *WorktreePolicy) bool {
	remaining := int64(policy.MaxBytes)
	for _, file := range tree.Files {
		remaining -= int64(len(file.Base))
		if file.Edit != nil {
			remaining -= int64(len(*file.Edit))
		}
	}

	return remaining >= 0
}

type treeOperation struct {
	tree      *managedTree
	id, alias string
	previous  string
	mounts    map[string]string
}

func (handler *Handler) prepareTree(ctx context.Context, entry apikey.Entry, tool ManagedTool, args map[string]string) (*treeOperation, error) {
	policy := handler.tools.policy.Worktrees
	project := policy.Projects[tool.Project]
	op := &treeOperation{id: args["tree"], alias: args["file"]}
	err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if tool.Kind == treeOpen {
			op.id = rand.Text()
			op.tree = &managedTree{Owner: owner, User: entry.Username, Project: tool.Project, Binding: workDigest(project), Revision: rand.Text(), Files: make(map[string]treeFile)}
			return false, nil
		}

		tree := index.Trees[op.id]
		if tree == nil || tree.User != entry.Username || tree.Owner != owner || tree.Project != tool.Project {
			return false, errToolMissing
		}

		if tool.Kind != treeDrop && (tree.Binding != workDigest(project) || !tree.fits(policy)) {
			return false, errManagedConflict
		}

		if alias, ok := args["file"]; ok && project.Files[alias] == "" {
			return false, errToolMissing
		}

		op.tree = tree
		return false, nil
	})
	if err != nil {
		return nil, err
	}

	if tool.Kind == treeOpen {
		root, err := project.open()
		if err != nil {
			return nil, err
		}

		defer root.Close()
		remaining := int64(policy.MaxBytes)
		for alias, path := range project.Files {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			file, err := snapshotFile(root, path, remaining)
			if err != nil {
				return nil, err
			}

			op.tree.Files[alias] = file
			remaining -= int64(len(file.Base))
		}
	}

	if cmd := tool.Command; cmd != nil {
		op.mounts = make(map[string]string)
		for _, alias := range cmd.Mounts {
			op.mounts[alias] = op.tree.Files[alias].text()
		}
	}

	file := op.tree.Files[op.alias]
	op.previous = file.text()
	switch tool.Kind {
	case treePatch, treeWrite:
		text := args["text"]
		if tool.Kind == treePatch {
			if args["old"] == "" || strings.Count(file.text(), args["old"]) != 1 {
				return nil, errManagedConflict
			}

			text = strings.Replace(file.text(), args["old"], text, 1)
		}

		if strings.ContainsRune(text, 0) || memorySecret(text) {
			return nil, errWorkInput
		}

		file.Edit = &text
		if text == file.Base {
			file.Edit = nil
		}

		op.tree.Files[op.alias] = file
		if !op.tree.fits(policy) {
			return nil, errManagedSize
		}
	case treePublish:
		if file.Edit == nil {
			return nil, errManagedConflict
		}

		root, err := project.open()
		if err != nil {
			return nil, err
		}

		defer root.Close()
		current, err := snapshotFile(root, project.Files[op.alias], int64(policy.MaxBytes))
		if err != nil || current.Base != file.Base || current.Mode != file.Mode {
			return nil, errManagedConflict
		}
	}

	return op, nil
}

func (op *treeOperation) preview(tool ManagedTool, args map[string]string) string {
	preview := map[string]any{"args": args, "project": tool.Project}
	if tool.Kind != treeOpen {
		preview["revision"] = op.tree.Revision
	}

	if op.alias != "" {
		file := op.tree.Files[op.alias]
		preview["before"], preview["after"] = op.previous, file.text()
		if tool.Kind == treePublish || tool.Kind == treeDiff {
			preview["before"] = file.Base
		}

		preview["mode"] = file.Mode
		if tool.Verify != "" {
			preview["verify"] = tool.Verify
		}
	}

	if op.mounts != nil {
		preview["mounts"] = op.mounts
	}

	return string(planJSON(preview))
}

func (handler *Handler) executeTree(ctx context.Context, entry apikey.Entry, call managedCall, tool ManagedTool, op *treeOperation) (string, error) {
	tree := op.tree
	file := tree.Files[op.alias]
	switch tool.Kind {
	case treeRead:
		return file.text(), nil
	case treeDiff:
		return string(planJSON(map[string]string{"before": file.Base, "after": file.text()})), nil
	case treeSearch:
		if call.Args["query"] == "" {
			return "", errWorkInput
		}

		var matches []string
		for _, alias := range slices.Sorted(maps.Keys(tree.Files)) {
			if strings.Contains(tree.Files[alias].text(), call.Args["query"]) {
				matches = append(matches, alias)
			}
		}

		return strings.Join(matches, "\n"), nil
	}

	policy := handler.tools.policy.Worktrees
	if tool.Kind == treePublish {
		project := policy.Projects[tree.Project]
		root, err := project.open()
		if err != nil {
			return "", err
		}

		defer root.Close()
		path := project.Files[op.alias]
		before, after := []byte(file.Base), []byte(file.text())
		if ctx.Err() != nil || checkedfile.Replace(root, path, file.Mode, before, after) != nil {
			return "", errManagedConflict
		}

		if tool.Verify != "" {
			_, truncated, err := handler.tools.invoke(ctx, tool.Verify, entry.Username, file.text())
			if err != nil || truncated {
				if checkedfile.Replace(root, path, file.Mode, after, before) != nil {
					return "", errManagedRollback
				}

				return "", errManagedVerify
			}
		}

		tree.Files[op.alias] = treeFile{Base: file.text(), Mode: file.Mode}
	}

	err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if owner != tree.Owner {
			return false, errWorkDenied
		}

		current := index.Trees[op.id]
		if tool.Kind == treeOpen {
			count := 0
			for _, other := range index.Trees {
				if other.Owner == owner {
					count++
				}
			}

			if count >= policy.MaxTrees || current != nil {
				return false, errWorkFull
			}
		} else if current == nil || current.Revision != tree.Revision {
			return false, errManagedConflict
		}

		if tool.Kind == treeDrop {
			delete(index.Trees, op.id)
		} else {
			tree.Revision = rand.Text()
			index.Trees[op.id] = tree
		}

		return true, nil
	})
	return op.id, err
}
