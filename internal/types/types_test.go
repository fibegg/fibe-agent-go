package types

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModeTriggersAndStreaming(t *testing.T) {
	assert.Equal(t, "Casting...", ResolveAgentMode("casting"))
	assert.Equal(t, "Building...", ResolveAgentMode("[MODE:BUILD]"))
	assert.Equal(t, "Building...", ResolveAgentMode("MODE:BUILDING"))
	assert.Equal(t, "", ResolveAgentMode("[MODE:GREENFIELD]"))

	var seen []string
	stream := NewModeTriggerStream(func(m string) { seen = append(seen, m) })
	out1 := stream.Push("Hello [MODE:CAS")
	assert.Equal(t, "Hello ", out1)
	out2 := stream.Push("TING] world")
	assert.Equal(t, " world", out2)
	out3 := stream.Flush()
	assert.Equal(t, "", out3)
	assert.Equal(t, []string{"Casting..."}, seen)

	assert.Equal(t, "Actual reply", StripLeadingModeMarkers("**[MODE:EXPLORING]**\n\nActual reply"))
	assert.Equal(t, "Actual reply", StripLeadingModeMarkers("[MODE]Overseeing...[/MODE]\nActual reply"))
}

func TestProviderFailureClassification(t *testing.T) {
	authErr := DetectProviderAuthFailure("Gemini", "HTTP 401 Unauthorized")
	require.NotNil(t, authErr)
	assert.Contains(t, authErr.Error(), "Authentication failed for Gemini: the credentials were rejected")

	quota := DetectProviderFailure(`{"error":{"status":"RESOURCE_EXHAUSTED","code":429}}`)
	require.NotNil(t, quota)
	assert.Equal(t, "quota", quota.Kind)

	creditQuota := DetectProviderFailure(`timestamp=2026-12-24T14:28:18.000Z level=ERROR run=b75e2106 message="stream error" providerID=openai modelID=gpt-4o-mini error.error="AI_APICallError: You have no credits remaining. Add credits to continue."`)
	require.NotNil(t, creditQuota)
	assert.Equal(t, "quota", creditQuota.Kind)

	creditCode := DetectProviderFailure(`{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`)
	require.NotNil(t, creditCode)
	assert.Equal(t, "quota", creditCode.Kind)

	missing := DetectProviderFailure("No conversation found with session ID: 123")
	require.NotNil(t, missing)
	assert.Equal(t, "missing_session", missing.Kind)
}

