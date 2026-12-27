package postgres

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
)

// Seal protects the ephemeral credentials shared by the console's replicas.
// The encryption key remains in a mounted Secret.
type Seal struct {
	cipher      cipher.AEAD
	revisionKey []byte
}

// LoadSeal reads a 256-bit key encoded as 64 hex characters.
func LoadSeal(path string) (*Seal, error) {
	file, err := os.Open(path) // #nosec G304 -- the installer chooses the encryption key file.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 128))
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) != 32 {
		return nil, errors.New("postgres: the encryption key must contain 64 hex characters")
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	revisionKey, err := hkdf.Key(sha256.New, key, nil, "ptah-console shared configuration revision", 32)
	if err != nil {
		return nil, err
	}
	return &Seal{cipher: aead, revisionKey: revisionKey}, nil
}

// Revision compares a replica's configuration and existing bcrypt hashes
// without putting those hashes or an unkeyed digest of them in PostgreSQL.
func (s *Seal) Revision(parts ...[]byte) string {
	mac := hmac.New(sha256.New, s.revisionKey)
	for _, part := range parts {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		_, _ = mac.Write(length[:])
		_, _ = mac.Write(part)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// Encrypt protects plaintext and binds it to scope.
func (s *Seal) Encrypt(plaintext, scope []byte) []byte {
	return s.cipher.Seal(nil, nil, plaintext, scope) // #nosec G407 -- NewGCMWithRandomNonce generates the nonce and requires nil here.
}

// Decrypt verifies the scope and returns the plaintext.
func (s *Seal) Decrypt(ciphertext, scope []byte) ([]byte, error) {
	return s.cipher.Open(nil, nil, ciphertext, scope)
}
