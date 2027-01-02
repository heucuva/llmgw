package gateway

type WorkspaceFile struct {
	Path           string `json:"path"`
	GuidanceSHA256 string `json:"guidance_sha256,omitempty"`
}