func TestResponseFormatAndGenerativeChatSchemas(t *testing.T) {
	_, err := CompileResponseFormat(json.RawMessage(`{"type":"json_schema","schema":{"type":"string"}}`))
	require.Error(t, err)
	assert.Equal(t, "schema must be a JSON Schema with type: object", err.Error())

	_, err = CompileResponseFormat(json.RawMessage(`{"type":"json_schema","schema":{"type":"object","unknownKeyword":true}}`))
	require.Error(t, err)

	_, err = CompileResponseFormat(json.RawMessage(`{"type":"json_schema","schema":{"type":"object","properties":{"x":{"$ref":"https://evil.test/s.json"}}}}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only local schema references")

	// Validate both real generative-chat v1 and v2 contracts!
	for _, pair := range []struct {
		schemaFile  string
		exampleFile string
		textFile    string
	}{
		{"schema.json", "example.json", "text-example.json"},
		{"schema-v2.json", "example-v2.json", "text-example-v2.json"},
	} {
		schemaPath := filepath.Join("..", "..", "contracts", "generative-chat", pair.schemaFile)
		schemaRaw, err := os.ReadFile(schemaPath)
		require.NoError(t, err)

		wrapped, err := json.Marshal(map[string]any{
			"type":   "json_schema",
			"schema": json.RawMessage(schemaRaw),
		})
		require.NoError(t, err)

		compiled, err := CompileResponseFormat(wrapped)
		require.NoError(t, err, "compile %s", pair.schemaFile)

		for _, ex := range []string{pair.exampleFile, pair.textFile} {
			exRaw, err := os.ReadFile(filepath.Join("..", "..", "contracts", "generative-chat", ex))
			require.NoError(t, err)
			parsed, err := ParseStructuredOutput(string(exRaw))
			require.NoError(t, err)
			require.NoError(t, compiled.Validate(parsed), "validate %s against %s", ex, pair.schemaFile)
		}
	}
}

func TestProviderClassificationKeepsSeparateLogLinesAndRequiresStatusContext(t *testing.T) {
	for _, output := range []string{
		"SyntaxError: Unexpected token\ninvalid input",
		"key not present\r\nmissing file",
		"read 401 lines and wrote 403",
		"File test.go:401",
	} {
		require.Nil(t, DetectProviderAuthFailure("Test", output), output)
	}
	for _, output := range []string{
		"HTTP 401", "status: 403", `{"error":{"statusCode":401}}`, "invalid token",
	} {
		require.NotNil(t, DetectProviderAuthFailure("Test", output), output)
	}
}

func TestModeMarkersAreInvariantAcrossEveryPairOfChunkBoundaries(t *testing.T) {
	for _, raw := range []string{
		"[MODE:BUILDING] Ready", "Now [MODE:BUILDING] Ready", "Before [MODE:BUILD] after",
		"MODE:BUILD now", "π [mode : caSting] 🧭", "xMODE:BUILDING", "MODE:BUILDER",
		"MODE:BUILDING2", "Use RAM", "Mode:BUILD[Mode:Exploring] and [MO",
	} {
		var expected []string
		want := StripAgentModeTriggers(raw, func(mode string) { expected = append(expected, mode) })
		for i := 0; i <= len(raw); i++ {
			for j := i; j <= len(raw); j++ {
				var seen []string
				stream := NewModeTriggerStream(func(mode string) { seen = append(seen, mode) })
				got := stream.Push(raw[:i]) + stream.Push(raw[i:j]) + stream.Push(raw[j:]) + stream.Flush()
				require.Equalf(t, want, got, "text %q split at %d,%d", raw, i, j)
				require.Equalf(t, expected, seen, "mode %q split at %d,%d", raw, i, j)
				require.Empty(t, stream.Flush())
			}
		}
	}
}

func TestProviderFailureRequiresWholeHTTPStatusAndRecognizesQuotaSummary(t *testing.T) {
	for _, raw := range []string{"HTTP 429.5", `{"status":429.5}`, `{"statusCode":"403.3"}`, "status: 401.1"} {
		require.Nil(t, DetectProviderFailure(raw), raw)
	}
	for raw, kind := range map[string]string{
		"HTTP 429. Try later":         "rate_limit",
		"HTTP 429.5 then status: 401": "auth",
		`{"status":429.0}`:            "rate_limit",
		"quota exhausted":             "quota",
		"rate limit reached":          "rate_limit",
	} {
		got := DetectProviderFailure(raw)
		require.NotNil(t, got, raw)
		require.Equal(t, kind, got.Kind, raw)
	}
}

func TestModeTriggersInCodeAreLiteralAtEveryChunkBoundary(t *testing.T) {
	for _, sample := range []string{
		"Use `[MODE:BUILD]` here.",
		"Use ``prefix ` MODE:EXPLORING ` suffix`` here.",
		"```go\n[MODE:BUILD]\n```",
		"  ~~~\r\nMODE:OVERSEEING\r\n~~~~\r",
		"````md\n```\n[MODE:BUILD]\n```\n````",
		"    [MODE:BUILD]",
		"\t[MODE:BUILD]",
	} {
		raw := sample + "\n[MODE:CASTING]now"
		want := sample + "\nnow"
		var seen []string
		note := func(mode string) { seen = append(seen, mode) }
		require.Equal(t, want, StripAgentModeTriggers(raw, note))
		require.Equal(t, []string{"Casting..."}, seen)
		require.Equal(t, raw, StripLeadingModeMarkers(raw))
		for width := 1; width <= len(raw); width++ {
			for start := 0; start < width; start++ {
				seen = nil
				stream := NewModeTriggerStream(note)
				got := stream.Push(raw[:start])
				for i := start; i < len(raw); i += width {
					got += stream.Push(raw[i:min(len(raw), i+width)])
				}
				got += stream.Flush()
				require.Equalf(t, want, got, "text %q width %d offset %d", raw, width, start)
				require.Equalf(t, []string{"Casting..."}, seen, "mode %q width %d offset %d", raw, width, start)
			}
		}
	}
}

func TestReplyModeAnnouncementAtEveryByteBoundary(t *testing.T) {
	for _, raw := range []string{
		"[MODE:BUILDING] Ready", "**[MODE]Exploring...[/MODE]**\r\n\nReady",
		"[MODE:BUILD]  \n[MODE:CASTING] Answer", "[MODE:BUILD] \n    [MODE:CASTING]",
		"[MODE:BUILD] Use RAM", "[MODE]Overseeing…[/MODE]\nStart",
		"[MODE:UNKNOWN] Ready", "    [MODE:BUILD]", "[MODE]literal",
		"prefix [MODE:BUILD] end", "**[MO", "  [m", "Build", "",
	} {
		body := StripLeadingModeMarkers(raw)
		want := StripAgentModeTriggers(body, nil)
		for cut := 0; cut <= len(raw); cut++ {
			stream := NewReplyModeStream(nil)
			got := stream.Push(raw[:cut]) + stream.Push(raw[cut:]) + stream.Flush()
			require.Equal(t, want, got, "raw %q, cut %d", raw, cut)
		}
	}
	var updates []string
	stream := NewReplyModeStream(func(mode string) { updates = append(updates, mode) })
	require.Empty(t, stream.Push("[MODE:BUILD]"))
	require.Equal(t, []string{"Building..."}, updates)
	require.Empty(t, stream.Push("\n[MODE:CASTING]"))
	require.Equal(t, "Ready", stream.Push(" Ready"))
	require.Empty(t, stream.Flush())
	require.Equal(t, []string{"Building...", "Casting..."}, updates)
}

func TestReplyModeUnterminatedPrefixHasBoundedLookahead(t *testing.T) {
	raw := "[MODE]" + strings.Repeat(" ", 5000) + "Overseeing[/MODE] Answer"
	for _, cut := range []int{0, 120, 4095, 4096, 4097, len(raw)} {
		stream := NewReplyModeStream(nil)
		first := stream.Push(raw[:cut])
		if cut >= 4096 {
			require.NotEmpty(t, first)
		}
		require.Equal(t, raw, first+stream.Push(raw[cut:])+stream.Flush())
	}
}

func TestStructuredNumbersKeepProviderSchemaAndModeNormalizationExact(t *testing.T) {
	const number = "9007199254740993"
	const score = "1.00000000000000000000001"
	format := json.RawMessage(`{"type":"json_schema","schema":{"type":"object","properties":{"version":{"const":` + number + `},"score":{"minimum":` + score + `}}}}`)
	compiled, err := CompileResponseFormat(format)
	require.NoError(t, err)
	schema, err := json.Marshal(compiled.Format.Schema)
	require.NoError(t, err)
	require.Contains(t, string(schema), `"const":`+number)
	require.Contains(t, string(schema), `"minimum":`+score)
	out, err := ParseStructuredOutput(`{"version":` + number + `,"score":` + score + `,"text":"[MODE:BUILD] Hello","a2uiMessages":[]}`)
	require.NoError(t, err)
	clean := WithoutAnnouncedMode(out)
	require.NoError(t, compiled.Validate(clean))
	require.Equal(t, "Hello", clean.(map[string]any)["text"])
	encoded, err := json.Marshal(clean)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"version":`+number)
	require.Contains(t, string(encoded), `"score":`+score)
	_, err = ParseStructuredOutput(`{"version":1} {}`)
	require.Error(t, err)
	_, err = CompileResponseFormat(append(format, ` {}`...))
	require.Error(t, err)
}
