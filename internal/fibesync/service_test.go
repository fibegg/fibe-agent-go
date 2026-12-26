package fibesync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedReq struct {
	Method  string
	Path    string
	Headers http.Header
	Body    string
}

func decodeSentItems(t *testing.T, body string) []map[string]any {
	t.Helper()
	var env struct {
		Content        string `json:"content"`
		ConversationID string `json:"conversation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &env))
	var items []map[string]any
	require.NoError(t, json.Unmarshal([]byte(env.Content), &items))
	return items
}

func decodeSentIDs(t *testing.T, body string) []string {
	t.Helper()
	items := decodeSentItems(t, body)
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i], _ = it["id"].(string)
	}
	return ids
}

func fastOptions(extra ...func(*Options)) Options {
	o := Options{
		Debounce:       15 * time.Millisecond,
		RetryInitial:   20 * time.Millisecond,
		RetryMax:       100 * time.Millisecond,
		OversizedRetry: 80 * time.Millisecond,
		RequestTimeout: 2 * time.Second,
		MobileTimeout:  2 * time.Second,
		PaceFunc:       func(int) time.Duration { return 5 * time.Millisecond },
	}
	for _, fn := range extra {
		fn(&o)
	}
	return o
}

func TestSyncEndpointsHeadersAndPerConversationIsolation(t *testing.T) {
	var mu sync.Mutex
	var reqs []recordedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recordedReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Headers: r.Header.Clone(),
			Body:    string(b),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := StaticConfig{
		SyncEnabled: true,
		APIURL:      srv.URL,
		APIKey:      "key123",
		AgentID:     "agent-1",
		OwnerProofHeaders: map[string]string{
			"X-Fibe-Expected-Owner-Type": "Team",
			"X-Fibe-Expected-Owner-ID":   "77",
		},
	}
	svc := NewService(cfg, fastOptions())
	defer svc.Close()

	svc.SyncMessages(func() string { return `{"conversation":"a"}` }, "conv-a")
	svc.SyncMessages(func() string { return `{"conversation":"b"}` }, "conv-b")
	svc.SyncActivity(func() string { return `[]` }, "")
	svc.SyncRawProviders(func() string { return `[{"id":"raw-1"}]` }, "")

	require.NoError(t, svc.Flush(context.Background()))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, reqs, 4)

	paths := make(map[string][]recordedReq)
	for _, r := range reqs {
		require.Equal(t, http.MethodPut, r.Method)
		require.Equal(t, "Bearer key123", r.Headers.Get("Authorization"))
		require.Equal(t, "application/json", r.Headers.Get("Content-Type"))
		require.Equal(t, "Team", r.Headers.Get("X-Fibe-Expected-Owner-Type"))
		require.Equal(t, "77", r.Headers.Get("X-Fibe-Expected-Owner-ID"))
		paths[r.Path] = append(paths[r.Path], r)
	}
	require.Len(t, paths["/api/agents/agent-1/messages"], 2)
	require.Len(t, paths["/api/agents/agent-1/activity"], 1)
	require.Len(t, paths["/api/agents/agent-1/provider_traffic"], 1)
	require.Equal(t, `{"content":"[{\"id\":\"raw-1\"}]","conversation_id":"default"}`, paths["/api/agents/agent-1/provider_traffic"][0].Body)
}

func TestBatchedDeltaSyncBudgetOversizedAndRestart(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := StaticConfig{
		SyncEnabled: true,
		APIURL:      srv.URL,
		APIKey:      "key123",
		AgentID:     "agent-1",
	}

	// 1. Large array splits into multiple <= 900 KiB batches carrying every item.
	large := make([]map[string]any, 60)
	for i := range large {
		large[i] = map[string]any{
			"id":   "msg-" + string(rune('a'+i%26)) + "-" + strings.Repeat("1", i%5+1),
			"role": "assistant",
			"body": strings.Repeat(`"quoted" \ back é 😀 `, 1500),
		}
	}
	largeJSON, err := marshalJSONNoEscape(large)
	require.NoError(t, err)

	svc := NewService(cfg, fastOptions())
	defer svc.Close()

	svc.SyncMessages(func() string { return string(largeJSON) }, "conv-big")
	require.NoError(t, svc.Flush(context.Background()))

	mu.Lock()
	require.Greater(t, len(bodies), 1)
	var collected []map[string]any
	for _, b := range bodies {
		require.LessOrEqual(t, len(b), SyncBodyBudgetBytes)
		collected = append(collected, decodeSentItems(t, b)...)
	}
	require.Equal(t, len(large), len(collected))
	bodies = nil
	mu.Unlock()

	// 2. Delta sync sends only new or changed items; a restarted service sends everything.
	items := []map[string]any{
		{"id": "a", "body": "one"},
		{"id": "b", "body": "two"},
		{"id": "c", "body": "three"},
	}
	svc.SyncMessages(func() string { b, _ := json.Marshal(items); return string(b) }, "conv-delta")
	require.NoError(t, svc.Flush(context.Background()))

	items = []map[string]any{
		{"id": "a", "body": "one"},
		{"id": "b", "body": "two, edited"},
		{"id": "c", "body": "three"},
		{"id": "d", "body": "four"},
	}
	svc.SyncMessages(func() string { b, _ := json.Marshal(items); return string(b) }, "conv-delta")
	require.NoError(t, svc.Flush(context.Background()))

	restarted := NewService(cfg, fastOptions())
	defer restarted.Close()
	restarted.SyncMessages(func() string { b, _ := json.Marshal(items); return string(b) }, "conv-delta")
	require.NoError(t, restarted.Flush(context.Background()))

	mu.Lock()
	require.Len(t, bodies, 3)
	require.Equal(t, []string{"a", "b", "c"}, decodeSentIDs(t, bodies[0]))
	require.Equal(t, []string{"b", "d"}, decodeSentIDs(t, bodies[1]))
	require.Equal(t, []string{"a", "b", "c", "d"}, decodeSentIDs(t, bodies[2]))
	mu.Unlock()
}

func TestOversizedRefusalAnd422InBudgetBehavior(t *testing.T) {
	var upgraded atomic.Bool
	var mu sync.Mutex
	var sentIDHistory [][]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ids := decodeSentIDs(t, string(b))
		mu.Lock()
		sentIDHistory = append(sentIDHistory, ids)
		mu.Unlock()
		if len(b) > FibeAPIBodyLimitBytes && !upgraded.Load() {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"code":"VALIDATION_FAILED"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}
	svc := NewService(cfg, fastOptions(func(o *Options) {
		o.OversizedRetry = 60 * time.Millisecond
	}))
	defer svc.Close()

	var contentMu sync.Mutex
	hugeBody := strings.Repeat("y", 1_500_000)
	getContent := func() string {
		contentMu.Lock()
		defer contentMu.Unlock()
		b, _ := json.Marshal([]map[string]any{
			{"id": "msg-small", "body": "hi"},
			{"id": "msg-huge", "body": hugeBody},
		})
		return string(b)
	}

	svc.SyncMessages(getContent, "conv-old")
	require.NoError(t, svc.Flush(context.Background()))

	mu.Lock()
	require.Equal(t, [][]string{{"msg-small"}, {"msg-huge"}}, sentIDHistory)
	mu.Unlock()

	// Upgrade API; unchanged oversized item lands automatically on the oversized retry schedule.
	upgraded.Store(true)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sentIDHistory) >= 3 && len(sentIDHistory[2]) == 1 && sentIDHistory[2][0] == "msg-huge"
	}, 2*time.Second, 10*time.Millisecond)
}

func TestRetryFromFailedBatchAndUnauthorizedRetriesLater(t *testing.T) {
	var attempts atomic.Int32
	var mu sync.Mutex
	var sentIDHistory [][]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n := attempts.Add(1)
		mu.Lock()
		sentIDHistory = append(sentIDHistory, decodeSentIDs(t, string(b)))
		mu.Unlock()
		if n == 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}
	svc := NewService(cfg, fastOptions())
	defer svc.Close()

	items := []map[string]string{
		{"id": "a", "body": strings.Repeat("a", 500_000)},
		{"id": "b", "body": strings.Repeat("b", 500_000)},
		{"id": "c", "body": strings.Repeat("c", 500_000)},
	}
	raw, _ := json.Marshal(items)
	svc.SyncMessages(func() string { return string(raw) }, "conv-502")

	// Should acknowledge 'a', fail on 'b', retry 'b' (NOT 'a'), and then send 'c'.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sentIDHistory) == 4
	}, 2*time.Second, 10*time.Millisecond)

	mu.Lock()
	require.Equal(t, [][]string{{"a"}, {"b"}, {"b"}, {"c"}}, sentIDHistory)
	mu.Unlock()

	// 401 stops the remaining batches. The work stays, and is tried again on the slow schedule.
	var unauthCalls atomic.Int32
	var keyAccepted atomic.Bool
	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unauthCalls.Add(1)
		if !keyAccepted.Load() {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer unauthSrv.Close()

	unauthSvc := NewService(StaticConfig{SyncEnabled: true, APIURL: unauthSrv.URL, APIKey: "k", AgentID: "1"}, fastOptions(func(o *Options) {
		o.OversizedRetry = 400 * time.Millisecond
	}))
	defer unauthSvc.Close()
	unauthSvc.SyncMessages(func() string { return string(raw) }, "conv-401")
	require.NoError(t, unauthSvc.Flush(context.Background()))
	time.Sleep(80 * time.Millisecond)
	require.Equal(t, int32(1), unauthCalls.Load())
	keyAccepted.Store(true)
	require.Eventually(t, func() bool { return unauthCalls.Load() == 4 }, 3*time.Second, 10*time.Millisecond)
}

func TestForgetStopsTheUploadsOfADeletedConversation(t *testing.T) {
	var mu sync.Mutex
	uploads := map[string]int{}
	count := func(id string) int {
		mu.Lock()
		defer mu.Unlock()
		return uploads[id]
	}
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ConversationID string `json:"conversation_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		uploads[body.ConversationID]++
		mu.Unlock()
		if body.ConversationID == "sending" {
			arrived <- struct{}{}
			<-release
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	svc := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}, fastOptions())
	defer svc.Close()
	content := func() string { return `[{"id":"m"}]` }

	// One that is being sent: the deletion waits for it, and nothing is tried again.
	svc.SyncMessages(content, "sending")
	<-arrived
	forgotten := make(chan struct{})
	go func() {
		svc.Forget("sending")
		close(forgotten)
	}()
	select {
	case <-forgotten:
		t.Fatal("the deletion did not wait for the running upload")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-forgotten

	// One that still waits is not sent at all. Other conversations go on.
	svc.SyncMessages(content, "waiting")
	svc.SyncActivity(content, "waiting")
	svc.SyncMessages(content, "kept")
	svc.Forget("waiting")
	require.Eventually(t, func() bool { return count("kept") >= 3 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, count("sending"))
	require.Zero(t, count("waiting"))
}

func TestForgetBreaksOffAnUploadThatDoesNotEnd(t *testing.T) {
	arrived := make(chan struct{}, 1)
	brokenOff := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		<-r.Context().Done()
		brokenOff <- struct{}{}
	}))
	defer srv.Close()
	svc := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}, fastOptions(func(o *Options) {
		o.RequestTimeout = time.Minute
	}))
	defer svc.Close()

	svc.SyncMessages(func() string { return `[{"id":"m"}]` }, "conv")
	<-arrived
	start := time.Now()
	svc.Forget("conv")
	require.Less(t, time.Since(start), 10*time.Second)
	<-brokenOff
}

