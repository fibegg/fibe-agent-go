package playgrounds

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeProbeResponse(status int, headers map[string][]string) *http.Response {
	h := make(http.Header)
	for k, vals := range headers {
		for _, v := range vals {
			h.Add(k, v)
		}
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader("")),
	}
}

func issueCodes(res PreviewDiagnosticsResult) []string {
	codes := make([]string, 0, len(res.Issues))
	for _, i := range res.Issues {
		codes = append(codes, i.Code)
	}
	return codes
}

func TestNormalizeProbeURL(t *testing.T) {
	got, err := NormalizeProbeURL("app.example.test")
	require.NoError(t, err)
	require.Equal(t, "https://app.example.test/", got)

	got, err = NormalizeProbeURL("http://localhost:3000")
	require.NoError(t, err)
	require.Equal(t, "http://localhost:3000/", got)

	got, err = NormalizeProbeURL("localhost:3000/app")
	require.NoError(t, err)
	require.Equal(t, "https://localhost:3000/app", got)

	_, err = NormalizeProbeURL("   ")
	require.Error(t, err)
	require.Equal(t, "Preview URL is required", err.Error())

	_, err = NormalizeProbeURL("ftp://example.test")
	require.Error(t, err)
	require.Contains(t, err.Error(), "http or https")
}

func TestPreviewDiagnosticsProbes(t *testing.T) {
	ctx := context.Background()

	t.Run("iframe blocking headers XFO and CSP", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, PreviewProbeUserAgent, req.Header.Get("User-Agent"))
				require.Equal(t, "no-cache", req.Header.Get("Cache-Control"))
				return makeProbeResponse(200, map[string][]string{
					"X-Frame-Options":         {"SAMEORIGIN"},
					"Content-Security-Policy": {"default-src 'self'; frame-ancestors 'none'"},
				}), nil
			}),
		}

		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client)
		require.NoError(t, err)
		require.True(t, res.Reachable)
		require.False(t, res.Displayable)
		require.False(t, res.OK)
		codes := issueCodes(res)
		require.Contains(t, codes, "iframe_x_frame_options")
		require.Contains(t, codes, "iframe_csp_frame_ancestors")
	})

	t.Run("CSP frame-ancestors restricted info", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(200, map[string][]string{
					"Content-Security-Policy": {"frame-ancestors https://fibe.example.test"},
				}), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client)
		require.NoError(t, err)
		require.True(t, res.Displayable)
		require.True(t, res.OK)
		require.Contains(t, issueCodes(res), "iframe_csp_frame_ancestors_restricted")
	})

	t.Run("broken cookies for embedded previews", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(200, map[string][]string{
					"Set-Cookie": {
						"sid=1; SameSite=None; Path=/",
						"chip=1; Partitioned; Domain=wrong.example.test; Path=/",
					},
				}), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client)
		require.NoError(t, err)
		codes := issueCodes(res)
		require.Contains(t, codes, "cookie_samesite_none_without_secure")
		require.Contains(t, codes, "cookie_partitioned_without_secure")
		require.Contains(t, codes, "cookie_partitioned_with_domain")
		require.Contains(t, codes, "cookie_domain_mismatch")
		require.Contains(t, codes, "cookie_missing_samesite")
	})

	t.Run("secure cookie over HTTP and insecure URL", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(200, map[string][]string{
					"Set-Cookie": {"sid=1; Secure; Path=/"},
				}), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "http://app.example.test", client)
		require.NoError(t, err)
		codes := issueCodes(res)
		require.Contains(t, codes, "url_insecure_http")
		require.Contains(t, codes, "cookie_secure_over_http")
	})

	t.Run("redirects, cross-host, and HTTPS downgrade", func(t *testing.T) {
		step := 0
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				step++
				if step == 1 {
					return makeProbeResponse(302, map[string][]string{
						"Location": {"http://admin.example.test"},
					}), nil
				}
				return makeProbeResponse(200, nil), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client)
		require.NoError(t, err)
		require.Equal(t, "http://admin.example.test/", res.FinalURL)
		require.Len(t, res.Redirects, 1)
		codes := issueCodes(res)
		require.Contains(t, codes, "redirect_cross_host")
		require.Contains(t, codes, "redirect_downgrade_http")
	})

	t.Run("redirect exhaustion makes 6 requests and attributes headers to last fetched URL", func(t *testing.T) {
		var calls []string
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.String())
				return makeProbeResponse(302, map[string][]string{
					"Location":        {"/step" + string(rune('0'+len(calls)))},
					"X-Frame-Options": {"DENY"},
				}), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test/", client)
		require.NoError(t, err)
		require.Len(t, calls, 6)
		require.Equal(t, calls[len(calls)-1], res.FinalURL)
		require.Equal(t, "https://app.example.test/step6", res.NextURL)
		require.NotNil(t, res.Status)
		require.Equal(t, 302, *res.Status)
		codes := issueCodes(res)
		require.Contains(t, codes, "too_many_redirects")
		require.Contains(t, codes, "iframe_x_frame_options")
	})

	t.Run("redirect cycle stops at last fetched response", func(t *testing.T) {
		calls := 0
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return makeProbeResponse(302, map[string][]string{"Location": {"/"}}), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test/", client)
		require.NoError(t, err)
		require.Equal(t, 1, calls)
		require.Equal(t, res.FinalURL, res.NextURL)
		require.Contains(t, issueCodes(res), "redirect_cycle")
	})

	t.Run("invalid and missing Location remain finite", func(t *testing.T) {
		invalidClient := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(302, map[string][]string{"Location": {"http://["}}), nil
			}),
		}
		invalid, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test/", invalidClient)
		require.NoError(t, err)
		require.Equal(t, "https://app.example.test/", invalid.FinalURL)
		require.Contains(t, issueCodes(invalid), "invalid_redirect")

		missingClient := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(302, nil), nil
			}),
		}
		missing, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test/", missingClient)
		require.NoError(t, err)
		require.Empty(t, missing.NextURL)
		require.NotNil(t, missing.Status)
		require.Equal(t, 302, *missing.Status)
	})

	t.Run("wildcard CORS with credentials and 4xx/5xx status", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(502, map[string][]string{
					"Access-Control-Allow-Origin":      {"*"},
					"Access-Control-Allow-Credentials": {"true"},
				}), nil
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client)
		require.NoError(t, err)
		codes := issueCodes(res)
		require.Contains(t, codes, "cors_wildcard_with_credentials")
		require.Contains(t, codes, "status_server_error")
		require.False(t, res.OK)

		client404 := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeProbeResponse(404, nil), nil
			}),
		}
		res404, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client404)
		require.NoError(t, err)
		require.Contains(t, issueCodes(res404), "status_client_error")
	})

	t.Run("certificate error reports TLS untrusted warning and preview_unreachable", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("x509: certificate has expired")
			}),
		}
		res, err := DiagnosePreviewURLWithClient(ctx, "https://app.example.test", client)
		require.NoError(t, err)
		require.False(t, res.Reachable)
		require.False(t, res.Displayable)
		require.Nil(t, res.Status)
		codes := issueCodes(res)
		require.Equal(t, []string{"preview_tls_untrusted_in_agent_container", "preview_unreachable"}, codes)
	})
}
