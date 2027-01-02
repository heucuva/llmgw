package updates

type Artifact struct {
	File         string `json:"file"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	ExtensionAPI string `json:"extension_api,omitempty"`
}

func (a Artifact) valid(data []byte) bool {
	return int64(len(data)) == a.Size && digest(data) == a.SHA256
}
