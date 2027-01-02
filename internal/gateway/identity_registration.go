package gateway

type IdentityRegistration struct {
	Sender  IdentitySender `json:"sender"`
	User    string         `json:"user"`
	Bridge  string         `json:"bridge"`
	KeyName string         `json:"key_name"`
	Profile string         `json:"profile"`
}
