// Package oauth provides pure-stdlib OAuth 2.0 PKCE, loopback callback listener,
// and safe browser-launch helpers shared across CLI and HTTP auth flows.
package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

const randomByteLength = 32

// PKCEPair holds an RFC 7636 S256 code verifier and derived challenge.
type PKCEPair struct {
	Verifier  string
	Challenge string
	Method    string
}

// GeneratePKCE generates a 32-byte CSPRNG verifier (43-char unpadded base64url)
// and its RFC 7636 S256 challenge.
func GeneratePKCE() (PKCEPair, error) {
	buf := make([]byte, randomByteLength)
	if _, err := rand.Read(buf); err != nil {
		return PKCEPair{}, fmt.Errorf("generate pkce random bytes: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return PKCEPair{
		Verifier:  verifier,
		Challenge: challenge,
		Method:    "S256",
	}, nil
}

// GenerateState generates a 32-byte CSPRNG CSRF state token (unpadded base64url).
func GenerateState() (string, error) {
	buf := make([]byte, randomByteLength)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
