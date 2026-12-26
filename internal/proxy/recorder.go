package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/google/uuid"
)

const maxHeaderBufferBytes = 1024 * 1024 // 1 MiB safety cap on raw HTTP headers

var httpStatusLineRe = regexp.MustCompile(`^HTTP/\d\.\d\s+(\d+)\s*(.*)`)

// RecorderOptions configures TrafficRecorder body size limits and redaction.
type RecorderOptions struct {
	MaxBodySize  int
	RedactBodies bool
	Provider     ProviderName
}

type chunkPhase int

const (
	chunkPhaseSize chunkPhase = iota
	chunkPhaseData
	chunkPhaseDataCR
	chunkPhaseDataLF
	chunkPhaseTrailer
	chunkPhaseDone
)

type chunkParseState struct {
	phase       chunkPhase
	sizeBuf     []byte
	remaining   int
	trailerData bool
}

// TrafficRecorder assembles the decrypted HTTP/1.1 request-response exchanges of
// one connection from streamed client and server bytes. It emits a
// CapturedProviderRequest per exchange, the last one on End.
type TrafficRecorder struct {
	mu           sync.Mutex
	id           string
	startTime    time.Time
	hostname     string
	port         int
	provider     ProviderName
	onComplete   func(CapturedProviderRequest)
	maxBodySize  int
	redactBodies bool

	reqHeadersDone   bool
	reqHeaderBuf     bytes.Buffer
	reqMethod        string
	reqPath          string
	reqHeaders       map[string]string
	reqBody          bytes.Buffer
	reqBodyTruncated bool
	reqBodyBytesRead int
	reqLength        int  // declared Content-Length
	reqRawBytes      int  // body bytes received as sent
	reqDropping      bool // requests are pipelined, so the rest is not recorded
	reqChunked       bool
	reqChunkState    chunkParseState

	resHeadersDone   bool
	resHeaderBuf     bytes.Buffer
	resStatusCode    int
	resStatusMessage string
	resHeaders       map[string]string
	resBodyBuf       bytes.Buffer
	resBodyTruncated bool
	resBodyBytesRead int
	resChunked       bool
	resChunkState    chunkParseState

	bytesSent     int64
	bytesReceived int64
	errMsg        *string
	completed     bool
}

// NewTrafficRecorder creates a TrafficRecorder for one TLS tunnel to hostname:port.
func NewTrafficRecorder(
	hostname string,
	port int,
	onComplete func(CapturedProviderRequest),
	opts ...RecorderOptions,
) *TrafficRecorder {
	var o RecorderOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	maxBody := o.MaxBodySize
	if maxBody <= 0 {
		maxBody = DefaultMaxBodySize
	}
	prov := o.Provider
	if prov == "" {
		prov = ResolveProvider(hostname)
	}
	return &TrafficRecorder{
		id:           uuid.NewString(),
		startTime:    time.Now(),
		hostname:     hostname,
		port:         port,
		provider:     prov,
		onComplete:   onComplete,
		maxBodySize:  maxBody,
		redactBodies: o.RedactBodies,
		reqHeaders:   make(map[string]string),
		resHeaders:   make(map[string]string),
	}
}

// FeedRequest records cleartext bytes flowing from the client toward the upstream provider.
func (r *TrafficRecorder) FeedRequest(data []byte) {
	if len(data) == 0 {
		return
	}
	r.mu.Lock()
	if r.completed || r.reqDropping {
		r.mu.Unlock()
		return
	}
	var finished *CapturedProviderRequest
	// Bytes after a complete, answered request start the next one on a reused
	// connection. A 101 switches protocols, so nothing follows as HTTP there.
	if r.reqHeadersDone && r.requestComplete() && r.resStatusCode != 101 {
		data = bytes.TrimLeft(data, "\r\n")
		if len(data) == 0 || !r.resHeadersDone {
			r.reqDropping = len(data) > 0
			r.mu.Unlock()
			return
		}
		record := r.buildRecordLocked()
		finished = &record
		r.startNextExchangeLocked()
	}
	r.bytesSent += int64(len(data))
	r.feedRequestLocked(data)
	onComplete := r.onComplete
	r.mu.Unlock()

	if finished != nil && onComplete != nil {
		onComplete(*finished)
	}
}

