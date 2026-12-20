package playgrounds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PreviewDiagnosticSeverity is the severity level of a preview diagnostic issue.
type PreviewDiagnosticSeverity string

const (
	SeverityInfo    PreviewDiagnosticSeverity = "info"
	SeverityWarning PreviewDiagnosticSeverity = "warning"
	SeverityError   PreviewDiagnosticSeverity = "error"
)

// PreviewDiagnosticIssue represents a single diagnostic finding.
type PreviewDiagnosticIssue struct {
	Code     string                    `json:"code"`
	Severity PreviewDiagnosticSeverity `json:"severity"`
	Title    string                    `json:"title"`
	Detail   string                    `json:"detail"`
}

// PreviewDiagnosticRedirect records one observed redirect hop.
type PreviewDiagnosticRedirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`
}

// PreviewDiagnosticsResult matches preview-diagnostics.ts output contract.
type PreviewDiagnosticsResult struct {
	URL         string                      `json:"url"`
	FinalURL    string                      `json:"finalUrl"`
	NextURL     string                      `json:"nextUrl,omitempty"`
	OK          bool                        `json:"ok"`
	Status      *int                        `json:"status,omitempty"`
	StatusText  *string                     `json:"statusText,omitempty"`
	Reachable   bool                        `json:"reachable"`
	Displayable bool                        `json:"displayable"`
	Redirects   []PreviewDiagnosticRedirect `json:"redirects"`
	Issues      []PreviewDiagnosticIssue    `json:"issues"`
}

const (
	// PreviewMaxRedirects allows up to 5 redirects (6 total probes).
	PreviewMaxRedirects = 5
	// PreviewProbeTimeout is the per-probe HTTP timeout (5s).
	PreviewProbeTimeout = 5 * time.Second
	// PreviewProbeUserAgent is sent on every diagnostic probe.
	PreviewProbeUserAgent = "fibe-agent-preview-diagnostics/1.0"
)

var (
	httpSchemePrefixRe = regexp.MustCompile(`(?i)^https?://`)
	certErrorRe        = regexp.MustCompile(`(?i)(certificate|cert|self-signed|unable to get local issuer|unknown ca|expired)`)
)

// NormalizeProbeURL normalizes a user-supplied preview URL following WHATWG URL semantics
// (prepending https:// when missing, requiring http/https, normalizing empty path to "/").
func NormalizeProbeURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("Preview URL is required")
	}
	withScheme := trimmed
	if !httpSchemePrefixRe.MatchString(trimmed) {
		// Reject explicit non-http schemes like "ftp://..." or "javascript:...".
		if hasExplicitScheme(trimmed) {
			return "", errors.New("Preview URL must use http or https")
		}
		withScheme = "https://" + trimmed
	}
	parsed, err := parseStrictHTTPURL(withScheme)
	if err != nil {
		return "", err
	}
	return normalizeParsedURL(parsed), nil
}

func hasExplicitScheme(raw string) bool {
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return false
	}
	scheme := raw[:colon]
	// Distinguish host:port (like "localhost:3000" or "app.test:8080") from non-http schemes.
	rest := raw[colon+1:]
	if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
		// Check if port digits followed by end or '/' or '?' or '#'.
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == len(rest) || rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
			return false
		}
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func parseStrictHTTPURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("Preview URL must use http or https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return nil, errors.New("Invalid URL")
	}
	// Reject malformed bracketed IPv6 or stray brackets in host.
	host := parsed.Host
	if strings.ContainsAny(host, "[]") {
		if !strings.HasPrefix(host, "[") || !strings.Contains(host, "]") {
			return nil, errors.New("Invalid URL")
		}
	}
	parsed.Scheme = scheme
	return parsed, nil
}

