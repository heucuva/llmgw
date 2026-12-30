**Plan:** {{or .Goal "Continue the requested work."}}

**Progress:**{{if .Lookups}}
- Checked saved work for relevant context.{{end}}{{if .ReturnedTools}}
- Received results from: {{.ReturnedTools}}.{{end}}{{range .Completed}}
- Completed: {{or . "delegated analysis"}}{{else}}{{if not (or .Lookups .ReturnedTools)}}
- The plan is saved. No completed steps yet.{{end}}{{end}}{{if .Reason}}

**Paused:** {{.Reason}}{{end}}

{{if .Blocked}}**Outstanding:** {{.Blocked}} blocked task(s). Resume to retry unfinished work.{{else if and (not .Reason) .Completed}}**Next:** Verify the completed work against the request and resolve any remaining gaps.{{else}}**Next:** Review the collected context and identify the work still needed.{{end}}

{{.ResumeHint}}