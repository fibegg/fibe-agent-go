package proxy

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/stretchr/testify/require"
)

func compressGzip(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

func compressBrotli(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	bw := brotli.NewWriter(&buf)
	_, err := bw.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, bw.Close())
	return buf.Bytes()
}

func compressZlib(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, err := zw.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestTrafficRecorderSimpleCaptureAndRedaction(t *testing.T) {
	var result *CapturedProviderRequest
	rec := NewTrafficRecorder("api.anthropic.com", 443, func(r CapturedProviderRequest) {
		cp := r
		result = &cp
	})

	rec.FeedRequest([]byte(
		"POST /v1/messages HTTP/1.1\r\n" +
			"Host: api.anthropic.com\r\n" +
			"Content-Type: application/json\r\n" +
			"Authorization: Bearer sk-secret\r\n" +
			"X-Api-Key: secret-key\r\n" +
			"Cookie: session=topsecret\r\n" +
			"Content-Length: 36\r\n\r\n" +
			`{"model":"claude-sonnet-4-20250514"}`,
	))
	rec.FeedResponse([]byte(
		"HTTP/1.1 200 OK\r\n" +
			"Content-Type: application/json\r\n" +
			"Set-Cookie: sid=hidden\r\n" +
			"Content-Length: 17\r\n\r\n" +
			`{"result":"done"}`,
	))
	rec.End("")
	rec.End("ignored-second-call")

	require.NotNil(t, result)
	require.Equal(t, ProviderAnthropic, result.Provider)
	require.Equal(t, "POST", result.Request.Method)
	require.Equal(t, "https://api.anthropic.com/v1/messages", result.Request.URL)
	require.Equal(t, "[REDACTED]", result.Request.Headers["authorization"])
	require.Equal(t, "[REDACTED]", result.Request.Headers["x-api-key"])
	require.Equal(t, "[REDACTED]", result.Request.Headers["cookie"])
	require.Equal(t, "application/json", result.Request.Headers["content-type"])
	require.NotNil(t, result.Request.Body)
	require.Equal(t, `{"model":"claude-sonnet-4-20250514"}`, *result.Request.Body)
	require.Equal(t, 200, result.Response.StatusCode)
	require.Equal(t, "OK", result.Response.StatusMessage)
	require.Equal(t, "[REDACTED]", result.Response.Headers["set-cookie"])
	require.NotNil(t, result.Response.Body)
	require.Equal(t, `{"result":"done"}`, *result.Response.Body)
	require.Nil(t, result.Error)
}

func TestTrafficRecorderChunkedAndCompressedBodies(t *testing.T) {
	// Chunked with split \r / \n boundaries.
	var chunkResult *CapturedProviderRequest
	rec := NewTrafficRecorder("api.anthropic.com", 443, func(r CapturedProviderRequest) {
		cp := r
		chunkResult = &cp
	})
	rec.FeedRequest([]byte("POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nContent-Length: 2\r\n\r\n{}"))
	rec.FeedResponse([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: text/event-stream\r\n\r\n"))
	rec.FeedResponse([]byte("5;ext=1\r\nHello\r"))
	rec.FeedResponse([]byte("\n1\r\n \r\n5\r\nWorld\r\n0\r\n\r\n"))
	rec.End("")
	require.NotNil(t, chunkResult)
	require.True(t, chunkResult.IsStreaming)
	require.NotNil(t, chunkResult.Response.Body)
	require.Equal(t, "Hello World", *chunkResult.Response.Body)

	// Gzip, Brotli, and Deflate decompression.
	cases := []struct {
		encoding string
		payload  []byte
	}{
		{"gzip", compressGzip(t, `{"ok":"gzip"}`)},
		{"br", compressBrotli(t, `{"ok":"brotli"}`)},
		{"deflate", compressZlib(t, `{"ok":"deflate"}`)},
	}
	for _, tc := range cases {
		var got *CapturedProviderRequest
		r := NewTrafficRecorder("api.openai.com", 443, func(c CapturedProviderRequest) {
			cp := c
			got = &cp
		})
		r.FeedRequest([]byte("GET / HTTP/1.1\r\nHost: api.openai.com\r\n\r\n"))
		hdr := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n", tc.encoding, len(tc.payload))
		r.FeedResponse(append([]byte(hdr), tc.payload...))
		r.End("")
		require.NotNil(t, got)
		require.NotNil(t, got.Response.Body)
		require.Contains(t, *got.Response.Body, `"ok":`)
		require.False(t, got.Response.BodyTruncated)
	}

	// Decompressed body exceeding MaxBodySize is strictly capped (zip-bomb guard).
	bigPlain := strings.Repeat("A", 5000)
	bigBr := compressBrotli(t, bigPlain)
	var capped *CapturedProviderRequest
	r := NewTrafficRecorder("api.openai.com", 443, func(c CapturedProviderRequest) {
		cp := c
		capped = &cp
	}, RecorderOptions{MaxBodySize: 128})
	r.FeedRequest([]byte("GET / HTTP/1.1\r\nHost: api.openai.com\r\n\r\n"))
	hdr := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Encoding: br\r\nContent-Length: %d\r\n\r\n", len(bigBr))
	r.FeedResponse(append([]byte(hdr), bigBr...))
	r.End("")
	require.NotNil(t, capped)
	require.True(t, capped.Response.BodyTruncated)
	require.NotNil(t, capped.Response.Body)
	require.Len(t, *capped.Response.Body, 128)
}

func TestTrafficRecorderUsageExtractionAndBodyRedaction(t *testing.T) {
	// Anthropic SSE usage still extracted even when RedactBodies=true.
	sse := "event: message_start\n" +
		`data: {"type":"message_start","message":{"usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":50,"cache_creation_input_tokens":12}}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":25}}` + "\n\n"

	var anth *CapturedProviderRequest
	rec := NewTrafficRecorder("api.anthropic.com", 443, func(r CapturedProviderRequest) {
		cp := r
		anth = &cp
	}, RecorderOptions{RedactBodies: true})
	rec.FeedRequest([]byte("POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nContent-Length: 2\r\n\r\n{}"))
	rec.FeedResponse([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: %d\r\n\r\n%s", len(sse), sse)))
	rec.End("")
	require.NotNil(t, anth)
	require.Equal(t, "[REDACTED]", *anth.Request.Body)
	require.Equal(t, "[REDACTED]", *anth.Response.Body)
	require.NotNil(t, anth.Usage)
	require.Equal(t, 100, *anth.Usage.InputTokens)
	require.Equal(t, 25, *anth.Usage.OutputTokens)
	require.Equal(t, 50, *anth.Usage.CacheReadTokens)
	require.Equal(t, 12, *anth.Usage.CacheCreationTokens)

	// OpenAI SSE usage.
	openAISSE := "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":80,\"completion_tokens\":15}}\n\n" +
		"data: [DONE]\n\n"
	var oai *CapturedProviderRequest
	rec2 := NewTrafficRecorder("api.openai.com", 443, func(r CapturedProviderRequest) {
		cp := r
		oai = &cp
	})
	rec2.FeedRequest([]byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\n\r\n"))
	rec2.FeedResponse([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: %d\r\n\r\n%s", len(openAISSE), openAISSE)))
	rec2.End("")
	require.NotNil(t, oai.Usage)
	require.Equal(t, 80, *oai.Usage.InputTokens)
	require.Equal(t, 15, *oai.Usage.OutputTokens)

	// Google JSON usageMetadata.
	googBody := `{"usageMetadata":{"promptTokenCount":44,"candidatesTokenCount":19}}`
	var goog *CapturedProviderRequest
	rec3 := NewTrafficRecorder("generativelanguage.googleapis.com", 443, func(r CapturedProviderRequest) {
		cp := r
		goog = &cp
	})
	rec3.FeedRequest([]byte("POST /v1beta/models:generateContent HTTP/1.1\r\nHost: generativelanguage.googleapis.com\r\n\r\n"))
	rec3.FeedResponse([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(googBody), googBody)))
	rec3.End("")
	require.NotNil(t, goog.Usage)
	require.Equal(t, 44, *goog.Usage.InputTokens)
	require.Equal(t, 19, *goog.Usage.OutputTokens)
}

func TestSanitizeHeadersPreservesCasing(t *testing.T) {
	in := map[string]string{
		"Authorization":  "Bearer secret",
		"x-api-key":      "k1",
		"api-key":        "k2",
		"x-goog-api-key": "k3",
		"Cookie":         "a=b",
		"X-Request-Id":   "req-1",
	}
	out := SanitizeHeaders(in)
	require.Equal(t, "[REDACTED]", out["Authorization"])
	require.Equal(t, "[REDACTED]", out["x-api-key"])
	require.Equal(t, "[REDACTED]", out["api-key"])
	require.Equal(t, "[REDACTED]", out["x-goog-api-key"])
	require.Equal(t, "[REDACTED]", out["Cookie"])
	require.Equal(t, "req-1", out["X-Request-Id"])
}

func TestTrafficRecorderRedactsEveryRequestOfAReusedConnection(t *testing.T) {
	var records []CapturedProviderRequest
	rec := NewTrafficRecorder("api.anthropic.com", 443, func(r CapturedProviderRequest) {
		records = append(records, r)
	})
	request := func(path, key string) []byte {
		return []byte("POST " + path + " HTTP/1.1\r\nAuthorization: Bearer " + key + "\r\nContent-Length: 2\r\n\r\n{}")
	}
	response := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

	rec.FeedRequest(request("/first", "sk-first"))
	rec.FeedResponse(response)
	rec.FeedRequest(request("/second", "sk-second"))
	rec.FeedResponse(response)
	rec.End("")

	require.Len(t, records, 2)
	for i, path := range []string{"/first", "/second"} {
		require.Equal(t, "https://api.anthropic.com"+path, records[i].Request.URL)
		require.Equal(t, "[REDACTED]", records[i].Request.Headers["authorization"])
		require.Equal(t, "{}", *records[i].Request.Body)
		require.Equal(t, "ok", *records[i].Response.Body)
	}
	require.NotEqual(t, records[0].ID, records[1].ID)

	// Pipelined requests are dropped, never stored as body text, wherever the reads split them.
	pipelined := string(request("/first", "sk-first")) + string(request("/second", "sk-second"))
	for split := 1; split < len(pipelined); split++ {
		records = nil
		rec = NewTrafficRecorder("api.anthropic.com", 443, func(r CapturedProviderRequest) {
			records = append(records, r)
		})
		rec.FeedRequest([]byte(pipelined[:split]))
		rec.FeedRequest([]byte(pipelined[split:]))
		rec.FeedRequest(request("/third", "sk-third"))
		rec.End("")
		require.Len(t, records, 1)
		require.Equal(t, "https://api.anthropic.com/first", records[0].Request.URL)
		require.Equal(t, "{}", *records[0].Request.Body)
	}

	// Frames after a protocol switch stay with the request that opened it.
	records = nil
	rec = NewTrafficRecorder("api.openai.com", 443, func(r CapturedProviderRequest) {
		records = append(records, r)
	})
	rec.FeedRequest([]byte("GET /v1/realtime HTTP/1.1\r\nUpgrade: websocket\r\n\r\n"))
	rec.FeedResponse([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"))
	rec.FeedRequest([]byte("frame one "))
	rec.FeedRequest([]byte("frame two"))
	rec.End("")
	require.Len(t, records, 1)
	require.Equal(t, "frame one frame two", *records[0].Request.Body)
}

func TestRecorderEveryChunkedSplit(t *testing.T) {
	const jsonBody = `{"usage":{"prompt_tokens":13,"completion_tokens":9}}`
	for _, body := range []string{jsonBody, "data: " + jsonBody + "\n\ndata: [DONE]\n\n"} {
		frame := fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n3;ext=1\r\n%s\r\n%x\r\n%s\r\n0\r\nX-Test: done\r\n\r\n", body[:3], len(body)-3, body[3:])
		for _, limit := range []int{len(body), len(body) - 1} {
			record := func(split int) CapturedProviderRequest {
				var result CapturedProviderRequest
				rec := NewTrafficRecorder("api.openai.com", 443, func(r CapturedProviderRequest) { result = r }, RecorderOptions{Provider: ProviderOpenAI, MaxBodySize: limit})
				rec.FeedRequest([]byte("POST /usage HTTP/1.1\r\n" + frame[:split]))
				rec.FeedRequest([]byte(frame[split:]))
				rec.FeedResponse([]byte("HTTP/1.1 200 OK\r\n" + frame[:split]))
				rec.FeedResponse([]byte(frame[split:]))
				rec.End("")
				return result
			}
			want := record(len(frame))
			require.Equal(t, body[:limit], *want.Request.Body)
			require.Equal(t, body[:limit], *want.Response.Body)
			require.Equal(t, limit < len(body), want.Request.BodyTruncated)
			require.Equal(t, limit < len(body), want.Response.BodyTruncated)
			if limit == len(body) {
				require.Equal(t, 13, *want.Usage.InputTokens)
				require.Equal(t, 9, *want.Usage.OutputTokens)
			}
			for split := range len(frame) {
				got := record(split)
				require.Equal(t, want.BytesSent, got.BytesSent, "split %d", split)
				require.Equal(t, want.BytesReceived, got.BytesReceived, "split %d", split)
				require.Equal(t, want.Request, got.Request, "split %d", split)
				require.Equal(t, want.Response, got.Response, "split %d", split)
				require.Equal(t, want.Usage, got.Usage, "split %d", split)
			}
		}
	}
}

func TestRecorderStreamingUsageAcrossFormats(t *testing.T) {
	for _, tc := range []struct {
		provider ProviderName
		body     string
	}{
		{ProviderOpenAI, "data:{\"usage\":{\"prompt_tokens\":13,\"completion_tokens\":9}}\r\n\r\ndata: {\"usage\":{}}\n\n"},
		{ProviderGoogle, "data: {\"usageMetadata\":{\"promptTokenCount\":13,\"candidatesTokenCount\":9}}\n\ndata:[DONE]\n\n"},
		{ProviderAnthropic, "data:{\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":13}}}\n\ndata:{\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n"},
	} {
		for _, hidden := range []bool{false, true} {
			var result CapturedProviderRequest
			rec := NewTrafficRecorder("example.invalid", 443, func(r CapturedProviderRequest) { result = r }, RecorderOptions{Provider: tc.provider, RedactBodies: hidden})
			rec.FeedRequest([]byte("GET / HTTP/1.1\r\n\r\n"))
			rec.FeedResponse([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: gzip\r\n\r\n"))
			rec.FeedResponse(compressGzip(t, tc.body))
			rec.End("")
			require.NotNil(t, result.Usage, "%s", tc.provider)
			require.NotNil(t, result.Usage.InputTokens)
			require.NotNil(t, result.Usage.OutputTokens)
			require.Equal(t, 13, *result.Usage.InputTokens)
			require.Equal(t, 9, *result.Usage.OutputTokens)
		}
	}
}