func TestEmptyContentIsNotSent(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	svc := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}, fastOptions())
	defer svc.Close()

	svc.SyncMessages(func() string { return "" }, "deleted")
	require.NoError(t, svc.Flush(context.Background()))
	require.Zero(t, calls.Load())
}

func TestRestartResendsOnlyWhatFibeDidNotGet(t *testing.T) {
	var reachable atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !reachable.Load() {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	stateFile := filepath.Join(t.TempDir(), "unsent.json")
	start := func() *FibeSyncService {
		return NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}, fastOptions(func(o *Options) {
			o.StateFile = stateFile
		}))
	}
	resent := func(svc *FibeSyncService) []string {
		ids := []string{}
		svc.ResendUnsent(func(id string) { ids = append(ids, id) })
		return ids
	}
	saved := func() string {
		raw, _ := os.ReadFile(stateFile)
		return string(raw)
	}
	content := func() string { return `[{"id":"m"}]` }

	reachable.Store(true)
	svc := start()
	require.Empty(t, resent(svc))
	svc.SyncMessages(content, "arrived")
	require.NoError(t, svc.Flush(context.Background()))
	reachable.Store(false)
	svc.SyncMessages(content, "waiting")
	svc.SyncActivity(content, "waiting")
	svc.SyncRawProviders(content, "traffic")
	// Written while the Agent runs, because it can be killed at any time.
	require.Eventually(t, func() bool { return strings.Contains(saved(), "waiting") }, 2*time.Second, 5*time.Millisecond)
	svc.Close()

	// A stop before the resend loses nothing.
	start().Close()
	svc = start()
	require.Equal(t, []string{"waiting"}, resent(svc))
	require.Empty(t, resent(svc))
	reachable.Store(true)
	svc.SyncMessages(content, "waiting")
	require.NoError(t, svc.Flush(context.Background()))
	svc.Close()

	svc = start()
	defer svc.Close()
	require.Empty(t, resent(svc))
}

