package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/fibesync"
)

var (
	commonCases     = []string{"managed-key-reveal", "pinned-sync-service-import", "pinned-sync-messages-roundtrip", "pinned-sync-activity-roundtrip"}
	enterpriseCases = []string{"managed-key-artefacts", "managed-key-mutter"}
	numericIDRe     = regexp.MustCompile(`^[0-9]+$`)
)

// CaseResult matches the JSON case schema expected by fibe-enterprise/e2e/agent/plan.mjs.
type CaseResult struct {
	Test       string  `json:"test"`
	Status     string  `json:"status"`
	DurationMs float64 `json:"duration_ms"`
	Reason     string  `json:"reason,omitempty"`
}

type apiStatusError struct {
	method   string
	route    string
	status   int
	expected []int
}

func (e *apiStatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d, expected %s", e.method, e.route, e.status, formatExpected(e.expected))
}

type checkError struct {
	msg string
}

func (e *checkError) Error() string { return e.msg }

func formatExpected(expected []int) string {
	if len(expected) == 1 {
		return strconv.Itoa(expected[0])
	}
	parts := make([]string, len(expected))
	for i, code := range expected {
		parts[i] = strconv.Itoa(code)
	}
	return strings.Join(parts, ",")
}

func planEdition(edition string) ([]string, error) {
	switch edition {
	case "community":
		return slices.Clone(commonCases), nil
	case "enterprise":
		out := make([]string, 0, len(commonCases)+len(enterpriseCases))
		out = append(out, commonCases...)
		out = append(out, enterpriseCases...)
		return out, nil
	default:
		return nil, errors.New("Unsupported Agent edition")
	}
}

func newStrictHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        8,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}
}

// uiSession mirrors Session in fibe-enterprise/e2e/agent/agent-live.ts.
// Never includes request or response bodies in error diagnostics.
type uiSession struct {
	origin  string
	client  *http.Client
	cookies map[string]string
	csrf    string
	owner   string
}

func newUISession(origin string, client *http.Client) *uiSession {
	return &uiSession{
		origin:  origin,
		client:  client,
		cookies: make(map[string]string),
	}
}

func (s *uiSession) cookieHeader() string {
	if len(s.cookies) == 0 {
		return ""
	}
	vals := make([]string, 0, len(s.cookies))
	for _, pair := range s.cookies {
		vals = append(vals, pair)
	}
	return strings.Join(vals, "; ")
}

func (s *uiSession) call(ctx context.Context, method, route string, body any, expected ...int) (map[string]any, error) {
	if len(expected) == 0 {
		expected = []int{http.StatusOK}
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, s.origin+route, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.origin)
	if c := s.cookieHeader(); c != "" {
		req.Header.Set("Cookie", c)
	}
	if s.csrf != "" && method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", s.csrf)
	}
	if s.owner != "" {
		req.Header.Set("X-Fibe-Owner-Type", "Player")
		req.Header.Set("X-Fibe-Owner-Id", s.owner)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	for _, raw := range resp.Header.Values("Set-Cookie") {
		pair := strings.SplitN(raw, ";", 2)[0]
		name := strings.SplitN(pair, "=", 2)[0]
		if name != "" {
			s.cookies[name] = pair
		}
	}

	if !slices.Contains(expected, resp.StatusCode) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &apiStatusError{method: method, route: route, status: resp.StatusCode, expected: expected}
	}
	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, nil
	}
	var out map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *uiSession) bootstrap(ctx context.Context) error {
	resp, err := s.call(ctx, http.MethodGet, "/ui-api/v1/bootstrap", nil, http.StatusOK)
	if err != nil {
		return err
	}
	data, _ := resp["data"].(map[string]any)
	csrf, _ := data["csrf_token"].(string)
	if csrf == "" {
		return errors.New("Bootstrap CSRF token missing")
	}
	s.csrf = csrf
	if viewer, ok := data["viewer"].(map[string]any); ok {
		if idStr := stringifyValue(viewer["id"]); idStr != "" {
			s.owner = idStr
		}
	}
	return nil
}

