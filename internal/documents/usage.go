package documents

type Usage struct {
	Documents  int   `json:"documents"`
	Bytes      int64 `json:"bytes"`
	Quota      int64 `json:"quota"`
	Persistent bool  `json:"persistent"`
}
