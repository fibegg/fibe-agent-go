package logger

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeRequestURL(t *testing.T) {
	assert.Equal(t, "/api/health", SanitizeRequestURL("/api/health#frag"))
	assert.Equal(t, "/api/files?token=%5BREDACTED%5D&view=tree", SanitizeRequestURL("/api/files?token=secret1&token=secret2&view=tree"))
	assert.Equal(t, "/ws?token=%5BREDACTED%5D&c=default", SanitizeRequestURL("/ws?%74oken=my-pass&c=default"))
	assert.Equal(t, "/api/test?api_key=%5BREDACTED%5D&password=%5BREDACTED%5D", SanitizeRequestURL("/api/test?api_key=abc&password=xyz"))
}

func TestLoggerLevelsAndStreams(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	SetWritersForTests(&outBuf, &errBuf)
	defer SetWritersForTests(nil, nil)

	t.Setenv("LOG_LEVEL", "warn")
	ResetLogLevelCacheForTests()
	defer ResetLogLevelCacheForTests()

	l := New("TestModule")
	l.Log("should be suppressed")
	l.Warn("warning msg")
	l.Error("error msg")

	assert.Empty(t, outBuf.String())
	lines := bytes.Split(bytes.TrimSpace(errBuf.Bytes()), []byte("\n"))
	require.Len(t, lines, 2)

	var first map[string]any
	require.NoError(t, json.Unmarshal(lines[0], &first))
	assert.Equal(t, "warn", first["level"])
	assert.Equal(t, "TestModule", first["context"])
	assert.Equal(t, "warning msg", first["message"])
}

func TestLogRequestRedactsQuery(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	SetWritersForTests(&outBuf, &errBuf)
	defer SetWritersForTests(nil, nil)

	t.Setenv("LOG_LEVEL", "info")
	ResetLogLevelCacheForTests()
	defer ResetLogLevelCacheForTests()

	LogRequest(RequestLogParams{
		RequestID:  "req-1",
		Method:     "GET",
		URL:        "/api/messages?token=super-secret&limit=10",
		StatusCode: 200,
		DurationMs: 5,
	})

	var entry map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(outBuf.Bytes()), &entry))
	assert.Equal(t, "http", entry["context"])
	assert.Equal(t, "log", entry["level"])
	assert.NotContains(t, entry["url"], "super-secret")
	assert.Contains(t, entry["url"], "REDACTED")
}
