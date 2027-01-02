package toolmenu

// Family lists interchangeable tools in preference order. Also names
// supporting capabilities, not additional aliases of the same operation.
type Family struct {
	Name     string   `json:"name"`
	Tools    []string `json:"tools"`
	Keywords []string `json:"keywords,omitempty"`
	Roles    []string `json:"roles,omitempty"`
	Also     []string `json:"also,omitempty"`
}

func defaults() []Family {
	return []Family{
		{
			Name:     "edit",
			Tools:    []string{"apply_patch", "applyPatch", "replace_string_in_file", "edit_file", "editFile", "edit", "write_file", "write"},
			Keywords: []string{"edit", "patch", "fix", "change", "update", "implement", "implementation", "refactor", "convert", "conversion", "migrate", "port", "rename", "rewrite"},
			Roles:    []string{"implementation"}, Also: []string{"read", "search"},
		},
		{
			Name:     "test",
			Tools:    []string{"runTests", "run_tests", "test", "run_in_terminal", "runInTerminal", "shell", "bash"},
			Keywords: []string{"test", "tests", "verify", "verification", "regression"},
			Roles:    []string{"testing", "verification"},
			Also:     []string{"diagnostics"},
		},
		{
			Name:     "diagnostics",
			Tools:    []string{"get_errors", "getErrors", "problems", "diagnostics", "testFailure"},
			Keywords: []string{"error", "errors", "bug", "diagnose", "debug", "failing", "failure"},
		},
		{
			Name:     "search",
			Tools:    []string{"grep_search", "rg", "grep", "search_workspace", "semantic_search", "codebase", "search", "file_search", "find_files"},
			Keywords: []string{"find", "search", "locate", "codebase", "investigate", "references"},
			Roles:    []string{"research", "review"},
			Also:     []string{"read"},
		},
		{
			Name:     "read",
			Tools:    []string{"read_file", "readFile", "view", "read", "get_file_contents"},
			Keywords: []string{"read", "inspect", "review", "file", "files", "code", "source", "diff"},
		},
		{
			Name:     "create",
			Tools:    []string{"create_file", "createFile", "write_file", "apply_patch", "write"},
			Keywords: []string{"create", "new file", "add file"},
		},
		{
			Name:     "list",
			Tools:    []string{"list_dir", "list_directory", "ls", "glob", "file_search"},
			Keywords: []string{"directory", "folder", "list files", "tree"},
		},
		{
			Name:     "terminal",
			Tools:    []string{"run_in_terminal", "runInTerminal", "run_command", "shell", "bash", "powershell", "terminal"},
			Keywords: []string{"terminal", "command", "shell", "build", "compile", "install", "commit", "powershell", "bash"},
		},
		{
			Name:     "web",
			Tools:    []string{"web_search", "search_web", "webSearch", "web_fetch", "fetch_webpage", "fetch"},
			Keywords: []string{"web", "online", "internet", "website", "research"},
		},
		{
			Name:     "fetch",
			Tools:    []string{"web_fetch", "fetch_webpage", "fetch", "openBrowserPage"},
			Keywords: []string{"http", "https", "fetch", "url"},
		},
	}
}
