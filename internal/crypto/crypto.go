package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

const encPrefix = "ENC:"

// EncryptData encrypts plaintext UTF-8 using AES-256-GCM with a SHA-256 derived key
// and a 16-byte random IV (matching Node.js crypto.createCipheriv('aes-256-gcm', key, iv)).
// Format: ENC:<base64(iv_16)>:<base64(tag_16)>:<base64(ciphertext)>
// If keyString is empty, returns text unchanged.
func EncryptData(text, keyString string) (string, error) {
	if keyString == "" {
		return text, nil
	}
	key := sha256.Sum256([]byte(keyString))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 16)
	if err != nil {
		return "", err
	}
	iv := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, []byte(text), nil)
	tagOffset := len(sealed) - gcm.Overhead()
	ct := sealed[:tagOffset]
	tag := sealed[tagOffset:]

	return encPrefix +
		base64.StdEncoding.EncodeToString(iv) + ":" +
		base64.StdEncoding.EncodeToString(tag) + ":" +
		base64.StdEncoding.EncodeToString(ct), nil
}

// DecryptData decrypts an ENC:<iv>:<tag>:<ciphertext> payload using AES-256-GCM with a 16-byte IV.
// Unencrypted strings (not starting with "ENC:") are returned as-is for seamless migration.
func DecryptData(cipherText, keyString string) (string, error) {
	if !strings.HasPrefix(cipherText, encPrefix) {
		return cipherText, nil
	}
	if keyString == "" {
		return "", errors.New("Missing ENCRYPTION_KEY but store is encrypted.")
	}
	parts := strings.Split(cipherText, ":")
	if len(parts) != 4 || parts[0] != "ENC" {
		return "", errors.New("Invalid encrypted format.")
	}
	iv, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil || len(iv) != 16 {
		return "", errors.New("Invalid encrypted format.")
	}
	tag, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(tag) != 16 {
		return "", errors.New("Invalid encrypted format.")
	}
	ct, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return "", errors.New("Invalid encrypted format.")
	}

	key := sha256.Sum256([]byte(keyString))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 16)
	if err != nil {
		return "", err
	}
	sealed := make([]byte, len(ct)+len(tag))
	copy(sealed, ct)
	copy(sealed[len(ct):], tag)

	plain, err := gcm.Open(nil, iv, sealed, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