func normalizeParsedURL(u *url.URL) string {
	cp := *u
	cp.Scheme = strings.ToLower(cp.Scheme)
	hostname := strings.ToLower(cp.Hostname())
	port := cp.Port()
	if (cp.Scheme == "http" && port == "80") || (cp.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		hostname = "[" + hostname + "]"
	}
	if port != "" {
		cp.Host = hostname + ":" + port
	} else {
		cp.Host = hostname
	}
	if cp.Path == "" {
		cp.Path = "/"
	}
	return cp.String()
}

// DiagnosePreviewURL runs the 6-probe preview diagnostics check using a default HTTP client.
func DiagnosePreviewURL(ctx context.Context, rawURL string) (PreviewDiagnosticsResult, error) {
	return DiagnosePreviewURLWithClient(ctx, rawURL, nil)
}

// DiagnosePreviewURLWithClient runs the 6-probe preview diagnostics check using the given
// HTTP client's Transport (forcing manual redirect handling and 5s per-probe timeouts).
func DiagnosePreviewURLWithClient(ctx context.Context, rawURL string, client *http.Client) (PreviewDiagnosticsResult, error) {
	normalized, err := NormalizeProbeURL(rawURL)
	if err != nil {
		return PreviewDiagnosticsResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var transport http.RoundTripper = http.DefaultTransport
	if client != nil && client.Transport != nil {
		transport = client.Transport
	}

	base := PreviewDiagnosticsResult{
		URL:         normalized,
		FinalURL:    normalized,
		OK:          false,
		Reachable:   false,
		Displayable: false,
		Redirects:   []PreviewDiagnosticRedirect{},
		Issues:      []PreviewDiagnosticIssue{},
	}

	currentURL := normalized
	var lastResp *http.Response
	var nextURL string
	visited := make(map[string]bool)

	for redirectCount := 0; redirectCount <= PreviewMaxRedirects; redirectCount++ {
		visited[currentURL] = true

		reqCtx, cancel := context.WithTimeout(ctx, PreviewProbeTimeout)
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, currentURL, nil)
		if reqErr != nil {
			cancel()
			return unreachableResult(base, currentURL, reqErr), nil
		}
		req.Header.Set("Cache-Control", "no-cache")
		req.Header.Set("User-Agent", PreviewProbeUserAgent)

		// Use RoundTrip directly rather than http.Client.Do so malformed Location headers
		// on 3xx responses are returned to us as invalid_redirect instead of client errors.
		resp, fetchErr := transport.RoundTrip(req)
		if fetchErr != nil {
			cancel()
			return unreachableResult(base, currentURL, fetchErr), nil
		}
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
		}
		cancel()
		lastResp = resp

		if !isRedirectStatus(resp.StatusCode) {
			break
		}
		location := resp.Header.Get("Location")
		if location == "" {
			break
		}

		resolvedNext, resolveErr := resolveRedirectLocation(currentURL, location)
		if resolveErr != nil {
			base.Issues = append(base.Issues, PreviewDiagnosticIssue{
				Code:     "invalid_redirect",
				Severity: SeverityError,
				Title:    "Invalid redirect",
				Detail:   "The response contains an invalid or unsupported Location.",
			})
			break
		}

		nextURL = resolvedNext
		base.Redirects = append(base.Redirects, PreviewDiagnosticRedirect{
			From:   currentURL,
			To:     nextURL,
			Status: resp.StatusCode,
		})
		if visited[nextURL] {
			base.Issues = append(base.Issues, PreviewDiagnosticIssue{
				Code:     "redirect_cycle",
				Severity: SeverityError,
				Title:    "Redirect cycle",
				Detail:   "The response redirects to a URL already fetched.",
			})
			break
		}
		if redirectCount == PreviewMaxRedirects {
			break
		}
		currentURL = nextURL
		nextURL = ""
	}

	if lastResp == nil {
		return base, nil
	}

	finalURL := currentURL
	status := lastResp.StatusCode
	statusText := extractStatusText(lastResp)

	issues := make([]PreviewDiagnosticIssue, 0, len(base.Issues)+8)
	issues = append(issues, base.Issues...)
	issues = append(issues, diagnoseURLShape(normalized, finalURL, base.Redirects)...)
	issues = append(issues, diagnoseFrameHeaders(lastResp.Header)...)
	issues = append(issues, diagnoseCookies(lastResp.Header, finalURL)...)
	issues = append(issues, diagnoseCORS(lastResp.Header)...)
	issues = append(issues, diagnoseStatus(status, statusText)...)

	displayBlocked := false
	for _, issue := range issues {
		if strings.HasPrefix(issue.Code, "iframe_") && issue.Severity == SeverityError {
			displayBlocked = true
			break
		}
	}

	okStatus := status >= 200 && status < 300
	return PreviewDiagnosticsResult{
		URL:         normalized,
		FinalURL:    finalURL,
		NextURL:     nextURL,
		OK:          okStatus && !displayBlocked,
		Status:      &status,
		StatusText:  &statusText,
		Reachable:   true,
		Displayable: !displayBlocked,
		Redirects:   base.Redirects,
		Issues:      issues,
	}, nil
}

