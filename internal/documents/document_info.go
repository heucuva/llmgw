package documents

import (
	"time"
)

type DocumentInfo struct {
	ID         string `json:"-"`
	Owner      string `json:"-"`
	Bytes      int64
	Accessed   time.Time
	Expires    time.Time
	Checkpoint bool
	Claimed    bool
	Consumed   bool
}