func (r *TrafficRecorder) feedRequestLocked(data []byte) {
	if r.reqHeadersDone {
		r.appendReqBody(data)
		return
	}
	if r.reqHeaderBuf.Len() < maxHeaderBufferBytes {
		take := len(data)
		if rem := maxHeaderBufferBytes - r.reqHeaderBuf.Len(); take > rem {
			take = rem
		}
		r.reqHeaderBuf.Write(data[:take])
	}
	buf := bytes.TrimLeft(r.reqHeaderBuf.Bytes(), "\r\n")
	idx := bytes.Index(buf, []byte("\r\n\r\n"))
	if idx < 0 {
		return
	}
	headerSection := string(buf[:idx])
	bodyStart := make([]byte, len(buf)-(idx+4))
	copy(bodyStart, buf[idx+4:])
	r.reqHeaderBuf.Reset()
	r.parseRequestHeaders(headerSection)
	r.reqHeadersDone = true
	if len(bodyStart) > 0 {
		r.appendReqBody(bodyStart)
	}
}

func (r *TrafficRecorder) requestComplete() bool {
	if r.reqChunked {
		return r.reqChunkState.phase == chunkPhaseDone
	}
	return r.reqRawBytes >= r.reqLength
}

func (r *TrafficRecorder) startNextExchangeLocked() {
	r.id = uuid.NewString()
	r.startTime = time.Now()
	r.reqHeadersDone, r.resHeadersDone = false, false
	r.reqHeaderBuf.Reset()
	r.resHeaderBuf.Reset()
	r.reqMethod, r.reqPath = "", ""
	r.reqHeaders, r.resHeaders = make(map[string]string), make(map[string]string)
	r.reqBody.Reset()
	r.resBodyBuf.Reset()
	r.reqBodyTruncated, r.resBodyTruncated = false, false
	r.reqBodyBytesRead, r.resBodyBytesRead = 0, 0
	r.reqLength, r.reqRawBytes = 0, 0
	r.reqChunked, r.resChunked = false, false
	r.reqChunkState, r.resChunkState = chunkParseState{}, chunkParseState{}
	r.resStatusCode, r.resStatusMessage = 0, ""
	r.bytesSent, r.bytesReceived = 0, 0
}

// FeedResponse records cleartext bytes flowing from the upstream provider toward the client.
func (r *TrafficRecorder) FeedResponse(data []byte) {
	if len(data) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.completed {
		return
	}
	r.bytesReceived += int64(len(data))

	if !r.resHeadersDone {
		if r.resHeaderBuf.Len() < maxHeaderBufferBytes {
			take := len(data)
			if rem := maxHeaderBufferBytes - r.resHeaderBuf.Len(); take > rem {
				take = rem
			}
			r.resHeaderBuf.Write(data[:take])
		}
		buf := r.resHeaderBuf.Bytes()
		idx := bytes.Index(buf, []byte("\r\n\r\n"))
		if idx < 0 {
			return
		}
		headerSection := string(buf[:idx])
		bodyStart := make([]byte, len(buf)-(idx+4))
		copy(bodyStart, buf[idx+4:])
		r.resHeaderBuf.Reset()
		r.parseResponseHeaders(headerSection)
		r.resHeadersDone = true
		if len(bodyStart) > 0 {
			r.appendResBody(bodyStart)
		}
		return
	}

	r.appendResBody(data)
}

// End finalizes the capture once (subsequent calls are no-ops) and invokes onComplete.
func (r *TrafficRecorder) End(errorMsg string) {
	r.mu.Lock()
	if r.completed {
		r.mu.Unlock()
		return
	}
	r.completed = true
	if errorMsg != "" {
		msg := errorMsg
		r.errMsg = &msg
	}
	record := r.buildRecordLocked()
	onComplete := r.onComplete
	r.mu.Unlock()

	if onComplete != nil {
		onComplete(record)
	}
}

