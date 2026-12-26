package types

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const ProviderAuthErrorPrefix = "Authentication failed for "

// ProviderAuthError represents an authentication or missing-credential error from a provider CLI/SDK.
type ProviderAuthError struct {
	Msg string
}

func (e *ProviderAuthError) Error() string {
	return e.Msg
}

// ProviderFailure classifies structured or textual failures from provider CLIs/APIs.
type ProviderFailure struct {
	Kind           string // "quota" | "rate_limit" | "auth" | "missing_credentials" | "missing_session" | "model_not_found" | "provider_error"
	Reason         string
	StatusCode     int
	ProviderStatus string
}

func ProviderAuthFailureMessage(providerLabel, reason string) string {
	return fmt.Sprintf("Authentication failed for %s: %s. Check the configured %s credentials, then reconnect or re-authenticate.", providerLabel, reason, providerLabel)
}

func IsProviderAuthFailureMessage(msg string) bool {
	return strings.HasPrefix(msg, ProviderAuthErrorPrefix)
}

var (
	ansiStripRe      = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\)|[PX^_][^\x1b]*(?:\x1b\\)|[()#][0-9A-Za-z]|[=>78])`)
	multiSpaceRe     = regexp.MustCompile(`[ \t\r\f]+`)
	httpStatusCodeRe = regexp.MustCompile(`(?i)(?:^|[\s{,])(?:"?(?:statusCode|status|code)"?\s*[:=]\s*"?|status(?:Code)?\s+|HTTP(?:/\d(?:\.\d)?)?(?:\s+|:\s*))([45]\d{2})\b(?:$|[^.]|\.(?:$|\D))`)
	providerStatusRe = regexp.MustCompile(`(?i)\b(?:status|code)"?\s*[:=]\s*"?([A-Z_]{3,})"?`)
	threeDigitRe     = regexp.MustCompile(`^\d{3}$`)
	http4xx5xxRe     = regexp.MustCompile(`^[45]\d{2}$`)

	quotaRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:RESOURCE_EXHAUSTED|MODEL_CAPACITY_EXHAUSTED|TerminalQuotaError)\b`),
		regexp.MustCompile(`(?i)\b(?:insufficient_quota|exceeded your current quota)\b`),
		regexp.MustCompile(`(?i)\b(?:credit_balance_exhausted|no credits remaining|out of credits|insufficient credits)\b`),
		regexp.MustCompile(`(?i)\bquota (?:exceeded|exhausted|will reset)\b`),
		regexp.MustCompile(`(?i)\bexhausted your (?:daily quota|capacity)\b`),
		regexp.MustCompile(`(?i)\bquota/rate limit exhausted\b`),
		regexp.MustCompile(`(?i)\bgenerate_content_free_tier_requests\b`),
	}
	rateLimitRe = regexp.MustCompile(`(?i)\brate limit(?:ed)?\b`)

	authFailureRules = []struct {
		re     *regexp.Regexp
		kind   string
		reason string
	}{
		{regexp.MustCompile(`(?i)\bunauthorized\b`), "auth", "the credentials were rejected"},
		{regexp.MustCompile(`(?i)\bforbidden\b`), "auth", "the credentials do not have access"},
		{regexp.MustCompile(`(?i)\b(?:invalid|incorrect|malformed|expired|revoked)[^\n]{0,100}\b(?:api[\s_-]?key|key|token|credential|credentials|auth|oauth)\b`), "auth", "the API key or token is invalid"},
		{regexp.MustCompile(`(?i)\b(?:api[\s_-]?key|key|token|credential|credentials|auth|oauth)[^\n]{0,100}\b(?:invalid|incorrect|malformed|expired|revoked)\b`), "auth", "the API key or token is invalid"},
		{regexp.MustCompile(`(?i)\b(?:invalid_api_key|authentication_error|auth_error|invalid x-api-key)\b`), "auth", "the API key or token is invalid"},
		{regexp.MustCompile(`(?i)\b(?:no|missing)[^\n]{0,80}\b(?:api[\s_-]?key|token|credential|credentials)\b`), "missing_credentials", "credentials are missing"},
		{regexp.MustCompile(`(?i)\b(?:api[\s_-]?key|token|credential|credentials)[^\n]{0,80}\b(?:is|are)?[ \t]*missing\b`), "missing_credentials", "credentials are missing"},
		{regexp.MustCompile(`(?i)\b(?:not authenticated|authentication required|login required|not logged in|please (?:log in|login|sign in|authenticate))\b`), "auth", "the provider requires authentication"},
	}

	missingSessionRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)No conversation found with session ID:`),
		regexp.MustCompile(`(?i)\b(conversation|session)\b[^\n]*\b(not found|missing)\b`),
		regexp.MustCompile(`(?i)\b(failed|unable)\b[^\n]*\b(resume|continue)\b`),
	}

	modelNotFoundRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:ModelNotFoundError|model_not_found|requested entity was not found)\b`),
		regexp.MustCompile(`(?i)\bmodel\b[^\n]{0,100}\bnot found\b`),
	}

	genericProviderErrRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bAI_APICallError\b`),
		regexp.MustCompile(`(?i)\bstream error\b`),
		regexp.MustCompile(`(?i)\bprovider request failed\b`),
		regexp.MustCompile(`(?i)\bprovider error\b`),
	}
)

// StripANSI removes terminal ANSI/OSC escape sequences from text.
func StripANSI(s string) string {
	return ansiStripRe.ReplaceAllString(s, "")
}

// IsMissingSessionError checks if output matches any missing-session pattern.
func IsMissingSessionError(output string) bool {
	for _, re := range missingSessionRes {
		if re.MatchString(output) {
			return true
		}
	}
	return false
}

