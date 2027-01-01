package gateway

type extensionManifest struct {
	APIVersion   string `json:"api_version"`
	Name         string `json:"name"`
	Revision     uint64 `json:"revision"`
	Capability   string `json:"capability"`
	Description  string `json:"description"`
	ModuleSHA256 string `json:"module_sha256"`
}

type ExtensionPreview struct {
	Manifest       extensionManifest      `json:"manifest"`
	ManifestSHA256 string                 `json:"manifest_sha256"`
	Tools          map[string]ManagedTool `json:"tools"`
}