func unreachableResult(base PreviewDiagnosticsResult, currentURL string, err error) PreviewDiagnosticsResult {
	detail := "The preview URL could not be fetched."
	if err != nil && err.Error() != "" {
		detail = err.Error()
	}
	issues := append([]PreviewDiagnosticIssue(nil), base.Issues...)
	if certIssue := diagnoseCertificateFailure(detail); certIssue != nil {
		issues = append(issues, *certIssue)
	}
	issues = append(issues, PreviewDiagnosticIssue{
		Code:     "preview_unreachable",
		Severity: SeverityError,
		Title:    "Preview is unreachable",
		Detail:   detail,
	})
	base.FinalURL = currentURL
	base.Issues = issues
	return base
}

func diagnoseCertificateFailure(message string) *PreviewDiagnosticIssue {
	if !certErrorRe.MatchString(message) {
		return nil
	}
	return &PreviewDiagnosticIssue{
		Code:     "preview_tls_untrusted_in_agent_container",
		Severity: SeverityWarning,
		Title:    "Preview TLS is not trusted inside the agent container",
		Detail:   "Local development HTTPS may use a certificate the agent container does not trust. Disable local HTTPS for development or install the local CA in the container.",
	}
}

func resolveRedirectLocation(currentURL, location string) (string, error) {
	base, err := url.Parse(currentURL)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	target := base.ResolveReference(ref)
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("unsupported redirect")
	}
	if target.Host == "" || target.Hostname() == "" {
		return "", errors.New("invalid redirect host")
	}
	return normalizeParsedURL(target), nil
}

func extractStatusText(resp *http.Response) string {
	statusText := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	if statusText == "" {
		statusText = http.StatusText(resp.StatusCode)
	}
	return statusText
}

func diagnoseURLShape(originalURL, finalURL string, redirects []PreviewDiagnosticRedirect) []PreviewDiagnosticIssue {
	var issues []PreviewDiagnosticIssue
	orig, err1 := url.Parse(originalURL)
	final, err2 := url.Parse(finalURL)
	if err1 != nil || err2 != nil {
		return issues
	}

	origProto := strings.ToLower(orig.Scheme)
	finalProto := strings.ToLower(final.Scheme)

	if origProto == "http" {
		issues = append(issues, PreviewDiagnosticIssue{
			Code:     "url_insecure_http",
			Severity: SeverityWarning,
			Title:    "Preview uses HTTP",
			Detail:   "Secure cookies, CHIPS/Partitioned cookies, and many browser APIs require HTTPS.",
		})
	}
	if origProto == "https" && finalProto == "http" {
		issues = append(issues, PreviewDiagnosticIssue{
			Code:     "redirect_downgrade_http",
			Severity: SeverityError,
			Title:    "Redirect downgrades to HTTP",
			Detail:   "The preview starts on HTTPS but redirects to HTTP, which will break Secure cookies and can be blocked by browsers.",
		})
	}
	if len(redirects) > PreviewMaxRedirects {
		issues = append(issues, PreviewDiagnosticIssue{
			Code:     "too_many_redirects",
			Severity: SeverityError,
			Title:    "Too many redirects",
			Detail:   fmt.Sprintf("The preview redirected more than %d times.", PreviewMaxRedirects),
		})
	}
	if orig.Hostname() != final.Hostname() {
		issues = append(issues, PreviewDiagnosticIssue{
			Code:     "redirect_cross_host",
			Severity: SeverityInfo,
			Title:    "Preview redirects to another host",
			Detail:   fmt.Sprintf("The preview starts at %s and ends at %s. Check cookie domains and callback URLs.", orig.Hostname(), final.Hostname()),
		})
	}
	return issues
}