func (r *TrafficRecorder) buildRecordLocked() CapturedProviderRequest {
	isStreaming := strings.Contains(strings.ToLower(r.resHeaders["content-type"]), "text/event-stream") || r.resChunked
	scheme := "http"
	if r.port == 443 {
		scheme = "https"
	}

	decodedResBody, decompTruncated := r.decodeResponseBody()
	if decompTruncated {
		r.resBodyTruncated = true
	}

	usage := r.extractUsage(decodedResBody)

	reqMethod := r.reqMethod
	if reqMethod == "" {
		reqMethod = "UNKNOWN"
	}

	var reqBodyPtr *string
	if r.redactBodies {
		redacted := "[REDACTED]"
		reqBodyPtr = &redacted
	} else if r.reqBody.Len() > 0 {
		s := r.reqBody.String()
		reqBodyPtr = &s
	}

	var resBodyPtr *string
	if r.redactBodies {
		redacted := "[REDACTED]"
		resBodyPtr = &redacted
	} else if decodedResBody != "" {
		s := decodedResBody
		resBodyPtr = &s
	}

	record := CapturedProviderRequest{
		ID:        r.id,
		Timestamp: r.startTime.UTC().Format(timestampLayout),
		Provider:  r.provider,
		Request: CapturedRequest{
			Method:        reqMethod,
			URL:           fmt.Sprintf("%s://%s%s", scheme, r.hostname, r.reqPath),
			Headers:       SanitizeHeaders(r.reqHeaders),
			Body:          reqBodyPtr,
			BodyTruncated: r.reqBodyTruncated,
		},
		Response: CapturedResponse{
			StatusCode:    r.resStatusCode,
			StatusMessage: r.resStatusMessage,
			Headers:       SanitizeHeaders(r.resHeaders),
			Body:          resBodyPtr,
			BodyTruncated: r.resBodyTruncated,
		},
		DurationMs:    time.Since(r.startTime).Milliseconds(),
		BytesReceived: r.bytesReceived,
		BytesSent:     r.bytesSent,
		IsStreaming:   isStreaming,
		Error:         r.errMsg,
		Usage:         usage,
	}
	return record
}

func (r *TrafficRecorder) parseRequestHeaders(raw string) {
	lines := strings.Split(raw, "\r\n")
	if len(lines) > 0 {
		parts := strings.Split(lines[0], " ")
		if len(parts) >= 1 {
			r.reqMethod = parts[0]
		}
		if len(parts) >= 2 {
			r.reqPath = parts[1]
		}
	}
	if len(lines) > 1 {
		r.reqHeaders = parseHeaderLines(lines[1:])
	}
	r.reqChunked = strings.Contains(strings.ToLower(r.reqHeaders["transfer-encoding"]), "chunked")
	if length, err := strconv.Atoi(r.reqHeaders["content-length"]); err == nil && length > 0 {
		r.reqLength = length
	}
}

func (r *TrafficRecorder) parseResponseHeaders(raw string) {
	lines := strings.Split(raw, "\r\n")
	if len(lines) > 0 {
		if m := httpStatusLineRe.FindStringSubmatch(lines[0]); len(m) >= 3 {
			r.resStatusCode, _ = strconv.Atoi(m[1])
			r.resStatusMessage = strings.TrimRight(m[2], "\r")
		}
	}
	if len(lines) > 1 {
		r.resHeaders = parseHeaderLines(lines[1:])
	}
	r.resChunked = strings.Contains(strings.ToLower(r.resHeaders["transfer-encoding"]), "chunked")
}

func (r *TrafficRecorder) appendReqBody(data []byte) {
	// Only the declared length is body. The headers of a request that follows
	// at once must not be stored as text.
	if rest := r.reqLength - r.reqRawBytes; !r.reqChunked && r.resStatusCode != 101 && len(data) > rest {
		r.reqDropping = len(bytes.TrimLeft(data[rest:], "\r\n")) > 0
		data = data[:rest]
	}
	r.reqRawBytes += len(data)
	chunk := data
	if r.reqChunked {
		// Framing is followed past truncation to find where the request ends.
		chunk = dechunkBytes(data, &r.reqChunkState)
	}
	if r.reqBodyTruncated {
		return
	}
	r.reqBodyBytesRead += len(chunk)
	if r.reqBodyBytesRead > r.maxBodySize {
		remaining := r.maxBodySize - r.reqBody.Len()
		if remaining > 0 {
			if remaining > len(chunk) {
				remaining = len(chunk)
			}
			r.reqBody.Write(chunk[:remaining])
		}
		r.reqBodyTruncated = true
		return
	}
	if len(chunk) > 0 {
		r.reqBody.Write(chunk)
	}
}