func extractErrorJSON(output string) any {
	startSearch := 0
	if idx := strings.Index(output, "error="); idx >= 0 {
		startSearch = idx + 6
	}
	braceStart := strings.IndexByte(output[startSearch:], '{')
	if braceStart < 0 {
		return nil
	}
	braceStart += startSearch

	depth := 0
	inString := false
	escaped := false
	for i := braceStart; i < len(output); i++ {
		ch := output[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				var parsed any
				if err := json.Unmarshal([]byte(output[braceStart:i+1]), &parsed); err == nil {
					return parsed
				}
				return nil
			}
		}
	}
	return nil
}

func collectPrimitives(v any, out *[]string) {
	switch val := v.(type) {
	case string:
		*out = append(*out, val)
	case float64:
		*out = append(*out, strconv.FormatFloat(val, 'f', -1, 64))
	case bool:
		*out = append(*out, strconv.FormatBool(val))
	case map[string]any:
		for _, child := range val {
			collectPrimitives(child, out)
		}
	case []any:
		for _, child := range val {
			collectPrimitives(child, out)
		}
	}
}

func findFirstField(v any, names ...string) any {
	switch val := v.(type) {
	case map[string]any:
		for _, n := range names {
			if f, ok := val[n]; ok && f != nil {
				return f
			}
		}
		for _, child := range val {
			if res := findFirstField(child, names...); res != nil {
				return res
			}
		}
	case []any:
		for _, child := range val {
			if res := findFirstField(child, names...); res != nil {
				return res
			}
		}
	}
	return nil
}

// DetectProviderFailure classifies provider CLI/SDK error output with exact parity to shared/provider-auth-errors.ts.
func DetectProviderFailure(output string) *ProviderFailure {
	structured := extractErrorJSON(output)
	var leaves []string
	if structured != nil {
		collectPrimitives(structured, &leaves)
	}
	combined := strings.Join(leaves, "\n") + "\n" + output
	cleaned := StripANSI(combined)
	normalized := strings.TrimSpace(multiSpaceRe.ReplaceAllString(cleaned, " "))
	if normalized == "" {
		return nil
	}

	statusCode := 0
	if rawSC := findFirstField(structured, "statusCode", "status"); rawSC != nil {
		switch sc := rawSC.(type) {
		case float64:
			if sc >= 400 && sc < 600 && float64(int(sc)) == sc {
				statusCode = int(sc)
			}
		case string:
			if http4xx5xxRe.MatchString(sc) {
				statusCode, _ = strconv.Atoi(sc)
			}
		}
	}
	if statusCode == 0 {
		if m := httpStatusCodeRe.FindStringSubmatch(normalized); len(m) >= 2 {
			statusCode, _ = strconv.Atoi(m[1])
		}
	}

	providerStatus := ""
	if rawPS := findFirstField(structured, "status"); rawPS != nil {
		if s, ok := rawPS.(string); ok && !threeDigitRe.MatchString(s) {
			providerStatus = s
		}
	}
	if providerStatus == "" {
		if m := providerStatusRe.FindStringSubmatch(normalized); len(m) >= 2 && !threeDigitRe.MatchString(m[1]) {
			providerStatus = m[1]
		}
	}

	reasonFor := func(fallback string) string {
		if providerStatus != "" {
			return providerStatus
		}
		if statusCode != 0 {
			return fmt.Sprintf("HTTP %d", statusCode)
		}
		return fallback
	}

	for _, re := range quotaRes {
		if re.MatchString(normalized) {
			return &ProviderFailure{
				Kind:           "quota",
				Reason:         reasonFor("quota exhausted"),
				StatusCode:     statusCode,
				ProviderStatus: providerStatus,
			}
		}
	}

	if statusCode == 429 || rateLimitRe.MatchString(normalized) {
		return &ProviderFailure{
			Kind:           "rate_limit",
			Reason:         reasonFor("provider request failed"),
			StatusCode:     statusCode,
			ProviderStatus: providerStatus,
		}
	}

	if statusCode == 401 || statusCode == 403 {
		reason := "the credentials were rejected"
		if statusCode == 403 {
			reason = "the credentials do not have access"
		}
		return &ProviderFailure{Kind: "auth", Reason: reason, StatusCode: statusCode, ProviderStatus: providerStatus}
	}

	for _, rule := range authFailureRules {
		if rule.re.MatchString(normalized) {
			return &ProviderFailure{
				Kind:           rule.kind,
				Reason:         rule.reason,
				StatusCode:     statusCode,
				ProviderStatus: providerStatus,
			}
		}
	}

	if IsMissingSessionError(normalized) {
		return &ProviderFailure{
			Kind:           "missing_session",
			Reason:         "session is missing",
			StatusCode:     statusCode,
			ProviderStatus: providerStatus,
		}
	}

	for _, re := range modelNotFoundRes {
		if re.MatchString(normalized) {
			return &ProviderFailure{
				Kind:           "model_not_found",
				Reason:         "model was not found",
				StatusCode:     statusCode,
				ProviderStatus: providerStatus,
			}
		}
	}

	for _, re := range genericProviderErrRes {
		if re.MatchString(normalized) {
			return &ProviderFailure{
				Kind:           "provider_error",
				Reason:         reasonFor("provider request failed"),
				StatusCode:     statusCode,
				ProviderStatus: providerStatus,
			}
		}
	}

	return nil
}

// DetectProviderAuthFailure returns a *ProviderAuthError if output indicates auth or missing-credentials failure.
func DetectProviderAuthFailure(providerLabel, output string) *ProviderAuthError {
	f := DetectProviderFailure(output)
	if f == nil || (f.Kind != "auth" && f.Kind != "missing_credentials") {
		return nil
	}
	return &ProviderAuthError{
		Msg: ProviderAuthFailureMessage(providerLabel, f.Reason),
	}
}