func TestUploadsOfManyConversationsAreLimited(t *testing.T) {
	var running, most, done atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		n := running.Add(1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
	}))
	defer srv.Close()
	svc := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "k", AgentID: "1"}, fastOptions())
	defer svc.Close()

	for i := range 20 {
		svc.SyncMessages(func() string { return `[{"id":"m"}]` }, fmt.Sprintf("conv-%d", i))
	}
	require.Eventually(t, func() bool { return done.Load() == 20 }, 5*time.Second, 10*time.Millisecond)
	require.LessOrEqual(t, most.Load(), int32(maxParallelUploads))
}

func TestHydrateStringAndArrayAndCloseAbortsInFlight(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agents/agent-1/messages":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"client_id":"m1","id":"m1","role":"user"}]}`))
		case "/api/agents/agent-1/activity":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":"[{\"id\":\"a1\"}]"}`))
		case "/api/agents/slow/messages":
			started <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer close(release)

	svc := NewService(StaticConfig{
		SyncEnabled:    true,
		HydrateEnabled: true,
		APIURL:         srv.URL,
		APIKey:         "key",
		AgentID:        "agent-1",
	}, fastOptions())
	defer svc.Close()

	// Array content works via both HydrateRaw and Hydrate.
	raw, ok := svc.HydrateRaw(context.Background(), SyncTypeMessages)
	require.True(t, ok)
	var arr []map[string]any
	require.NoError(t, json.Unmarshal(raw, &arr))
	require.Len(t, arr, 1)
	require.Equal(t, "m1", arr[0]["client_id"])

	str, ok := svc.HydrateFromRemote(context.Background(), SyncTypeMessages)
	require.True(t, ok)
	require.Contains(t, str, `"client_id":"m1"`)

	// String content unquotes cleanly via Hydrate.
	actStr, ok := svc.Hydrate(context.Background(), SyncTypeActivity)
	require.True(t, ok)
	require.Equal(t, `[{"id":"a1"}]`, actStr)

	// Close aborts in-flight Hydrate immediately.
	slowSvc := NewService(StaticConfig{
		SyncEnabled:    true,
		HydrateEnabled: true,
		APIURL:         srv.URL,
		APIKey:         "key",
		AgentID:        "slow",
	}, fastOptions())
	done := make(chan bool, 1)
	go func() {
		_, ok := slowSvc.Hydrate(context.Background(), SyncTypeMessages)
		done <- ok
	}()
	<-started
	slowSvc.Close()
	require.False(t, <-done)
}

func TestNotifyMobileOrderRetryAndProviderUsageCoalescing(t *testing.T) {
	var mobileMu sync.Mutex
	var mobileBodies []string
	var firstMobile atomic.Bool
	firstMobile.Store(true)

	usageStarted := make(chan struct{}, 2)
	usageGate := make(chan struct{})
	var usageMu sync.Mutex
	var usageBodies []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/agents/agent-1/mobile-push":
			mobileMu.Lock()
			mobileBodies = append(mobileBodies, string(b))
			mobileMu.Unlock()
			if firstMobile.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/api/agents/agent-1/provider_usage":
			usageMu.Lock()
			usageBodies = append(usageBodies, string(b))
			count := len(usageBodies)
			usageMu.Unlock()
			if count == 1 {
				usageStarted <- struct{}{}
				<-usageGate
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// NotifyMobile works even when SyncEnabled is false!
	mobileSvc := NewService(StaticConfig{
		SyncEnabled: false,
		APIURL:      srv.URL,
		APIKey:      "key",
		AgentID:     "agent-1",
	}, fastOptions())
	mobileSvc.NotifyMobile(MobileEventWorking, "chat", "")
	mobileSvc.NotifyMobile(MobileEventReplyReady, "chat", "answer-id")
	require.NoError(t, mobileSvc.Flush(context.Background()))
	mobileSvc.Close()

	mobileMu.Lock()
	require.Len(t, mobileBodies, 3)
	require.Equal(t, mobileBodies[0], mobileBodies[1]) // exact retry body
	var firstPayload, replyPayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(mobileBodies[0]), &firstPayload))
	require.NoError(t, json.Unmarshal([]byte(mobileBodies[2]), &replyPayload))
	require.Equal(t, "working", firstPayload["kind"])
	require.NotContains(t, firstPayload, "message_id")
	require.Equal(t, "reply_ready", replyPayload["kind"])
	require.Equal(t, "answer-id", replyPayload["message_id"])
	require.Equal(t, "chat", replyPayload["conversation_id"])
	mobileMu.Unlock()

	// SyncProviderUsage coalesces intermediate updates and sends final nil clear after in-flight PUT.
	usageSvc := NewService(StaticConfig{
		SyncEnabled: true,
		APIURL:      srv.URL,
		APIKey:      "key",
		AgentID:     "agent-1",
	}, fastOptions())
	defer usageSvc.Close()

	firstSnap := types.ProviderUsageSnapshot{SchemaVersion: 1, Provider: "openai-codex", AuthMode: "api_key", Status: "healthy", Windows: []types.UsageWindow{}}
	warnSnap := firstSnap
	warnSnap.Status = "warning"

	usageSvc.SyncProviderUsage(&firstSnap)
	<-usageStarted
	usageSvc.SyncProviderUsage(&warnSnap)
	usageSvc.SyncProviderUsage(nil)
	close(usageGate)

	require.NoError(t, usageSvc.Flush(context.Background()))
	usageMu.Lock()
	require.Len(t, usageBodies, 2)
	require.Contains(t, usageBodies[0], `"status":"healthy"`)
	require.Equal(t, `{"provider_usage":null}`, usageBodies[1])
	usageMu.Unlock()
}

func TestUsageCallbackBoundsWindowsAndNeverClearsOnEncodingError(t *testing.T) {
	bodies := make(chan string, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- string(b)
	}))
	defer srv.Close()
	svc := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "test", AgentID: "id"}, fastOptions())
	defer svc.Close()

	snap := provider.NewUsageSnapshot("gemini", "oauth")
	snap.Kind = "subscription"
	for i := 1; i <= 9; i++ {
		snap.Windows = append(snap.Windows, provider.BuildUsageWindow(int64(i*15), float64(i), nil, "", ""))
	}
	snap = provider.NormalizeUsage(snap)
	svc.SyncProviderUsage(&snap)
	require.NoError(t, svc.Flush(context.Background()))
	require.Len(t, bodies, 1)
	var body struct {
		Snapshot *types.ProviderUsageSnapshot `json:"provider_usage"`
	}
	require.NoError(t, json.Unmarshal([]byte(<-bodies), &body))
	require.NotNil(t, body.Snapshot)
	assert.Len(t, body.Snapshot.Windows, 8)
	assert.Equal(t, "window_135m", *body.Snapshot.PrimaryWindowID)
	assert.Equal(t, 9.0, body.Snapshot.Windows[0].UsedPercent)
	assert.Len(t, snap.Windows, 9)
	assert.Equal(t, 1.0, snap.Windows[0].UsedPercent)

	snap.Windows = snap.Windows[:1]
	snap.Windows[0].UsedPercent = math.NaN()
	svc.SyncProviderUsage(&snap)
	require.NoError(t, svc.Flush(context.Background()))
	require.Empty(t, bodies, "an unencodable sample must not generate a clear request")
	svc.SyncProviderUsage(nil)
	require.NoError(t, svc.Flush(context.Background()))
	require.Len(t, bodies, 1)
	require.JSONEq(t, `{"provider_usage":null}`, <-bodies)
}

func TestFlushCatchesEditDuringUploadAndPreservesRetryBackoff(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(resume) }) }
	var mu sync.Mutex
	var paths, bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths = append(paths, r.URL.EscapedPath())
		bodies = append(bodies, string(body))
		call := len(paths)
		mu.Unlock()
		if call == 1 {
			close(started)
			<-resume
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	s := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "test", AgentID: "id/with space"}, fastOptions(func(o *Options) {
		o.Debounce = time.Hour
		o.RetryInitial = time.Hour
		o.RetryMax = time.Hour
	}))
	defer s.Close()
	defer unblock()
	s.SyncMessages(func() string { return `{"body":"first"}` }, "conv")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Flush(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no first request")
	}
	s.SyncMessages(func() string { return `{"body":"latest"}` }, "conv")
	unblock()
	require.NoError(t, <-done)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, paths, 2)
	require.Equal(t, "/api/agents/id%2Fwith%20space/messages", paths[1])
	require.Contains(t, bodies[0], "first")
	require.Contains(t, bodies[1], "latest")
}

func TestReplyReadyWaitsForItsMessageUploadOnly(t *testing.T) {
	for _, test := range []string{"debounced", "already sending earlier version", "upload failed"} {
		t.Run(test, func(t *testing.T) {
			events := make(chan string, 16)
			unblock := make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var body struct {
					Kind         string
					Conversation string `json:"conversation_id"`
					Content      string
				}
				if json.Unmarshal(raw, &body) != nil {
					events <- "bad json"
					return
				}
				switch r.URL.Path {
				case "/api/agents/agent/messages":
					events <- body.Conversation + ":" + body.Content
					<-unblock
					if test == "upload failed" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				case "/api/agents/agent/mobile-push":
					events <- body.Conversation + ":" + body.Kind
				default:
					events <- r.URL.Path
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			s := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "test", AgentID: "agent"}, fastOptions(func(o *Options) {
				o.Debounce = time.Hour
				o.RetryInitial = time.Hour
				o.RetryMax = time.Hour
			}))
			defer s.Close()
			defer release()
			next := func(want string) {
				t.Helper()
				select {
				case got := <-events:
					require.Equal(t, want, got)
				case <-time.After(3 * time.Second):
					t.Fatalf("no %s", want)
				}
			}
			s.SyncMessages(func() string { return `{"id":"other"}` }, "elsewhere")
			s.SyncActivity(func() string { return `{"id":"activity"}` }, "chat")
			if test == "already sending earlier version" {
				s.SyncMessages(func() string { return `{"id":"before"}` }, "chat")
				key := syncKey(SyncTypeMessages, "chat")
				s.mu.Lock()
				pending := s.pendingSyncs[key]
				pending.timer.Stop()
				s.mu.Unlock()
				go s.triggerFlushFromTimer(key, pending)
				next(`chat:{"id":"before"}`)
			}
			s.SyncMessages(func() string { return `{"id":"answer"}` }, "chat")
			s.NotifyMobile(MobileEventReplyReady, "chat", "answer")
			s.NotifyMobile(MobileEventIdle, "chat", "")
			if test != "already sending earlier version" {
				next(`chat:{"id":"answer"}`)
			}
			// A blocked preview upload cannot hold up an unrelated chat.
			s.NotifyMobile(MobileEventWorking, "elsewhere", "")
			next("elsewhere:working")
			release()
			if test == "already sending earlier version" {
				next(`chat:{"id":"answer"}`)
			}
			next("chat:reply_ready")
			next("chat:idle")
		})
	}
}

func TestMobilePreviewRespectsUploadLimitAndWakesWaitingChats(t *testing.T) {
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	var uploads, pushes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			uploads.Add(1)
			<-unblock
		} else {
			pushes.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	s := NewService(StaticConfig{SyncEnabled: true, APIURL: srv.URL, APIKey: "test", AgentID: "agent"}, fastOptions(func(o *Options) { o.Debounce = time.Hour }))
	defer s.Close()
	defer release()
	const count = maxParallelUploads + 3
	for i := range count {
		id := fmt.Sprintf("chat-%d", i)
		s.SyncMessages(func() string { return `[{"id":"answer"}]` }, id)
		s.NotifyMobile(MobileEventReplyReady, id, "answer")
	}
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.uploadFinished != nil && uploads.Load() == maxParallelUploads
	}, time.Second, time.Millisecond)
	require.Zero(t, pushes.Load())
	release()
	require.Eventually(t, func() bool { return pushes.Load() == count }, time.Second, time.Millisecond)
	require.Equal(t, int32(count), uploads.Load())
}

func TestHydrationMergesRecentRemoteRowsAcrossLocalPageBoundaries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/agents/agent-1/messages", r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[
			{"id":"newest","role":"assistant","body":"remote","created_at":"2026-03-19T10:02:00Z"},
			{"id":"newest","role":"assistant","body":"duplicate","created_at":"2026-03-19T10:02:00Z"},
			{"id":"local","role":"user","body":"stale","created_at":"2026-03-19T10:01:00Z"},
			{"id":"foreign","role":"assistant","replyRequestId":"other","created_at":"2026-03-19T10:01:00Z"},
			{"id":"between","role":"user","created_at":"2026-03-19T10:00:00.002Z"},
			{"id":"same","role":"user","created_at":"2026-03-19T12:00:00+02:00"},
			{"id":"oldest","role":"user","created_at":"2026-03-19T09:59:00Z"}
		]}`)
	}))
	defer srv.Close()
	svc := NewService(StaticConfig{
		SyncEnabled: true, HydrateEnabled: true, APIURL: srv.URL, APIKey: "key", AgentID: "agent-1",
	}, fastOptions())
	defer svc.Close()
	opts := stores.MessageStoreOptions{DataDir: t.TempDir(), EncryptionKey: "encrypted"}
	store := stores.NewMessageStore(opts)
	defer store.Close()
	store.Hydrate([]types.StoredMessage{
		{ID: "local", Role: "user", Body: "authoritative", CreatedAt: "2026-03-19T10:00:00Z"},
		{ID: "reply", Role: "assistant", ReplyRequestID: "local", CreatedAt: "2026-03-19T10:01:00Z"},
	})
	for range 2 {
		raw, ok := svc.Hydrate(t.Context(), SyncTypeMessages)
		require.True(t, ok)
		var remote []types.StoredMessage
		require.NoError(t, json.Unmarshal([]byte(raw), &remote))
		require.NoError(t, store.MergeHydratedHistory(remote))
	}
	require.NoError(t, store.Close())
	reopened := stores.NewMessageStore(opts)
	defer reopened.Close()
	var before *string
	limit := 1
	for i, id := range []string{"newest", "reply", "between", "local", "same", "oldest"} {
		page, more, ok := reopened.Page(&limit, before)
		require.True(t, ok)
		require.Len(t, page, 1)
		require.Equal(t, id, page[0].ID)
		require.Equal(t, i < 5, more)
		before = &page[0].ID
	}
	local, ok := reopened.GetByID("local")
	require.True(t, ok)
	require.Equal(t, "authoritative", local.Body)
	reply, ok := reopened.GetByID("reply")
	require.True(t, ok)
	require.Equal(t, "local", reply.ReplyRequestID)
}

