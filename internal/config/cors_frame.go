package config

import (
	"os"
	"strings"
)

// DefaultCORSOrigins matches the fallback CORS origins in cors-frame.config.ts.
var DefaultCORSOrigins = []string{
	"http://localhost:3100",
	"http://localhost:4300",
}

func parseCommaList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// GetCORSOrigin parses CORS_ORIGINS from env.
// Returns (true, nil) when any origin is allowed (unset, empty, whitespace, or "*"),
// otherwise returns (false, origins) falling back to DefaultCORSOrigins if the parsed list is empty.
func GetCORSOrigin(env map[string]string) (allowAll bool, origins []string) {
	raw := strings.TrimSpace(env["CORS_ORIGINS"])
	if raw == "" || raw == "*" {
		return true, nil
	}
	list := parseCommaList(raw)
	if len(list) > 0 {
		return false, list
	}
	out := make([]string, len(DefaultCORSOrigins))
	copy(out, DefaultCORSOrigins)
	return false, out
}

// GetCORSOriginFromEnv reads CORS_ORIGINS from the process environment.
func GetCORSOriginFromEnv() (allowAll bool, origins []string) {
	return GetCORSOrigin(map[string]string{"CORS_ORIGINS": os.Getenv("CORS_ORIGINS")})
}

// GetFrameAncestors parses FRAME_ANCESTORS from env, defaulting to ["*"].
func GetFrameAncestors(env map[string]string) []string {
	raw := strings.TrimSpace(env["FRAME_ANCESTORS"])
	if raw == "" {
		return []string{"*"}
	}
	list := parseCommaList(env["FRAME_ANCESTORS"])
	if len(list) > 0 {
		return list
	}
	return []string{"*"}
}

// GetFrameAncestorsFromEnv reads FRAME_ANCESTORS from the process environment.
func GetFrameAncestorsFromEnv() []string {
	return GetFrameAncestors(map[string]string{"FRAME_ANCESTORS": os.Getenv("FRAME_ANCESTORS")})
}
