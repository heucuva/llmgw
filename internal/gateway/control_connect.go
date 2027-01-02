package gateway

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type ControlConnect struct {
	Min    int `json:"minProtocol"`
	Max    int `json:"maxProtocol"`
	Client struct {
		ID       string `json:"id"`
		Mode     string `json:"mode"`
		Platform string `json:"platform"`
		Family   string `json:"deviceFamily,omitempty"`
		Version  string `json:"version"`
	} `json:"client"`
	Auth struct {
		Token string `json:"token,omitempty"`
	} `json:"auth"`
	Device DeviceProof `json:"device"`
	DeviceInvite
	Caps      []string `json:"caps,omitempty"`
	Locale    string   `json:"locale,omitempty"`
	UserAgent string   `json:"userAgent,omitempty"`
}

func (c ControlConnect) payload(binding string) string {
	fields := []string{"v3", c.Device.ID, c.Client.ID, c.Client.Mode, c.Role, strings.Join(c.Scopes, ","), strconv.FormatInt(c.Device.SignedAt, 10), c.Auth.Token, c.Device.Nonce, strings.ToLower(strings.TrimSpace(c.Client.Platform)), strings.ToLower(strings.TrimSpace(c.Client.Family))}
	if c.Role != "operator" {
		fields = append(fields, workDigest([]any{c.Min, c.Max, c.Commands, binding}))
	}
	return strings.Join(fields, "|")
}

func (c *ControlConnect) Sign(key ed25519.PrivateKey, nonce, binding string) {
	pub := key.Public().(ed25519.PublicKey)
	c.Device = DeviceProof{ID: fmt.Sprintf("%x", sha256.Sum256(pub)), PublicKey: base64.RawURLEncoding.EncodeToString(pub), Nonce: nonce, SignedAt: time.Now().UnixMilli()}
	c.Device.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(c.payload(binding))))
}