func diagnoseFrameHeaders(headers http.Header) []PreviewDiagnosticIssue {
	var issues []PreviewDiagnosticIssue

	xfo := strings.TrimSpace(headers.Get("X-Frame-Options"))
	if xfo != "" {
		norm := strings.ToLower(xfo)
		if norm == "deny" || norm == "sameorigin" || strings.HasPrefix(norm, "allow-from") {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "iframe_x_frame_options",
				Severity: SeverityError,
				Title:    "Iframe is blocked by X-Frame-Options",
				Detail:   fmt.Sprintf("The preview responds with X-Frame-Options: %s. It may not render inside fibe-agent.", xfo),
			})
		}
	}

	csp := strings.TrimSpace(headers.Get("Content-Security-Policy"))
	if csp != "" {
		var frameAncestors string
		for _, part := range strings.Split(csp, ";") {
			trimmed := strings.TrimSpace(part)
			if strings.HasPrefix(strings.ToLower(trimmed), "frame-ancestors") {
				frameAncestors = trimmed
				break
			}
		}
		if frameAncestors != "" {
			norm := strings.ToLower(frameAncestors)
			if strings.Contains(norm, "'none'") || strings.Contains(norm, "'self'") {
				issues = append(issues, PreviewDiagnosticIssue{
					Code:     "iframe_csp_frame_ancestors",
					Severity: SeverityError,
					Title:    "Iframe is blocked by CSP",
					Detail:   fmt.Sprintf("The preview responds with %s. Allow the fibe host in frame-ancestors to embed it.", frameAncestors),
				})
			} else {
				issues = append(issues, PreviewDiagnosticIssue{
					Code:     "iframe_csp_frame_ancestors_restricted",
					Severity: SeverityInfo,
					Title:    "Iframe CSP is restricted",
					Detail:   fmt.Sprintf("The preview sets %s. Confirm the fibe host is included.", frameAncestors),
				})
			}
		}
	}

	return issues
}

