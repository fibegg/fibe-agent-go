package crypto

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	plain := `[{"id":"1","body":"hello world"}]`
	enc, err := EncryptData(plain, "super-secret-key")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(enc, "ENC:"))
	assert.Len(t, strings.Split(enc, ":"), 4)

	dec, err := DecryptData(enc, "super-secret-key")
	require.NoError(t, err)
	assert.Equal(t, plain, dec)
}

func TestEmptyPlaintextRoundTrip(t *testing.T) {
	enc, err := EncryptData("", "key")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(enc, "ENC:"))

	dec, err := DecryptData(enc, "key")
	require.NoError(t, err)
	assert.Equal(t, "", dec)
}

func TestPassthroughWhenNoKeyOrUnencrypted(t *testing.T) {
	out, err := EncryptData("hello", "")
	require.NoError(t, err)
	assert.Equal(t, "hello", out)

	dec, err := DecryptData("plain json", "some-key")
	require.NoError(t, err)
	assert.Equal(t, "plain json", dec)
}

func TestDecryptErrors(t *testing.T) {
	enc, err := EncryptData("secret", "k1")
	require.NoError(t, err)

	_, err = DecryptData(enc, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Missing ENCRYPTION_KEY")

	_, err = DecryptData(enc, "wrong-key")
	require.Error(t, err)

	_, err = DecryptData("ENC:only:three", "k1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Invalid encrypted format")
}
