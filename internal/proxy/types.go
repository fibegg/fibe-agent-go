package proxy

import (
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/provider"
)

// ProviderName identifies a known AI provider domain or "unknown".
type ProviderName string

const (
	ProviderAnthropic  ProviderName = "anthropic"
	ProviderOpenAI     ProviderName = "openai"
	ProviderGoogle     ProviderName = "google"
	ProviderOpenRouter ProviderName = "openrouter"
	ProviderUnknown    ProviderName = "unknown"
)

// DefaultMaxBodySize is the default 10 MiB cap for recorded request/response bodies.
const DefaultMaxBodySize = 10 * 1024 * 1024

// ProviderDomainMap maps intercepted provider hostnames to their canonical ProviderName.
var ProviderDomainMap = map[string]ProviderName{
	"api.anthropic.com":                 ProviderAnthropic,
	"api.openai.com":                    ProviderOpenAI,
	"generativelanguage.googleapis.com": ProviderGoogle,
	"openrouter.ai":                     ProviderOpenRouter,
}

// RedactedHeaders lists lowercased HTTP header names whose values are replaced with "[REDACTED]".
var RedactedHeaders = map[string]struct{}{
	"authorization":       {},
	"x-api-key":           {},
	"api-key":             {},
	"x-goog-api-key":      {},
	"cookie":              {},
	"set-cookie":          {},
	"proxy-authorization": {},
}

// CapturedRequest holds the recorded HTTP request fields of a provider call.
type CapturedRequest struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	Body          *string           `json:"body"`
	BodyTruncated bool              `json:"bodyTruncated"`
}

// CapturedResponse holds the recorded HTTP response fields of a provider call.
type CapturedResponse struct {
	StatusCode    int               `json:"statusCode"`
	StatusMessage string            `json:"statusMessage"`
	Headers       map[string]string `json:"headers"`
	Body          *string           `json:"body"`
	BodyTruncated bool              `json:"bodyTruncated"`
}

// CapturedUsage holds extracted token accounting from a captured provider response.
type CapturedUsage struct {
	InputTokens         *int `json:"inputTokens,omitempty"`
	OutputTokens        *int `json:"outputTokens,omitempty"`
	CacheReadTokens     *int `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens *int `json:"cacheCreationTokens,omitempty"`
}

// CapturedProviderRequest matches CapturedProviderRequest in provider-traffic/types.ts.
type CapturedProviderRequest struct {
	ID            string           `json:"id"`
	Timestamp     string           `json:"timestamp"`
	Provider      ProviderName     `json:"provider"`
	Request       CapturedRequest  `json:"request"`
	Response      CapturedResponse `json:"response"`
	DurationMs    int64            `json:"durationMs"`
	BytesReceived int64            `json:"bytesReceived"`
	BytesSent     int64            `json:"bytesSent"`
	IsStreaming   bool             `json:"isStreaming"`
	Error         *string          `json:"error"`
	Usage         *CapturedUsage   `json:"usage,omitempty"`
}

// ResolveProvider maps a hostname to its ProviderName, or ProviderUnknown.
func ResolveProvider(hostname string) ProviderName {
	if p, ok := ProviderDomainMap[hostname]; ok {
		return p
	}
	return ProviderUnknown
}

// IsInterceptedDomain reports whether hostname is a known AI provider domain for TLS MITM.
func IsInterceptedDomain(hostname string) bool {
	_, ok := ProviderDomainMap[hostname]
	return ok
}

// SanitizeHeaders returns a copy of headers with sensitive values replaced by "[REDACTED]",
// preserving original header key casing while matching case-insensitively.
func SanitizeHeaders(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if _, redact := RedactedHeaders[strings.ToLower(k)]; redact {
			out[k] = "[REDACTED]"
		} else {
			out[k] = v
		}
	}
	return out
}

// GetProxyEnv returns HTTP_PROXY, HTTPS_PROXY, and NODE_EXTRA_CA_CERTS when __FIBE_PROXY_PORT is set.
func GetProxyEnv(conversationID string) map[string]string {
	return provider.GetProxyEnv(conversationID)
}