func diagnoseCookies(headers http.Header, finalURL string) []PreviewDiagnosticIssue {
	final, err := url.Parse(finalURL)
	if err != nil {
		return nil
	}
	finalScheme := strings.ToLower(final.Scheme)
	finalHost := final.Hostname()

	var issues []PreviewDiagnosticIssue
	for _, rawCookie := range headers.Values("Set-Cookie") {
		name, attrs := parseSetCookieAttrs(rawCookie)
		if name == "" {
			continue
		}
		_, secure := attrs["secure"]
		sameSite := strings.ToLower(attrs["samesite"])
		_, partitioned := attrs["partitioned"]
		domain := attrs["domain"]

		if secure && finalScheme != "https" {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "cookie_secure_over_http",
				Severity: SeverityWarning,
				Title:    "Secure cookie on HTTP preview",
				Detail:   fmt.Sprintf("%s is Secure but the final preview URL is HTTP, so the browser will not store it.", name),
			})
		}
		if sameSite == "none" && !secure {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "cookie_samesite_none_without_secure",
				Severity: SeverityError,
				Title:    "SameSite=None cookie misses Secure",
				Detail:   fmt.Sprintf("%s uses SameSite=None without Secure. Modern browsers reject this cookie.", name),
			})
		}
		if sameSite == "" {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "cookie_missing_samesite",
				Severity: SeverityInfo,
				Title:    "Cookie has no SameSite attribute",
				Detail:   fmt.Sprintf("%s has no SameSite attribute. In embedded/cross-site preview flows, it may behave as Lax and not be sent where expected.", name),
			})
		}
		if partitioned && !secure {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "cookie_partitioned_without_secure",
				Severity: SeverityError,
				Title:    "Partitioned cookie misses Secure",
				Detail:   fmt.Sprintf("%s uses Partitioned/CHIPS without Secure. Browsers require Secure for Partitioned cookies.", name),
			})
		}
		if partitioned && domain != "" {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "cookie_partitioned_with_domain",
				Severity: SeverityInfo,
				Title:    "Partitioned cookie uses Domain",
				Detail:   fmt.Sprintf("%s is Partitioned and sets Domain=%s. Prefer a host-only __Host- cookie for CHIPS isolation.", name, domain),
			})
		}
		if domain != "" && !cookieDomainMatches(domain, finalHost) {
			issues = append(issues, PreviewDiagnosticIssue{
				Code:     "cookie_domain_mismatch",
				Severity: SeverityError,
				Title:    "Cookie domain does not match preview host",
				Detail:   fmt.Sprintf("%s sets Domain=%s, but the final preview host is %s. The browser will reject it.", name, domain, finalHost),
			})
		}
	}
	return issues
}

func parseSetCookieAttrs(cookie string) (string, map[string]string) {
	rawParts := strings.Split(cookie, ";")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	name, _, _ := strings.Cut(parts[0], "=")
	name = strings.TrimSpace(name)
	attrs := make(map[string]string, len(parts)-1)
	for _, attr := range parts[1:] {
		rawKey, rawVal, _ := strings.Cut(attr, "=")
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if key != "" {
			attrs[key] = strings.TrimSpace(rawVal)
		}
	}
	return name, attrs
}

func cookieDomainMatches(rawDomain, hostname string) bool {
	domain := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rawDomain), "."))
	host := strings.ToLower(hostname)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func diagnoseCORS(headers http.Header) []PreviewDiagnosticIssue {
	allowOrigin := strings.TrimSpace(headers.Get("Access-Control-Allow-Origin"))
	allowCredentials := strings.ToLower(strings.TrimSpace(headers.Get("Access-Control-Allow-Credentials")))
	if allowOrigin == "*" && allowCredentials == "true" {
		return []PreviewDiagnosticIssue{
			{
				Code:     "cors_wildcard_with_credentials",
				Severity: SeverityWarning,
				Title:    "CORS wildcard conflicts with credentials",
				Detail:   "Access-Control-Allow-Origin: * cannot be used with credentialed requests. Use an explicit origin when cookies/auth are needed.",
			},
		}
	}
	return nil
}

func diagnoseStatus(status int, statusText string) []PreviewDiagnosticIssue {
	if status >= 500 {
		return []PreviewDiagnosticIssue{
			{
				Code:     "status_server_error",
				Severity: SeverityError,
				Title:    "Preview server error",
				Detail:   fmt.Sprintf("The preview returned %d %s.", status, statusText),
			},
		}
	}
	if status >= 400 {
		return []PreviewDiagnosticIssue{
			{
				Code:     "status_client_error",
				Severity: SeverityWarning,
				Title:    "Preview returned an error page",
				Detail:   fmt.Sprintf("The preview returned %d %s.", status, statusText),
			},
		}
	}
	return nil
}

func isRedirectStatus(status int) bool {
	return status >= 300 && status < 400
}
