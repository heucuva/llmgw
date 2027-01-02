package apikey

import (
	"bytes"
	"crypto/rand"
	"errors"
)

const recoveryPurpose = "llmgw/core-recovery/v1"

// Recovery uses a separate passphrase, never a key from a vault in the archive.
func SealRecovery(plain, passphrase []byte) ([]byte, error) {
	if len(passphrase) < minPassBytes {
		return nil, errors.New("use at least 12 bytes for the archive passphrase")
	}

	salt := make([]byte, saltSize)
	rand.Read(salt)
	key := derive(passphrase, salt)
	defer clear(key)
	sealed, err := seal(key, plain, recoveryPurpose)
	if err != nil {
		return nil, err
	}

	header := append([]byte(recoveryPurpose), salt...)
	return append(header, sealed...), nil
}

func OpenRecovery(archive, passphrase []byte) ([]byte, error) {
	body, ok := bytes.CutPrefix(archive, []byte(recoveryPurpose))
	if !ok || len(body) <= saltSize || len(passphrase) < minPassBytes {
		return nil, errors.New("invalid recovery archive or passphrase")
	}

	key := derive(passphrase, body[:saltSize])
	defer clear(key)
	return unseal(key, body[saltSize:], recoveryPurpose)
}

// CheckRecoveryVault checks the sealed format, not the validity of the credentials.
func CheckRecoveryVault(data []byte, currentOnly bool) error {
	doc, err := parseDocument(data)
	if err != nil || currentOnly && doc.Version != CurrentVersion {
		return errors.New("unsupported recovery vault")
	}

	box, err := envelope(make([]byte, keySize))
	if err != nil {
		return err
	}

	wrapped := keySize + box.Overhead()
	if len(doc.Data) <= box.Overhead() || len(doc.File) == 0 && len(doc.Passphrase) == 0 ||
		len(doc.File) != 0 && len(doc.File) != wrapped || len(doc.Pending) != 0 && len(doc.Pending) != wrapped ||
		len(doc.Passphrase) != 0 && (len(doc.Salt) != saltSize || len(doc.Passphrase) != wrapped) {
		return errors.New("invalid recovery vault envelope")
	}

	return nil
}

// WriteRecoveryFile uses the same owner-only, no-replace publication as a new vault.
func WriteRecoveryFile(path string, data []byte) error {
	return Config{}.atomicWrite(path, data, false)
}

// ReplacePrivateFile publishes a complete replacement with the vault's owner-only permissions.
func ReplacePrivateFile(path string, data []byte) error {
	return Config{}.atomicWrite(path, data, true)
}
