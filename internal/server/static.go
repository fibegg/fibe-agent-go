package server

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/security"
)

// ResolveChatDistDir locates the compiled React chat SPA directory in exact priority order:
//  1. CHAT_DIST_DIR (if set and existing directory)
//  2. <executable dir>/chat
//  3. ./chat
//  4. ./apps/chat/dist
//
// Falls back to CHAT_DIST_DIR (when set) or "./chat" if none exist yet so IndexServer
// cleanly returns 404 "Not Found" when index.html is absent.
func ResolveChatDistDir() string {
	candidates := make([]string, 0, 4)
	envDir := strings.TrimSpace(os.Getenv("CHAT_DIST_DIR"))
	if envDir != "" {
		candidates = append(candidates, envDir)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "chat"))
	}
	candidates = append(candidates, "./chat", "./apps/chat/dist")

	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			if abs, err := filepath.Abs(dir); err == nil {
				return abs
			}
			return filepath.Clean(dir)
		}
	}

	if envDir != "" {
		if abs, err := filepath.Abs(envDir); err == nil {
			return abs
		}
		return filepath.Clean(envDir)
	}
	if abs, err := filepath.Abs("./chat"); err == nil {
		return abs
	}
	return "./chat"
}

// handleStaticOrSPA serves static files from chatDir with zero-copy http.ServeContent,
// always delegating "/" and SPA fallback routes through IndexServer (<base href> + __BASENAME__),
// and returning NestJS-compatible 404 JSON envelopes for unmatched /api/* or missing assets.
func (a *App) handleStaticOrSPA(w http.ResponseWriter, r *http.Request) {
	urlPath := r.URL.Path
	if urlPath == "/api" || strings.HasPrefix(urlPath, "/api/") {
		security.WriteNotFound(w, r.Method, urlPath)
		return
	}
	if urlPath == "/ws" || urlPath == "/ws-terminal" || strings.HasPrefix(urlPath, "/ws/") {
		security.WriteNotFound(w, r.Method, urlPath)
		return
	}

	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if a.tryServeStaticFile(w, r, urlPath) {
			return
		}
		if path.Clean("/"+urlPath) == "/index.html" {
			indexReq := r.Clone(r.Context())
			u := *r.URL
			u.Path = "/"
			indexReq.URL = &u
			a.indexServer.ServeIndex(w, indexReq, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				security.WriteNotFound(w, r.Method, urlPath)
			}))
			return
		}
		if security.ShouldServeIndex(urlPath) {
			a.indexServer.ServeIndex(w, r, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				security.WriteNotFound(w, r.Method, urlPath)
			}))
			return
		}
	}

	security.WriteNotFound(w, r.Method, urlPath)
}

func (a *App) tryServeStaticFile(w http.ResponseWriter, r *http.Request, urlPath string) bool {
	if a.chatDir == "" {
		return false
	}
	cleaned := path.Clean("/" + urlPath)
	rel := strings.TrimPrefix(cleaned, "/")
	// Never serve root or index.html statically so IndexServer always injects <base href> & __BASENAME__.
	if rel == "" || rel == "." || rel == "index.html" {
		return false
	}
	if strings.ContainsRune(rel, '\x00') {
		return false
	}

	target := filepath.Join(a.chatDir, filepath.FromSlash(rel))
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	relToRoot, err := filepath.Rel(a.chatDir, absTarget)
	if err != nil || relToRoot == "." || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return false
	}

	f, err := os.Open(absTarget)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}

	// Ensure symlinks inside chatDir cannot escape chatDir.
	if realRoot, err1 := filepath.EvalSymlinks(a.chatDir); err1 == nil {
		if realTarget, err2 := filepath.EvalSymlinks(absTarget); err2 == nil {
			realRel, err3 := filepath.Rel(realRoot, realTarget)
			if err3 != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) || filepath.IsAbs(realRel) {
				return false
			}
		}
	}

	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	return true
}