func (r *TrafficRecorder) appendResBody(data []byte) {
	if r.resBodyTruncated {
		return
	}
	chunk := data
	if r.resChunked {
		chunk = dechunkBytes(data, &r.resChunkState)
	}
	r.resBodyBytesRead += len(chunk)
	if r.resBodyBytesRead > r.maxBodySize {
		remaining := r.maxBodySize - r.resBodyBuf.Len()
		if remaining > 0 {
			if remaining > len(chunk) {
				remaining = len(chunk)
			}
			r.resBodyBuf.Write(chunk[:remaining])
		}
		r.resBodyTruncated = true
		return
	}
	if len(chunk) > 0 {
		r.resBodyBuf.Write(chunk)
	}
}

func (r *TrafficRecorder) decodeResponseBody() (string, bool) {
	raw := r.resBodyBuf.Bytes()
	if len(raw) == 0 {
		return "", false
	}
	encoding := strings.ToLower(r.resHeaders["content-encoding"])
	limit := int64(r.maxBodySize)

	switch {
	case strings.Contains(encoding, "gzip"):
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err == nil {
			defer gr.Close()
			if out, truncated, ok := readCapped(gr, limit); ok {
				return string(out), truncated
			}
		}
	case strings.Contains(encoding, "br"):
		br := brotli.NewReader(bytes.NewReader(raw))
		if out, truncated, ok := readCapped(br, limit); ok {
			return string(out), truncated
		}
	case strings.Contains(encoding, "deflate"):
		zr, err := zlib.NewReader(bytes.NewReader(raw))
		if err == nil {
			defer zr.Close()
			if out, truncated, ok := readCapped(zr, limit); ok {
				return string(out), truncated
			}
		} else {
			fr := flate.NewReader(bytes.NewReader(raw))
			defer fr.Close()
			if out, truncated, ok := readCapped(fr, limit); ok {
				return string(out), truncated
			}
		}
	}
	return string(raw), false
}

func readCapped(reader io.Reader, limit int64) ([]byte, bool, bool) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, false, false
	}
	if int64(len(data)) > limit {
		return data[:limit], true, true
	}
	return data, false, true
}

func (r *TrafficRecorder) extractUsage(body string) *CapturedUsage {
	if body == "" {
		return nil
	}
	switch r.provider {
	case ProviderAnthropic:
		return extractAnthropicUsage(body)
	case ProviderOpenAI, ProviderOpenRouter:
		return extractOpenAIUsage(body)
	case ProviderGoogle:
		return extractGoogleUsage(body)
	default:
		return nil
	}
}

func extractAnthropicUsage(body string) *CapturedUsage {
	type usageFields struct {
		InputTokens              *int `json:"input_tokens"`
		OutputTokens             *int `json:"output_tokens"`
		CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	}
	type ssePayload struct {
		Type    string `json:"type"`
		Message *struct {
			Usage *usageFields `json:"usage"`
		} `json:"message"`
		Usage *usageFields `json:"usage"`
	}

	var usage *CapturedUsage
	for _, rawLine := range strings.Split(body, "\n") {
		line, ok := strings.CutPrefix(rawLine, "data:")
		if !ok {
			continue
		}
		var parsed ssePayload
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			continue
		}
		if parsed.Type == "message_start" && parsed.Message != nil && parsed.Message.Usage != nil {
			u := parsed.Message.Usage
			usage = &CapturedUsage{
				InputTokens:         u.InputTokens,
				OutputTokens:        u.OutputTokens,
				CacheReadTokens:     u.CacheReadInputTokens,
				CacheCreationTokens: u.CacheCreationInputTokens,
			}
		}
		if parsed.Type == "message_delta" && parsed.Usage != nil {
			if usage == nil {
				usage = &CapturedUsage{}
			}
			if parsed.Usage.OutputTokens != nil {
				usage.OutputTokens = parsed.Usage.OutputTokens
			}
		}
	}
	if usage != nil {
		return usage
	}

	var nonSSE struct {
		Usage *usageFields `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body), &nonSSE); err == nil && nonSSE.Usage != nil {
		u := nonSSE.Usage
		return &CapturedUsage{
			InputTokens:         u.InputTokens,
			OutputTokens:        u.OutputTokens,
			CacheReadTokens:     u.CacheReadInputTokens,
			CacheCreationTokens: u.CacheCreationInputTokens,
		}
	}
	return nil
}

func extractOpenAIUsage(body string) *CapturedUsage {
	return latestUsage(body, func(data []byte) *CapturedUsage {
		var parsed struct {
			Usage *struct {
				PromptTokens     *int `json:"prompt_tokens"`
				CompletionTokens *int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil || parsed.Usage == nil {
			return nil
		}
		return &CapturedUsage{InputTokens: parsed.Usage.PromptTokens, OutputTokens: parsed.Usage.CompletionTokens}
	})
}

func extractGoogleUsage(body string) *CapturedUsage {
	return latestUsage(body, func(data []byte) *CapturedUsage {
		var parsed struct {
			UsageMetadata *struct {
				PromptTokenCount     *int `json:"promptTokenCount"`
				CandidatesTokenCount *int `json:"candidatesTokenCount"`
			} `json:"usageMetadata"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil || parsed.UsageMetadata == nil {
			return nil
		}
		return &CapturedUsage{InputTokens: parsed.UsageMetadata.PromptTokenCount, OutputTokens: parsed.UsageMetadata.CandidatesTokenCount}
	})
}

