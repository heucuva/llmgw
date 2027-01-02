package updates

type Envelope struct {
	Message   []byte `json:"message"`
	Signature []byte `json:"signature"`
}
