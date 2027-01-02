package gateway

type ExtensionFeed struct {
	Directory string `json:"directory,omitempty"`
	URL       string `json:"url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}