func (s *uiSession) login(ctx context.Context, email, password string) error {
	if err := s.bootstrap(ctx); err != nil {
		return err
	}
	if _, err := s.call(ctx, http.MethodPost, "/ui-api/v1/session", map[string]string{
		"email":    email,
		"password": password,
	}, http.StatusOK); err != nil {
		return err
	}
	if err := s.bootstrap(ctx); err != nil {
		return err
	}
	return s.sudo(ctx, password)
}

func (s *uiSession) sudo(ctx context.Context, password string) error {
	_, err := s.call(ctx, http.MethodPost, "/ui-api/v1/security/sudo", map[string]string{
		"sudo_password": password,
	}, http.StatusNoContent)
	return err
}

func bearerRequest(ctx context.Context, client *http.Client, base, method, route, token string, expected []int, data any) (map[string]any, error) {
	var reader io.Reader
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, base+route, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if !slices.Contains(expected, resp.StatusCode) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &apiStatusError{method: method, route: route, status: resp.StatusCode, expected: expected}
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusAccepted {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func stringifyValue(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case json.Number:
		return val.String()
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	default:
		return ""
	}
}

func requireNumericID(v any, resource string) (string, error) {
	s := stringifyValue(v)
	if s == "" || !numericIDRe.MatchString(s) {
		return "", &checkError{msg: fmt.Sprintf("%s ID required", resource)}
	}
	return s, nil
}

type driverConfig struct {
	Edition         string
	BaseURL         string
	CredentialsPath string
	ReportPath      string
	RoundtripLimit  time.Duration
	PollInterval    time.Duration
	SyncDebounce    time.Duration
}

type seedCredentials struct {
	Email    string `json:"FIBE_NATIVE_EMAIL"`
	Password string `json:"FIBE_NATIVE_PASSWORD"`
	APIKey   string `json:"FIBE_API_KEY"`
}

func runDriver(ctx context.Context, cfg driverConfig) ([]CaseResult, error) {
	selected, err := planEdition(cfg.Edition)
	if err != nil {
		return nil, err
	}
	if cfg.RoundtripLimit <= 0 {
		cfg.RoundtripLimit = 15 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 200 * time.Millisecond
	}

	rawCreds, err := os.ReadFile(cfg.CredentialsPath)
	if err != nil {
		return nil, err
	}
	var creds seedCredentials
	if err := json.Unmarshal(rawCreds, &creds); err != nil {
		return nil, err
	}

	client := newStrictHTTPClient()
	session := newUISession(strings.TrimRight(cfg.BaseURL, "/"), client)
	base := strings.TrimRight(cfg.BaseURL, "/")

	cases := make([]CaseResult, 0, len(selected))
	check := func(testName string, fn func() error, fallback string) bool {
		started := time.Now()
		err := fn()
		durMs := float64(time.Since(started).Microseconds()) / 1000.0
		if err == nil {
			if slices.Contains(selected, testName) {
				cases = append(cases, CaseResult{
					Test:       testName,
					Status:     "pass",
					DurationMs: durMs,
				})
			}
			return true
		}
		reason := fallback
		var apiErr *apiStatusError
		var chkErr *checkError
		if errors.As(err, &apiErr) || errors.As(err, &chkErr) {
			reason = err.Error()
		}
		cases = append(cases, CaseResult{
			Test:       testName,
			Status:     "fail",
			DurationMs: durMs,
			Reason:     reason,
		})
		return false
	}

	ownerKey := creds.APIKey
	var fixtureKeyID string
	var agentID string
	var managedKeyID string
	var managedKey string
	var syncService *fibesync.FibeSyncService

	roundtrip := func(syncType fibesync.SyncType, record map[string]string) error {
		if syncService == nil || managedKey == "" {
			return &checkError{msg: "Sync service and managed key required"}
		}
		payloadBytes, err := json.Marshal([]map[string]string{record})
		if err != nil {
			return err
		}
		payloadStr := string(payloadBytes)
		getContent := func() string { return payloadStr }
		if syncType == fibesync.SyncTypeMessages {
			syncService.SyncMessages(getContent, "")
		} else {
			syncService.SyncActivity(getContent, "")
		}

		deadline := time.Now().Add(cfg.RoundtripLimit)
		for {
			raw, ok := syncService.HydrateRaw(ctx, syncType)
			if ok {
				var items []map[string]any
				if err := json.Unmarshal(raw, &items); err == nil {
					for _, item := range items {
						if stringifyValue(item["client_id"]) != record["id"] {
							continue
						}
						matched := true
						for k, expectedVal := range record {
							if stringifyValue(item[k]) != expectedVal {
								matched = false
								break
							}
						}
						if matched {
							return nil
						}
					}
				}
			}
			if !time.Now().Before(deadline) {
				return &checkError{msg: fmt.Sprintf("Synced %s did not hydrate as a record within 15s", syncType)}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(cfg.PollInterval):
			}
		}
	}

	ready := check("fixture", func() error {
		if err := session.login(ctx, creds.Email, creds.Password); err != nil {
			return err
		}
		if cfg.Edition == "community" {
			resp, err := session.call(ctx, http.MethodPost, "/ui-api/v1/api_keys", map[string]any{
				"api_key": map[string]any{
					"label":  "native matrix Agent stage",
					"scopes": []string{"agents:write", "agents:delete"},
				},
			}, http.StatusCreated)
			if err != nil {
				return err
			}
			data, _ := resp["data"].(map[string]any)
			keyObj, _ := data["key"].(map[string]any)
			fkID, err := requireNumericID(keyObj["id"], "Fixture key")
			if err != nil {
				return err
			}
			fixtureKeyID = fkID
			ownerKey, _ = data["token"].(string)
		}
		if ownerKey == "" {
			return &checkError{msg: "Owner key required"}
		}
		agentResp, err := bearerRequest(ctx, client, base, http.MethodPost, "/api/agents", ownerKey, []int{http.StatusCreated}, map[string]any{
			"agent": map[string]any{
				"name":     fmt.Sprintf("native-consumer-%d", time.Now().UnixMilli()),
				"provider": "gemini",
			},
		})
		if err != nil {
			return err
		}
		aID, err := requireNumericID(agentResp["id"], "Agent")
		if err != nil {
			return err
		}
		mID, err := requireNumericID(agentResp["api_key_id"], "Managed key")
		if err != nil {
			return err
		}
		agentID = aID
		managedKeyID = mID
		return nil
	}, "Agent fixture could not be established")

	if ready {
		check("managed-key-reveal", func() error {
			resp, err := session.call(ctx, http.MethodPost, fmt.Sprintf("/ui-api/v1/api_keys/%s/reveal", managedKeyID), map[string]any{}, http.StatusOK)
			if err != nil {
				return err
			}
			data, _ := resp["data"].(map[string]any)
			tok, _ := data["token"].(string)
			if tok == "" {
				return &checkError{msg: "Managed Agent runtime key must be recoverable through owner + sudo"}
			}
			managedKey = tok
			return nil
		}, "Managed key could not be revealed")

		check("pinned-sync-service-import", func() error {
			opts := fibesync.Options{
				HTTPClient: client,
				Debounce:   cfg.SyncDebounce,
			}
			syncService = fibesync.NewService(fibesync.StaticConfig{
				SyncEnabled:    true,
				HydrateEnabled: true,
				APIURL:         base,
				APIKey:         managedKey,
				AgentID:        agentID,
			}, opts)
			return nil
		}, "Pinned FibeSyncService could not be imported or constructed")

		check("pinned-sync-messages-roundtrip", func() error {
			return roundtrip(fibesync.SyncTypeMessages, map[string]string{
				"id":      "native-message-1",
				"role":    "user",
				"content": "Synthetic consumer sync",
			})
		}, "Message roundtrip threw")

		check("pinned-sync-activity-roundtrip", func() error {
			return roundtrip(fibesync.SyncTypeActivity, map[string]string{
				"id":      "native-activity-1",
				"type":    "note",
				"content": "Synthetic activity",
			})
		}, "Activity roundtrip threw")

		if cfg.Edition == "enterprise" {
			enterpriseChecks := []struct {
				resource string
				route    string
				body     map[string]any
			}{
				{
					resource: "artefacts",
					route:    "/api/artefacts",
					body: map[string]any{
						"artefact": map[string]any{
							"agent_id": agentID,
							"name":     fmt.Sprintf("Native Agent context %s", agentID),
							"body":     "Synthetic runtime context",
						},
					},
				},
				{
					resource: "mutter",
					route:    fmt.Sprintf("/api/agents/%s/mutter", agentID),
					body: map[string]any{
						"type": "note",
						"body": "Synthetic runtime note",
					},
				},
			}
			for _, ec := range enterpriseChecks {
				ec := ec
				check("managed-key-"+ec.resource, func() error {
					if managedKey == "" {
						return &checkError{msg: "Managed key required"}
					}
					_, err := bearerRequest(ctx, client, base, http.MethodPost, ec.route, managedKey, []int{http.StatusCreated}, ec.body)
					return err
				}, fmt.Sprintf("Managed key %s request threw", ec.resource))
			}
		}
	}

	check("fixture-cleanup", func() error {
		if syncService != nil {
			syncService.Close()
		}
		if agentID != "" {
			_, err := bearerRequest(ctx, client, base, http.MethodDelete, fmt.Sprintf("/api/agents/%s", agentID), ownerKey, []int{http.StatusAccepted, http.StatusNoContent}, nil)
			return err
		}
		return nil
	}, "Agent fixture cleanup threw")

	if fixtureKeyID != "" {
		check("fixture-key-cleanup", func() error {
			_, err := session.call(ctx, http.MethodDelete, fmt.Sprintf("/ui-api/v1/api_keys/%s", fixtureKeyID), nil, http.StatusOK, http.StatusNoContent)
			return err
		}, "Fixture key cleanup threw")
	}

	reportBytes, err := json.Marshal(cases)
	if err != nil {
		return cases, err
	}
	if cfg.ReportPath != "" {
		if err := os.WriteFile(cfg.ReportPath, reportBytes, 0o600); err != nil {
			return cases, err
		}
	}
	return cases, nil
}

func resolveDriverConfig(args []string) (driverConfig, error) {
	cfg := driverConfig{
		Edition:         os.Getenv("FIBE_E2E_EDITION"),
		BaseURL:         os.Getenv("FIBE_E2E_BASE_URL"),
		CredentialsPath: os.Getenv("FIBE_E2E_CREDENTIALS_PATH"),
		ReportPath:      os.Getenv("FIBE_E2E_REPORT_PATH"),
	}
	if len(args) >= 1 && args[0] != "" {
		cfg.Edition = args[0]
	}
	if len(args) >= 2 && args[1] != "" {
		cfg.BaseURL = args[1]
	}
	if len(args) >= 3 && args[2] != "" {
		cfg.CredentialsPath = args[2]
	}
	if len(args) >= 4 && args[3] != "" {
		cfg.ReportPath = args[3]
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://127.0.0.1:8080"
	}
	if cfg.Edition == "" || cfg.CredentialsPath == "" {
		return driverConfig{}, errors.New("usage: fibe-sync-check <edition> <base-url> <credentials-path> [report-path]")
	}
	return cfg, nil
}

func main() {
	cfg, err := resolveDriverConfig(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(2)
	}
	cases, err := runDriver(context.Background(), cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	if cfg.ReportPath == "" {
		b, _ := json.MarshalIndent(cases, "", "  ")
		fmt.Println(string(b))
	}
}
