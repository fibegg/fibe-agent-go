package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/stretchr/testify/require"
)

func TestBrowserManagementRequiresExplicitBearer(t *testing.T) {
	for _, pw := range []string{"", "synthetic"} {
		t.Run("credential-"+pw, func(t *testing.T) {
			h := newTestHarness(t, map[string]string{"AGENT_PASSWORD": pw}, nil)
			require.Nil(t, h.app.localMCP.Browser)
			// Wire only the handler in isolation. No Docker operations in these tests.
			h.app.localMCP.Browser = browser.New(browser.Options{}, nil)
			mux := http.NewServeMux()
			h.app.browserRoutes(mux)
			check := func(auth, origin string) int {
				req := httptest.NewRequest("GET", "https://agent.example/api/browser?conversationId=default&token=synthetic", nil)
				req.AddCookie(&http.Cookie{Name: "agent_token", Value: "synthetic"})
				if auth != "" {
					req.Header.Set("Authorization", auth)
				}
				req.Header.Set("Origin", origin)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				return w.Code
			}
			require.Equal(t, 403, check("", ""))
			require.Equal(t, 403, check("Bearer synthetic", "https://other.example"))
			if pw != "" {
				require.Equal(t, 200, check("Bearer synthetic", "https://agent.example"))
			} else {
				require.Equal(t, 403, check("Bearer synthetic", ""))
			}
		})
	}
}