func TestForgetRemovesRestartRetryWithoutWaitingForShutdown(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "unsent.json")
	start := func() *FibeSyncService {
		svc := NewService(StaticConfig{SyncEnabled: true, APIURL: "http://localhost", APIKey: "test", AgentID: "1"}, Options{StateFile: stateFile, Debounce: time.Hour})
		t.Cleanup(svc.Close)
		return svc
	}
	saved := func() []string {
		t.Helper()
		raw, err := os.ReadFile(stateFile)
		require.NoError(t, err)
		var ids []string
		require.NoError(t, json.Unmarshal(raw, &ids))
		return ids
	}
	svc := start()
	content := func() string { return `[{"id":"m"}]` }
	svc.SyncMessages(content, "later")
	svc.SyncActivity(content, "keep")
	svc.SyncMessages(content, "removed")
	require.NoError(t, svc.stateWriter.Flush(true))
	require.Equal(t, []string{"keep", "later", "removed"}, saved())

	// Simulate a process stop immediately after acknowledging deletion.
	svc.Forget("removed")
	require.Equal(t, []string{"keep", "later"}, saved())
	svc.Close()

	restarted := start()
	var called []string
	restarted.ResendUnsent(func(id string) {
		called = append(called, id)
		if id == "keep" {
			restarted.Forget("later")
		}
	})
	require.Equal(t, []string{"keep"}, called)
	require.NotContains(t, saved(), "later")
	// Re-using the same conversation ID for genuinely new work still works.
	restarted.SyncMessages(content, "later")
	require.NoError(t, restarted.stateWriter.Flush(true))
	require.Equal(t, []string{"later"}, saved())
}
