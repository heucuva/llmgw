package extension

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
)

type Package struct {
	Manifest  Manifest `json:"manifest"`
	Module    []byte   `json:"module,omitempty"`
	Signature []byte   `json:"signature"`
}

func (p Package) Verify(key ed25519.PublicKey) error {
	if err := p.Manifest.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(p.Manifest)
	if err != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, data, p.Signature) {
		return errors.New("untrusted extension publisher or signature")
	}

	if Native(p.Manifest.Capability) {
		if len(p.Module) != 0 {
			return errors.New("service packages may not contain executables")
		}
	} else if len(p.Module) == 0 || Digest(p.Module) != p.Manifest.Digest {
		return errors.New("extension module does not match its manifest")
	}

	return nil
}
