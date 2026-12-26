package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSanitizeProjectDirName(t *testing.T) {
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "")
	require.Equal(t, "-Users-alice-my-project", SanitizeProjectDirName("/Users/alice/my_project", ""))

	// Paths longer than 200 chars append "-" + abs(javaHashCode32(path)).toString(36).
	longPath := "/" + strings.Repeat("segment/", 30) + "leaf"
	sanitized := SanitizeProjectDirName(longPath, "")
	require.True(t, len(sanitized) > 200)
	require.True(t, strings.HasPrefix(sanitized, sanitizeRawProjectPath(longPath)[:200]+"-"))
	require.Equal(t, sanitizeRawProjectPath(longPath)[:200]+"-"+absHashBase36(longPath), sanitized)

	// Valid env override works; invalid/Windows device names are rejected.
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "custom_proj-1")
	require.Equal(t, "custom_proj-1", SanitizeProjectDirName("/any/dir", ""))

	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "CON")
	require.Equal(t, "-any-dir", SanitizeProjectDirName("/any/dir", ""))

	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "../escape")
	require.Equal(t, "-any-dir", SanitizeProjectDirName("/any/dir", ""))
}

func TestForkSessionOnDiskFullRemap(t *testing.T) {
	tmp := t.TempDir()
	configDir := filepath.Join(tmp, ".claude")
	workspaceDir := filepath.Join(tmp, "workspace")
	require.NoError(t, os.MkdirAll(workspaceDir, 0o755))

	realWorkspace, err := filepath.EvalSymlinks(workspaceDir)
	require.NoError(t, err)
	projectsRoot := filepath.Join(configDir, "projects")
	projDir := filepath.Join(projectsRoot, SanitizeProjectDirName(realWorkspace, projectsRoot))
	require.NoError(t, os.MkdirAll(projDir, 0o755))

	sourceID := uuid.NewString()
	u1 := uuid.NewString()
	progUUID := uuid.NewString()
	a1 := uuid.NewString()
	sideUUID := uuid.NewString()
	sysRefusal := uuid.NewString()
	sysCompact := uuid.NewString()
	attDeferred := uuid.NewString()

	lines := []map[string]any{
		{"type": "api-request-route", "provider": "anthropic", "credential": "token", "sessionId": sourceID},
		{"type": "history-suppression", "sessionId": sourceID},
		{
			"type": "user", "uuid": u1, "parentUuid": nil, "sessionId": sourceID,
			"timestamp": "2026-01-01T00:00:01.000Z", "teamName": "alpha", "slug": "old-slug",
			"message": map[string]any{"role": "user", "content": "Hello world prompt"},
		},
		{
			"type": "progress", "uuid": progUUID, "parentUuid": u1, "sessionId": sourceID,
			"timestamp": "2026-01-01T00:00:02.000Z",
		},
		{
			"type": "assistant", "uuid": a1, "parentUuid": progUUID, "logicalParentUuid": u1,
			"sessionId": sourceID, "timestamp": "2026-01-01T00:00:03.000Z",
			"agentName": "worker", "teamName": "alpha",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Hi!"}}},
		},
		{
			"type": "assistant", "uuid": sideUUID, "parentUuid": a1, "sessionId": sourceID,
			"isSidechain": true, "timestamp": "2026-01-01T00:00:04.000Z",
		},
		{
			"type": "system", "subtype": "model_refusal_fallback", "uuid": sysRefusal,
			"parentUuid": a1, "logicalParentUuid": progUUID, "sessionId": sourceID, "timestamp": "2026-01-01T00:00:05.000Z",
		},
		{
			"type": "system", "subtype": "compact_boundary", "uuid": sysCompact,
			"parentUuid": sysRefusal, "sessionId": sourceID, "timestamp": "2026-01-01T00:00:06.000Z",
			"compactMetadata": map[string]any{
				"preservedMessages": map[string]any{"anchorUuid": a1, "uuids": []any{u1, a1}},
				"runningTurnSends":  []any{"drop-me"},
			},
		},
		{
			"type": "attachment", "uuid": attDeferred, "parentUuid": sysCompact,
			"sessionId": sourceID, "timestamp": "2026-01-01T00:00:07.000Z",
			"attachment": map[string]any{
				"type":                  "deferred_tools_record",
				"nameOnlyAnnouncements": []any{u1, "unmapped-uuid"},
			},
		},
		{"type": "file-history-snapshot", "sessionId": sourceID, "files": []any{}},
		{"type": "queue-operation", "sessionId": sourceID, "op": "enqueue"},
		{"type": "tools-used", "sessionId": sourceID, "tools": []any{"Bash", "Read"}},
		{"type": "custom-title", "sessionId": sourceID, "customTitle": "My Feature"},
	}

	var raw strings.Builder
	raw.WriteString("\xEF\xBB\xBF") // UTF-8 BOM
	for _, entry := range lines {
		b, mErr := json.Marshal(entry)
		require.NoError(t, mErr)
		raw.Write(b)
		raw.WriteByte('\n')
	}
	srcPath := filepath.Join(projDir, sourceID+".jsonl")
	require.NoError(t, os.WriteFile(srcPath, []byte(raw.String()), 0o600))

	forkedID, err := ForkSessionOnDisk(sourceID, ForkOptions{
		Dir:       workspaceDir,
		ConfigDir: configDir,
	})
	require.NoError(t, err)
	require.NotEmpty(t, forkedID)
	require.NotEqual(t, sourceID, forkedID)
	require.True(t, forkSessionUUIDRe.MatchString(forkedID))

	forkedPath := filepath.Join(projDir, forkedID+".jsonl")
	info, err := os.Stat(forkedPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	forkedRaw, err := os.ReadFile(forkedPath)
	require.NoError(t, err)
	rawLines := strings.Split(strings.TrimSpace(string(forkedRaw)), "\n")

	var decoded []map[string]any
	for _, line := range rawLines {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		decoded = append(decoded, m)
	}

	// Verify progress, sidechain, file-history-snapshot, queue-operation were excluded.
	byOrigUUID := make(map[string]map[string]any)
	var customTitle map[string]any
	var hasHistorySupp, hasRoute, hasToolsUsed bool
	for _, m := range decoded {
		typ, _ := m["type"].(string)
		require.NotEqual(t, "progress", typ)
		require.NotEqual(t, "file-history-snapshot", typ)
		require.NotEqual(t, "queue-operation", typ)
		require.Equal(t, forkedID, m["sessionId"])
		switch typ {
		case "history-suppression":
			hasHistorySupp = true
			require.Equal(t, "fork_inherit", m["cause"])
		case "api-request-route":
			hasRoute = true
			require.Equal(t, "anthropic", m["provider"])
			require.Equal(t, "token", m["credential"])
		case "tools-used":
			hasToolsUsed = true
		case "custom-title":
			customTitle = m
		default:
			if ff, ok := m["forkedFrom"].(map[string]any); ok {
				orig, _ := ff["messageUuid"].(string)
				require.Equal(t, sourceID, ff["sessionId"])
				byOrigUUID[orig] = m
			}
		}
	}

	require.True(t, hasHistorySupp)
	require.True(t, hasRoute)
	require.True(t, hasToolsUsed)
	require.NotNil(t, customTitle)
	require.Equal(t, "My Feature (fork)", customTitle["customTitle"])

	// Sidechain dropped.
	require.NotContains(t, byOrigUUID, sideUUID)

	// User u1 remapped, teamName/slug stripped, no requestSessionId.
	forkU1 := byOrigUUID[u1]
	require.NotNil(t, forkU1)
	require.NotEqual(t, u1, forkU1["uuid"])
	require.Nil(t, forkU1["parentUuid"])
	require.Equal(t, false, forkU1["isSidechain"])
	require.NotContains(t, forkU1, "teamName")
	require.NotContains(t, forkU1, "slug")
	require.NotContains(t, forkU1, "requestSessionId")

	// Assistant a1 parentUuid skipped over progress entry directly to remapped u1!
	forkA1 := byOrigUUID[a1]
	require.NotNil(t, forkA1)
	require.Equal(t, forkU1["uuid"], forkA1["parentUuid"])
	require.Equal(t, forkU1["uuid"], forkA1["logicalParentUuid"])
	require.Equal(t, sourceID, forkA1["requestSessionId"])
	require.NotContains(t, forkA1, "agentName")
	require.NotContains(t, forkA1, "teamName")

	// model_refusal_fallback gets neutralizedByFork: true.
	forkRefusal := byOrigUUID[sysRefusal]
	require.NotNil(t, forkRefusal)
	require.Equal(t, true, forkRefusal["neutralizedByFork"])
	require.Equal(t, forkU1["uuid"], forkRefusal["logicalParentUuid"])

	// compactMetadata remapped and runningTurnSends removed.
	forkCompact := byOrigUUID[sysCompact]
	require.NotNil(t, forkCompact)
	cm := forkCompact["compactMetadata"].(map[string]any)
	require.NotContains(t, cm, "runningTurnSends")
	pm := cm["preservedMessages"].(map[string]any)
	require.Equal(t, forkA1["uuid"], pm["anchorUuid"])
	require.Equal(t, []any{forkU1["uuid"], forkA1["uuid"]}, pm["uuids"])

	// deferred_tools_record remapped mapped UUIDs and dropped unmapped ones.
	forkAtt := byOrigUUID[attDeferred]
	require.NotNil(t, forkAtt)
	att := forkAtt["attachment"].(map[string]any)
	require.Equal(t, []any{forkU1["uuid"]}, att["nameOnlyAnnouncements"])
	// Last message timestamp updated to nowISO (differs from 2026-01-01).
	require.NotEqual(t, "2026-01-01T00:00:07.000Z", forkAtt["timestamp"])
}

func TestForkSessionOnDiskValidationErrors(t *testing.T) {
	tmp := t.TempDir()
	_, err := ForkSessionOnDisk("not-a-uuid", ForkOptions{Dir: tmp, ConfigDir: tmp})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Invalid sessionId")

	validID := uuid.NewString()
	_, err = ForkSessionOnDisk(validID, ForkOptions{Dir: tmp, ConfigDir: tmp})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")

	// Only progress entries -> error "has no messages to fork".
	realTmp, _ := filepath.EvalSymlinks(tmp)
	projDir := filepath.Join(tmp, "projects", SanitizeProjectDirName(realTmp, filepath.Join(tmp, "projects")))
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	progLine := `{"type":"progress","uuid":"` + uuid.NewString() + `","sessionId":"` + validID + `"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(projDir, validID+".jsonl"), []byte(progLine), 0o600))

	_, err = ForkSessionOnDisk(validID, ForkOptions{Dir: tmp, ConfigDir: tmp})
	require.Error(t, err)
	require.Contains(t, err.Error(), "has no messages to fork")
}

func TestForkSessionOnDiskTitleFallbackAndPostCompactionRepair(t *testing.T) {
	tmp := t.TempDir()
	configDir := filepath.Join(tmp, ".claude")
	workspaceDir := filepath.Join(tmp, "ws")
	require.NoError(t, os.MkdirAll(workspaceDir, 0o755))
	realWS, err := filepath.EvalSymlinks(workspaceDir)
	require.NoError(t, err)
	projectsRoot := filepath.Join(configDir, "projects")
	projDir := filepath.Join(projectsRoot, SanitizeProjectDirName(realWS, projectsRoot))
	require.NoError(t, os.MkdirAll(projDir, 0o755))

	sourceID := uuid.NewString()
	u1 := uuid.NewString()
	cb := uuid.NewString()
	repaired := uuid.NewString()

	lines := []map[string]any{
		{
			"type": "user", "uuid": u1, "parentUuid": nil, "sessionId": sourceID,
			"timestamp": "2026-01-01T00:00:01.000Z",
			"message":   map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Build   the\nwidget"}}},
		},
		{
			"type": "system", "subtype": "compact_boundary", "uuid": cb, "parentUuid": u1,
			"sessionId": sourceID, "timestamp": "2026-01-01T00:00:10.000Z",
		},
		{
			// Timestamp <= compact_boundary timestamp with sourceToolAssistantUUID == parentUuid triggers tc() repair to cb.
			"type": "user", "uuid": repaired, "parentUuid": u1, "sourceToolAssistantUUID": u1,
			"sessionId": sourceID, "timestamp": "2026-01-01T00:00:05.000Z",
			"message": map[string]any{"role": "user", "content": "tool result"},
		},
		{"type": "atis-latch", "sessionId": sourceID, "atis": "ok-latch"},
		{"type": "relocated", "sessionId": sourceID, "relocatedCwd": "/moved/ws"},
		{"type": "data-flow-records", "v": 1, "sessionId": sourceID, "records": []any{map[string]any{"k": "v"}}},
	}

	var buf strings.Builder
	for _, entry := range lines {
		b, mErr := json.Marshal(entry)
		require.NoError(t, mErr)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(filepath.Join(projDir, sourceID+".jsonl"), []byte(buf.String()), 0o600))

	forkedID, err := ForkSessionOnDisk(sourceID, ForkOptions{Dir: workspaceDir, ConfigDir: configDir})
	require.NoError(t, err)

	raw, err := os.ReadFile(filepath.Join(projDir, forkedID+".jsonl"))
	require.NoError(t, err)
	var byOrig = make(map[string]map[string]any)
	var title string
	var hasDefaultRoute, hasAtis, hasRelocated, hasDerived bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		switch m["type"] {
		case "api-request-route":
			if m["provider"] == "unrecorded" && m["credential"] == "unrecorded" {
				hasDefaultRoute = true
			}
		case "atis-latch":
			hasAtis = m["atis"] == "ok-latch"
		case "relocated":
			hasRelocated = m["relocatedCwd"] == "/moved/ws"
		case "derived-from":
			hasDerived = true
		case "custom-title":
			title, _ = m["customTitle"].(string)
		default:
			if ff, ok := m["forkedFrom"].(map[string]any); ok {
				byOrig[ff["messageUuid"].(string)] = m
			}
		}
	}

	require.True(t, hasDefaultRoute)
	require.True(t, hasAtis)
	require.True(t, hasRelocated)
	require.True(t, hasDerived)
	require.Equal(t, "Build the widget (fork)", title)
	require.Equal(t, byOrig[cb]["uuid"], byOrig[repaired]["parentUuid"])
}
