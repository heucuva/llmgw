package adminauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"strings"

	"github.com/heucuva/go-llmgw/internal/apikey"
)

const (
	minRSABits = 3072
	adminName  = "console-admin"
	keyPrefix  = "admin_"
	signPrefix = "llmgw:admin:login:v1:"
)

type Primary struct {
	public *rsa.PublicKey
	store  *apikey.Store
}

func Open(config Config, passphrase []byte) (*Primary, error) {
	var primary Primary
	switch config.Mode {
	case RSA:
		block, err := readPEM(config.PublicKey)
		if err != nil {
			return nil, err
		}

		if block.Type == "RSA PUBLIC KEY" {
			primary.public, _ = x509.ParsePKCS1PublicKey(block.Bytes)
		} else if block.Type == "PUBLIC KEY" {
			key, _ := x509.ParsePKIXPublicKey(block.Bytes)
			primary.public, _ = key.(*rsa.PublicKey)
		}

		if primary.public == nil || primary.public.N.BitLen() < minRSABits {
			return nil, errors.New("expected a PEM RSA public key of at least 3072 bits")
		}
	case Vault:
		store, err := config.Vault.Open(passphrase)
		if err != nil {
			return nil, err
		}

		primary.store = store
	default:
		return nil, errors.New("expected a persistent admin mode")
	}

	return &primary, nil
}

func (primary *Primary) Issue(rotate bool) ([]byte, error) {
	key, err := primary.store.Issue(adminName, 0, rotate)
	if err != nil {
		return nil, err
	}

	defer clear(key)
	return append([]byte(keyPrefix), key...), nil
}

func (primary *Primary) Authenticate(value string) bool {
	key, ok := strings.CutPrefix(value, keyPrefix)
	if primary.store == nil || !ok {
		return false
	}

	entry, err := primary.store.Authenticate(key)
	return err == nil && entry.Name == adminName && entry.Username == ""
}

func readPEM(path string) (*pem.Block, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	defer clear(data)
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("expected a PEM key file")
	}

	return block, nil
}

func Challenge() string {
	return signPrefix + rand.Text()
}

func Sign(path, challenge string) (string, error) {
	value, ok := strings.CutPrefix(challenge, signPrefix)
	if !ok || len(value) != len(rand.Text()) || strings.ContainsAny(value, "\r\n\t ") {
		return "", errors.New("expected an llmgw login challenge")
	}

	block, err := readPEM(path)
	if err != nil {
		return "", err
	}

	defer clear(block.Bytes)
	var private *rsa.PrivateKey
	if block.Type == "RSA PRIVATE KEY" {
		private, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
	} else if block.Type == "PRIVATE KEY" {
		key, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		private, _ = key.(*rsa.PrivateKey)
	}

	if private == nil || private.N.BitLen() < minRSABits {
		return "", errors.New("expected a PEM RSA private key of at least 3072 bits")
	}

	digest := sha256.Sum256([]byte(challenge))
	signature, err := rsa.SignPSS(rand.Reader, private, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(signature), nil
}

func (primary *Primary) Verify(challenge, proof string) bool {
	signature, err := base64.RawURLEncoding.DecodeString(proof)
	if err != nil || primary.public == nil || !strings.HasPrefix(challenge, signPrefix) {
		return false
	}

	digest := sha256.Sum256([]byte(challenge))
	return rsa.VerifyPSS(primary.public, crypto.SHA256, digest[:], signature, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil
}
