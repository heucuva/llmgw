package gateway

type LocalRuntimeStatus struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Running   bool   `json:"running"`
	Healthy   bool   `json:"healthy"`
	Verified  bool   `json:"verified"`
	Loaded    bool   `json:"loaded"`
	Fits      bool   `json:"fits"`
	Memory    int64  `json:"memory_bytes"`
	Headroom  int64  `json:"headroom_bytes"`
	GGUFBytes int64  `json:"gguf_bytes,omitempty"`
}
