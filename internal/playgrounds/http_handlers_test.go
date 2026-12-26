package playgrounds

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPHandlersPlaygroundsAndAgentFiles(t *testing.T) {
	pgDir := t.TempDir()
	agentDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(pgDir, "image.png"), []byte{0, 255, 1, 128}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(agentDir, "image.png"), []byte{0, 255, 1, 128}, 0o644))

	cfg := StaticConfig{PlaygroundsDir: pgDir, HostRoot: t.TempDir()}
	mockCLI := &mockCommandRunner{}
	cli := NewLocalPlaygroundsRunner(cfg, mockCLI)
	browser := NewPlaygroundBrowserService(cfg, cli)
	pgSvc := NewPlaygroundsService(cfg, browser, cli, nil)
	agentSvc := NewAgentFilesService(WorkspaceResolverFunc(func(string) string { return agentDir }), pgSvc)

	mux := http.NewServeMux()
	pgHandler := NewPlaygroundsHandler(pgSvc, browser)
	pgHandler.SetDiagnosticsClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return makeProbeResponse(200, nil), nil
		}),
	})
	pgHandler.RegisterRoutes(mux)
	NewAgentFilesHandler(agentSvc).RegisterRoutes(mux)

	srv := httptest.NewServer(mux)
	defer srv.Close()

	for endpoint, dir := range map[string]string{"playgrounds": pgDir, "agent-files": agentDir} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "page.html"), []byte("<p>preview</p>"), 0o600))
		for dest, want := range map[string]string{"document": "attachment", "iframe": "inline"} {
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/"+endpoint+"/file/raw?path=page.html", nil)
			require.NoError(t, err)
			req.Header.Set("Sec-Fetch-Dest", dest)
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, res.Body.Close())
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.Equal(t, want+`; filename="page.html"`, res.Header.Get("Content-Disposition"))
		}
	}

	// 1. Raw file serving via zero-copy http.ServeContent with exact Content-Type & Content-Disposition.
	for _, endpoint := range []string{"/api/playgrounds/file/raw?path=image.png", "/api/agent-files/file/raw?path=image.png"} {
		resp, err := http.Get(srv.URL + endpoint)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "image/png", resp.Header.Get("Content-Type"))
		require.Equal(t, `inline; filename="image.png"`, resp.Header.Get("Content-Disposition"))
		require.Equal(t, []byte{0, 255, 1, 128}, body)
	}

	// 2. Empty path on GET /file returns {"content":""}, empty path on /file/raw returns 404.
	resp, err := http.Get(srv.URL + "/api/playgrounds/file")
	require.NoError(t, err)
	var fileRes map[string]string
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&fileRes))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "", fileRes["content"])

	resp, err = http.Get(srv.URL + "/api/playgrounds/file/raw")
	require.NoError(t, err)
	var errEnv ErrorEnvelope
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&errEnv))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, "NotFoundException", errEnv.Error)
	require.Equal(t, "Invalid path", errEnv.Message)

	// 3. PUT /file and GET /file round-trip.
	putReq, err := http.NewRequest(http.MethodPut, srv.URL+"/api/playgrounds/file", bytes.NewBufferString(`{"path":"notes.txt","content":"hello"}`))
	require.NoError(t, err)
	resp, err = http.DefaultClient.Do(putReq)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, err = http.Get(srv.URL + "/api/playgrounds/file?path=notes.txt")
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&fileRes))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "hello", fileRes["content"])

	// 4. Streaming multipart upload.
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", "my report!.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte("streamed body"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	resp, err = http.Post(srv.URL+"/api/playgrounds/upload?dir=docs", mw.FormDataContentType(), &mpBuf)
	require.NoError(t, err)
	var upRes struct {
		OK   bool   `json:"ok"`
		Path string `json:"path"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&upRes))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, upRes.OK)
	require.Equal(t, "docs/my_report_.txt", upRes.Path)

	// 5. Preview diagnostics missing URL -> 400; valid URL -> 200.
	resp, err = http.Get(srv.URL + "/api/playgrounds/preview-diagnostics")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, err = http.Get(srv.URL + "/api/playgrounds/preview-diagnostics?url=https://app.example.test")
	require.NoError(t, err)
	var diagRes PreviewDiagnosticsResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&diagRes))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, diagRes.OK)
	require.True(t, diagRes.Displayable)

	// 6. GET /api/playgrounds/current returns {"current": null} when unlinked.
	resp, err = http.Get(srv.URL + "/api/playgrounds/current")
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, `{"current":null}`, string(bodyBytes))

	// 7. POST /api/playgrounds/git-stage without confirm -> 400 BadRequestException.
	resp, err = http.Post(srv.URL+"/api/playgrounds/git-stage", "application/json", bytes.NewBufferString(`{"files":["a.ts"],"confirm":false}`))
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&errEnv))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Equal(t, "BadRequestException", errEnv.Error)
	require.Contains(t, errEnv.Message, "confirm=true")

	// 8. POST /api/playgrounds/link missing path -> 404 NotFoundException("Invalid path").
	resp, err = http.Post(srv.URL+"/api/playgrounds/link", "application/json", bytes.NewBufferString(`{}`))
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&errEnv))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, "Invalid path", errEnv.Message)
}

func TestMutationBodyLimits(t *testing.T) {
	const input = `{"ok":true}`
	for _, tc := range []struct {
		body   string
		status int
	}{
		{"", 200}, {input, 200}, {input + " ", 413}, {input + "\n{}", 413}, {`{"ok":!`, 400},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(tc.body))
		req.ContentLength = -1
		response := httptest.NewRecorder()
		var value struct{ OK bool }
		ok := decodeOptionalJSON(response, req, &value, int64(len(input)))
		require.Equal(t, tc.status == 200, ok, tc.body)
		require.Equal(t, tc.status, response.Code, tc.body)
	}
	for _, mutate := range []http.HandlerFunc{
		(&PlaygroundsHandler{}).HandleSaveFile, (&AgentFilesHandler{}).HandleSaveFile, (&PlaygroundsHandler{}).HandleGitCommit,
	} {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString("{}"))
		req.ContentLength = maxFileMutationBytes + 1
		response := httptest.NewRecorder()
		mutate(response, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
	}
}