// Usage may arrive in ordinary JSON or the last nonempty counters of an
// event stream. A space after the SSE data field is optional.
func latestUsage(body string, decode func([]byte) *CapturedUsage) *CapturedUsage {
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		return decode([]byte(body))
	}
	lines := strings.Split(body, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		data, ok := strings.CutPrefix(lines[i], "data:")
		if !ok {
			continue
		}
		if u := decode([]byte(data)); u != nil && (u.InputTokens != nil || u.OutputTokens != nil) {
			return u
		}
	}
	return nil
}

func parseHeaderLines(lines []string) map[string]string {
	headers := make(map[string]string, len(lines))
	for _, line := range lines {
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := strings.TrimSpace(line[colon+1:])
		if key != "" {
			headers[key] = val
		}
	}
	return headers
}

// dechunkBytes incrementally decodes HTTP/1.1 Transfer-Encoding: chunked bytes,
// safely handling arbitrary chunk boundaries (including split \r\n sequences).
func dechunkBytes(data []byte, state *chunkParseState) []byte {
	var out bytes.Buffer
	pos := 0
	for pos < len(data) {
		switch state.phase {
		case chunkPhaseSize:
			nl := bytes.IndexByte(data[pos:], '\n')
			count := nl
			if count < 0 {
				count = len(data) - pos
			}
			if count > 1024-len(state.sizeBuf) {
				state.phase = chunkPhaseDone
				return out.Bytes()
			}
			state.sizeBuf = append(state.sizeBuf, data[pos:pos+count]...)
			if nl < 0 {
				return out.Bytes()
			}
			pos += nl + 1
			rawSize, valid := strings.CutSuffix(string(state.sizeBuf), "\r")
			if !valid {
				state.phase = chunkPhaseDone
				return out.Bytes()
			}
			rawSize = strings.TrimSpace(rawSize)
			if semi := strings.IndexByte(rawSize, ';'); semi >= 0 {
				rawSize = strings.TrimSpace(rawSize[:semi])
			}
			state.sizeBuf = state.sizeBuf[:0]
			size, err := strconv.ParseInt(rawSize, 16, strconv.IntSize)
			if err != nil || size < 0 {
				state.phase = chunkPhaseDone
				return out.Bytes()
			}
			if size == 0 {
				state.phase = chunkPhaseTrailer
				continue
			}
			state.remaining = int(size)
			state.phase = chunkPhaseData

		case chunkPhaseData:
			avail := len(data) - pos
			take := state.remaining
			if take > avail {
				take = avail
			}
			out.Write(data[pos : pos+take])
			pos += take
			state.remaining -= take
			if state.remaining == 0 {
				state.phase = chunkPhaseDataCR
			}

		case chunkPhaseDataCR:
			if data[pos] == '\r' {
				pos++
				state.phase = chunkPhaseDataLF
			} else if data[pos] == '\n' {
				pos++
				state.phase = chunkPhaseSize
			} else {
				state.phase = chunkPhaseSize
			}

		case chunkPhaseDataLF:
			if data[pos] == '\n' {
				pos++
			}
			state.phase = chunkPhaseSize

		case chunkPhaseTrailer:
			// The zero size is followed by optional trailer fields and an empty
			// line. Do not treat split trailers as another request on this tunnel.
			switch data[pos] {
			case '\n':
				if !state.trailerData {
					state.phase = chunkPhaseDone
				}
				state.trailerData = false
			case '\r':
			default:
				state.trailerData = true
			}
			pos++
		case chunkPhaseDone:
			return out.Bytes()
		}
	}
	return out.Bytes()
}
