package claude

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
)

const (
	maxSanitizedProjectDirLen = 200
	ecryptfsMaxFilenameLen    = 143
)

var (
	forkSessionUUIDRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{3,4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	nonAlnumRe            = regexp.MustCompile(`[^a-zA-Z0-9]`)
	projectDirEnvNameRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	windowsDeviceNameRe   = regexp.MustCompile(`(?i)^(?:CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])$`)
	printableASCIIRe      = regexp.MustCompile(`^[\x21-\x7e]*$`)
	isoTimestampCheckRe   = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[\d:.]+(?:Z|[+-]\d\d:\d\d)$`)
	whitespaceCollapseRe  = regexp.MustCompile(`\s+`)

	transcriptEntryTypes = map[string]bool{
		"user":       true,
		"assistant":  true,
		"attachment": true,
		"system":     true,
		"progress":   true,
	}

	knownAPIProviders = map[string]bool{
		"anthropic":      true,
		"customEndpoint": true,
		"bedrock":        true,
		"vertex":         true,
		"foundry":        true,
		"anthropicAws":   true,
		"mantle":         true,
		"gateway":        true,
	}

	knownAPICredentials = map[string]bool{
		"login":   true,
		"key":     true,
		"token":   true,
		"cloud":   true,
		"gateway": true,
		"none":    true,
	}

	// Keys stripped by SDK K2 when forking transcript entries.
	forkStripKeys = []string{
		"teamName",
		"agentName",
		"sessionKind",
		"entrypointInherited",
		"nestedSession",
		"slug",
		"sourceToolAssistantUUID",
		"summarizedTurnPromptUuids",
		"droppedPromptUuids",
		"sentAsUuid",
		"turnAttributionKey",
		"askedToGoOn",
	}
)

// ForkOptions configures ForkSessionOnDisk.
type ForkOptions struct {
	Dir       string
	Title     string
	ConfigDir string
}

func javaHashCode32(s string) int32 {
	var h int32
	for _, r := range s {
		if r <= 0xFFFF {
			h = (h << 5) - h + int32(uint16(r))
		} else {
			r1, r2 := utf16.EncodeRune(r)
			h = (h << 5) - h + int32(uint16(r1))
			h = (h << 5) - h + int32(uint16(r2))
		}
	}
	return h
}

func absHashBase36(s string) string {
	v := int64(javaHashCode32(s))
	if v < 0 {
		v = -v
	}
	return strconv.FormatInt(v, 36)
}

func sanitizeRawProjectPath(p string) string {
	return nonAlnumRe.ReplaceAllString(p, "-")
}

func projectDirNameEnvOverride() string {
	v := strings.TrimSpace(os.Getenv("CLAUDE_CODE_PROJECT_DIR_NAME"))
	if v == "" || !projectDirEnvNameRe.MatchString(v) || windowsDeviceNameRe.MatchString(v) {
		return ""
	}
	return v
}

func isEcryptfsDir(projectsDir string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	probeParent := projectsDir
	if _, err := os.Stat(probeParent); err != nil {
		probeParent = filepath.Dir(projectsDir)
	}
	_, err := os.Lstat(filepath.Join(probeParent, strings.Repeat("x", ecryptfsMaxFilenameLen+1)))
	return errors.Is(err, syscall.ENAMETOOLONG)
}

// SanitizeProjectDirName computes the exact Claude CLI project directory name
// under .claude/projects/ for a workspace path (matching sdk.mjs fl/gl/zi).
func SanitizeProjectDirName(dir string, projectsDir string) string {
	if override := projectDirNameEnvOverride(); override != "" {
		return override
	}
	name := sanitizeRawProjectPath(dir)
	if len(name) > maxSanitizedProjectDirLen {
		name = name[:maxSanitizedProjectDirLen] + "-" + absHashBase36(dir)
	}
	if projectsDir != "" && len(name) > ecryptfsMaxFilenameLen && isEcryptfsDir(projectsDir) {
		sum := sha256.Sum256([]byte(dir))
		suffix := "-" + hex.EncodeToString(sum[:])[:16]
		name = name[:ecryptfsMaxFilenameLen-len(suffix)] + suffix
	}
	return name
}

func claudeProjectsRoots(explicitConfigDir string) []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(cfg string) {
		cfg = strings.TrimSpace(cfg)
		if cfg == "" {
			return
		}
		proj := filepath.Join(cfg, "projects")
		if !seen[proj] {
			seen[proj] = true
			roots = append(roots, proj)
		}
	}
	if explicitConfigDir != "" {
		add(explicitConfigDir)
		return roots
	}
	if envCfg := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); envCfg != "" {
		add(envCfg)
		return roots
	}
	add(filepath.Join(getClaudeHomeDir(), ".claude"))
	add(getClaudeConfigDir())
	return roots
}

func readNonEmptySessionFile(projectDir, sessionID string) ([]byte, bool) {
	filePath := filepath.Join(projectDir, sessionID+".jsonl")
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return nil, false
	}
	data, err := os.ReadFile(filePath)
	if err != nil || len(data) == 0 {
		return nil, false
	}
	return data, true
}

func locateSessionJSONL(sessionID string, opts ForkOptions) ([]byte, string, error) {
	roots := claudeProjectsRoots(opts.ConfigDir)
	if opts.Dir != "" {
		rawAbs, err := filepath.Abs(opts.Dir)
		if err != nil {
			rawAbs = opts.Dir
		}
		realAbs := rawAbs
		if resolved, rErr := filepath.EvalSymlinks(rawAbs); rErr == nil {
			realAbs = resolved
		}
		dirCandidates := []string{realAbs}
		if rawAbs != realAbs {
			dirCandidates = append(dirCandidates, rawAbs)
		}

		for _, projectsRoot := range roots {
			for _, candidateDir := range dirCandidates {
				sanitized := SanitizeProjectDirName(candidateDir, projectsRoot)
				projDir := filepath.Join(projectsRoot, sanitized)
				if buf, ok := readNonEmptySessionFile(projDir, sessionID); ok {
					return buf, projDir, nil
				}
				rawSanitized := sanitizeRawProjectPath(candidateDir)
				if len(rawSanitized) > maxSanitizedProjectDirLen {
					prefix := rawSanitized[:maxSanitizedProjectDirLen] + "-"
					entries, rErr := os.ReadDir(projectsRoot)
					if rErr == nil {
						for _, entry := range entries {
							if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
								sibDir := filepath.Join(projectsRoot, entry.Name())
								if buf, ok := readNonEmptySessionFile(sibDir, sessionID); ok {
									return buf, sibDir, nil
								}
							}
						}
					}
				}
			}
		}
		return nil, "", fmt.Errorf("Session %s not found in project directory for %s", sessionID, opts.Dir)
	}

	for _, projectsRoot := range roots {
		entries, err := os.ReadDir(projectsRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			projDir := filepath.Join(projectsRoot, entry.Name())
			if buf, ok := readNonEmptySessionFile(projDir, sessionID); ok {
				return buf, projDir, nil
			}
		}
	}
	return nil, "", fmt.Errorf("Session %s not found", sessionID)
}

type apiRequestRoute struct {
	provider   string
	credential string
}

type parsedForkSource struct {
	transcript          []map[string]any
	contentReplacements []any
	relocatedCwd        string
	historySuppressed   bool
	atisLatch           *string
	heldToConnectors    bool
	toolsUsed           []string
	hasToolsUsed        bool
	toolsStated         []any
	hasToolsStated      bool
	dataFlowRecords     []any
	dataFlowIncomplete  []any
	hasDataFlow         bool
	derivedFrom         []map[string]any
	hasDerivedFrom      bool
	hybridOrgs          []string
	hybridOrgSet        map[string]bool
	requestRoutes       []apiRequestRoute
	requestRouteSet     map[string]bool
	owner               map[string]any
	chatMarked          map[string]any
	customTitle         string
	aiTitle             string
}

func normalizeRoute(entry map[string]any) (apiRequestRoute, bool) {
	prov, okP := entry["provider"].(string)
	cred, okC := entry["credential"].(string)
	if !okP || !okC {
		return apiRequestRoute{}, false
	}
	if prov == "unrecorded" && cred == "unrecorded" {
		return apiRequestRoute{provider: "unrecorded", credential: "unrecorded"}, true
	}
	normProv := "other"
	if knownAPIProviders[prov] {
		normProv = prov
	}
	normCred := "other"
	if knownAPICredentials[cred] {
		normCred = cred
	}
	return apiRequestRoute{provider: normProv, credential: normCred}, true
}

func mergeCuriousSprout(existing, entry map[string]any) map[string]any {
	began, hasBegan := entry["began"]
	account, hasAccount := entry["account"]
	org, hasOrg := entry["organization"]
	_, hasIsMixed := entry["isMixed"]
	if !hasBegan && !hasAccount && !hasOrg && !hasIsMixed {
		if existing != nil {
			return existing
		}
		return map[string]any{}
	}
	if existing != nil && existing["isMixed"] == true {
		return map[string]any{"isMixed": true}
	}
	beganStr, okB := began.(string)
	accountStr, okA := account.(string)
	orgStr, okO := org.(string)
	if hasIsMixed || !okB || !okA || !okO || !isoTimestampCheckRe.MatchString(beganStr) {
		return map[string]any{"isMixed": true}
	}
	parsedNew, err := time.Parse(time.RFC3339Nano, beganStr)
	if err != nil {
		return map[string]any{"isMixed": true}
	}
	if existing == nil || existing["began"] == nil {
		return map[string]any{
			"began":        beganStr,
			"account":      accountStr,
			"organization": orgStr,
		}
	}
	if existing["account"] != accountStr || existing["organization"] != orgStr {
		return map[string]any{"isMixed": true}
	}
	existingBegan, _ := existing["began"].(string)
	parsedOld, err := time.Parse(time.RFC3339Nano, existingBegan)
	if err == nil && (parsedNew.Before(parsedOld) || (parsedNew.Equal(parsedOld) && beganStr < existingBegan)) {
		return map[string]any{
			"began":        beganStr,
			"account":      accountStr,
			"organization": orgStr,
		}
	}
	return existing
}

func parseSourceJSONL(raw []byte, sessionID string) *parsedForkSource {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	src := &parsedForkSource{
		hybridOrgSet:    make(map[string]bool),
		requestRouteSet: make(map[string]bool),
	}

	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(trimmed, &entry); err != nil || entry == nil {
			continue
		}
		typ, _ := entry["type"].(string)
		if transcriptEntryTypes[typ] {
			if _, hasUUID := entry["uuid"].(string); hasUUID {
				src.transcript = append(src.transcript, entry)
				continue
			}
		}

		entrySessionID, _ := entry["sessionId"].(string)
		switch typ {
		case "history-suppression":
			src.historySuppressed = true
		case "hybrid-organization":
			if orgUUID, ok := entry["organizationUuid"].(string); ok && orgUUID != "" && !src.hybridOrgSet[orgUUID] {
				src.hybridOrgSet[orgUUID] = true
				src.hybridOrgs = append(src.hybridOrgs, orgUUID)
			}
		case "session-owner":
			if restricted, _ := entry["restricted"].(bool); restricted {
				cp := cloneShallowMap(entry)
				delete(cp, "type")
				delete(cp, "sessionId")
				src.owner = cp
			}
		case "curious-sprout":
			src.chatMarked = mergeCuriousSprout(src.chatMarked, entry)
		case "isolation-latch":
			if side, ok := entry["side"].(string); ok && side != "" && side != "web" {
				src.heldToConnectors = true
			}
		case "api-request-route":
			if route, ok := normalizeRoute(entry); ok {
				key := route.provider + ":" + route.credential
				if !src.requestRouteSet[key] {
					src.requestRouteSet[key] = true
					src.requestRoutes = append(src.requestRoutes, route)
				}
			}
		case "content-replacement":
			if entrySessionID == sessionID {
				if reps, ok := entry["replacements"].([]any); ok {
					src.contentReplacements = append(src.contentReplacements, reps...)
				}
			}
		case "atis-latch":
			if entrySessionID == sessionID {
				if atis, ok := entry["atis"].(string); ok && printableASCIIRe.MatchString(atis) {
					v := atis
					src.atisLatch = &v
				}
			}
		case "tools-used":
			if entrySessionID == sessionID {
				if toolsArr, ok := entry["tools"].([]any); ok {
					seen := make(map[string]bool)
					var merged []string
					for _, rawTool := range toolsArr {
						if s, okS := rawTool.(string); okS && s != "" && !seen[s] {
							seen[s] = true
							merged = append(merged, s)
						}
					}
					for _, prev := range src.toolsUsed {
						if prev != "" && !seen[prev] {
							seen[prev] = true
							merged = append(merged, prev)
						}
					}
					src.toolsUsed = merged
					src.hasToolsUsed = true
					if stated, okSt := entry["stated"].([]any); okSt {
						src.toolsStated = stated
						src.hasToolsStated = true
					}
				}
			}
		case "data-flow-records":
			if entrySessionID == sessionID {
				src.hasDataFlow = true
				if recs, ok := entry["records"].([]any); ok {
					src.dataFlowRecords = recs
				}
			}
		case "data-flow-incomplete":
			if entrySessionID == sessionID {
				src.hasDataFlow = true
				if codes, ok := entry["codes"].([]any); ok {
					src.dataFlowIncomplete = append(src.dataFlowIncomplete, codes...)
				}
			}
		case "derived-from":
			if entrySessionID == sessionID {
				src.hasDerivedFrom = true
				if sessions, ok := entry["sessions"].([]any); ok {
					for _, item := range sessions {
						if m, okM := item.(map[string]any); okM {
							src.derivedFrom = append(src.derivedFrom, cloneShallowMap(m))
						}
					}
				}
			}
		case "relocated":
			if cwd, ok := entry["relocatedCwd"].(string); ok && cwd != "" {
				src.relocatedCwd = cwd
			}
		case "custom-title":
			if title, ok := entry["customTitle"].(string); ok && title != "" {
				src.customTitle = title
			}
		case "ai-title":
			if title, ok := entry["aiTitle"].(string); ok && title != "" {
				src.aiTitle = title
			}
		}
	}

	return src
}

func cloneShallowMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func compactPreservedUUIDs(entry map[string]any) []any {
	cm, ok := entry["compactMetadata"].(map[string]any)
	if !ok || cm == nil {
		return nil
	}
	var out []any
	if pm, okPM := cm["preservedMessages"].(map[string]any); okPM && pm != nil {
		if uuids, okU := pm["uuids"].([]any); okU {
			out = append(out, uuids...)
		}
	}
	if ps, okPS := cm["preservedSegment"].(map[string]any); okPS && ps != nil {
		if head, exists := ps["headUuid"]; exists && head != nil {
			out = append(out, head)
		}
		if tail, exists := ps["tailUuid"]; exists && tail != nil {
			out = append(out, tail)
		}
	}
	return out
}

func isBoundaryWithoutPreserved(entry map[string]any) bool {
	return entry["type"] == "system" &&
		entry["subtype"] == "compact_boundary" &&
		len(compactPreservedUUIDs(entry)) == 0
}

// repairPostCompactionParents implements SDK tc(s) parentUuid link repair.
func repairPostCompactionParents(entries []map[string]any) {
	lastCompactTs := ""
	var prev map[string]any
	for _, entry := range entries {
		if isBoundaryWithoutPreserved(entry) {
			ts, _ := entry["timestamp"].(string)
			lastCompactTs = ts
		} else if prev != nil {
			parentUUID, _ := entry["parentUuid"].(string)
			srcToolUUID, _ := entry["sourceToolAssistantUUID"].(string)
			ts, _ := entry["timestamp"].(string)
			if parentUUID != "" && srcToolUUID == parentUUID && ts != "" && ts <= lastCompactTs {
				if prevUUID, ok := prev["uuid"].(string); ok {
					entry["parentUuid"] = prevUUID
				}
			}
		}
		prev = entry
	}
}

func remapCompactMetadata(entry map[string]any, filteredMap map[string]string) (map[string]any, bool) {
	if entry["type"] != "system" {
		return nil, false
	}
	cm, ok := entry["compactMetadata"].(map[string]any)
	if !ok || cm == nil {
		return nil, false
	}
	pm, hasPM := cm["preservedMessages"]
	ps, hasPS := cm["preservedSegment"]
	_, hasRTS := cm["runningTurnSends"]
	if !hasPM && !hasPS && !hasRTS {
		return nil, false
	}

	remapOne := func(v any) any {
		if s, okS := v.(string); okS {
			if mapped, exists := filteredMap[s]; exists {
				return mapped
			}
		}
		return v
	}
	remapFields := func(obj any, keys []string) any {
		m, okM := obj.(map[string]any)
		if !okM || m == nil {
			return obj
		}
		cp := cloneShallowMap(m)
		for _, k := range keys {
			val, exists := cp[k]
			if !exists {
				continue
			}
			if arr, okArr := val.([]any); okArr {
				mappedArr := make([]any, len(arr))
				for i, item := range arr {
					mappedArr[i] = remapOne(item)
				}
				cp[k] = mappedArr
			} else {
				cp[k] = remapOne(val)
			}
		}
		return cp
	}

	updated := cloneShallowMap(cm)
	delete(updated, "runningTurnSends")
	if hasPM {
		updated["preservedMessages"] = remapFields(pm, []string{"anchorUuid", "uuids", "allUuids"})
	}
	if hasPS {
		updated["preservedSegment"] = remapFields(ps, []string{"headUuid", "anchorUuid", "tailUuid"})
	}
	return updated, true
}

func remapAttachment(entry map[string]any, uuidMap map[string]string) (map[string]any, bool) {
	if entry["type"] != "attachment" {
		return nil, false
	}
	att, ok := entry["attachment"].(map[string]any)
	if !ok || att == nil {
		return nil, false
	}
	attType, _ := att["type"].(string)
	switch attType {
	case "deferred_tools_record":
		rawAnn, okArr := att["nameOnlyAnnouncements"].([]any)
		if !okArr {
			return nil, false
		}
		mapped := make([]any, 0, len(rawAnn))
		for _, item := range rawAnn {
			if s, okS := item.(string); okS {
				if newID, exists := uuidMap[s]; exists {
					mapped = append(mapped, newID)
				}
			}
		}
		cp := cloneShallowMap(att)
		cp["nameOnlyAnnouncements"] = mapped
		return cp, true
	case "attachment_answer":
		rowUUID, okStr := att["rowUuid"].(string)
		if !okStr {
			return nil, false
		}
		newID, exists := uuidMap[rowUUID]
		if !exists {
			return nil, false
		}
		cp := cloneShallowMap(att)
		cp["rowUuid"] = newID
		return cp, true
	case "blocked_prompts_withdrawn":
		prompts, okP := att["prompts"].([]any)
		rest, okR := att["rest"].([]any)
		if !okP || !okR {
			return nil, false
		}
		remapSlice := func(in []any) []any {
			out := make([]any, len(in))
			for i, item := range in {
				if s, okS := item.(string); okS {
					if newID, exists := uuidMap[s]; exists {
						out[i] = newID
						continue
					}
				}
				out[i] = item
			}
			return out
		}
		cp := cloneShallowMap(att)
		cp["prompts"] = remapSlice(prompts)
		cp["rest"] = remapSlice(rest)
		return cp, true
	default:
		return nil, false
	}
}

func extractCommandObj(entry map[string]any) map[string]any {
	if entry["type"] == "system" && entry["subtype"] == "voice_call_talk" {
		if fold, ok := entry["fold"].(map[string]any); ok && fold != nil {
			if cmd, okC := fold["command"].(map[string]any); okC && cmd != nil {
				return cmd
			}
		}
		return nil
	}
	if entry["type"] == "attachment" {
		if att, ok := entry["attachment"].(map[string]any); ok && att != nil && att["type"] == "queued_command" {
			return att
		}
	}
	return nil
}

func requestSessionIDFor(entry map[string]any) (string, bool) {
	if entry["type"] != "assistant" {
		return "", false
	}
	if s, ok := entry["requestSessionId"].(string); ok {
		return s, true
	}
	if ff, ok := entry["forkedFrom"].(map[string]any); ok && ff != nil {
		if s, okS := ff["sessionId"].(string); okS {
			return s, true
		}
	}
	if s, ok := entry["sessionId"].(string); ok {
		return s, true
	}
	return "", false
}

func firstPromptTitle(entries []map[string]any) string {
	for _, entry := range entries {
		if entry["type"] != "user" {
			continue
		}
		if isMeta, _ := entry["isMeta"].(bool); isMeta {
			continue
		}
		if isSidechain, _ := entry["isSidechain"].(bool); isSidechain {
			continue
		}
		msg, ok := entry["message"].(map[string]any)
		if !ok || msg == nil {
			continue
		}
		var text string
		switch content := msg["content"].(type) {
		case string:
			text = content
		case []any:
			for _, rawBlock := range content {
				if blk, okB := rawBlock.(map[string]any); okB && blk["type"] == "text" {
					if t, okT := blk["text"].(string); okT && strings.TrimSpace(t) != "" {
						text = t
						break
					}
				}
			}
		}
		text = strings.TrimSpace(whitespaceCollapseRe.ReplaceAllString(strings.TrimSpace(text), " "))
		if text != "" {
			runes := []rune(text)
			if len(runes) > 200 {
				return string(runes[:200])
			}
			return text
		}
	}
	return ""
}

// ForkSessionOnDisk clones a Claude CLI JSONL transcript on disk into a new UUID session,
// faithfully implementing @anthropic-ai/claude-agent-sdk@0.3.348 forkSession (B2/j2).
func ForkSessionOnDisk(sourceSessionID string, opts ForkOptions) (string, error) {
	if !forkSessionUUIDRe.MatchString(sourceSessionID) {
		return "", fmt.Errorf("Invalid sessionId: %s", sourceSessionID)
	}

	rawBuf, projectDir, err := locateSessionJSONL(sourceSessionID, opts)
	if err != nil {
		return "", err
	}

	parsed := parseSourceJSONL(rawBuf, sourceSessionID)

	// Filter out sidechains and clone entries so repair can adjust parentUuid safely.
	mainChain := make([]map[string]any, 0, len(parsed.transcript))
	for _, entry := range parsed.transcript {
		if side, _ := entry["isSidechain"].(bool); side {
			continue
		}
		mainChain = append(mainChain, cloneShallowMap(entry))
	}
	repairPostCompactionParents(mainChain)
	if len(mainChain) == 0 {
		return "", fmt.Errorf("Session %s has no messages to fork", sourceSessionID)
	}

	uuidMap := make(map[string]string, len(mainChain))
	byOldUUID := make(map[string]map[string]any, len(mainChain))
	filtered := make([]map[string]any, 0, len(mainChain))
	filteredUUIDMap := make(map[string]string, len(mainChain))
	for _, entry := range mainChain {
		oldUUID, _ := entry["uuid"].(string)
		newUUID := uuid.NewString()
		uuidMap[oldUUID] = newUUID
		byOldUUID[oldUUID] = entry
		if entry["type"] != "progress" {
			filtered = append(filtered, entry)
			filteredUUIDMap[oldUUID] = newUUID
		}
	}
	if len(filtered) == 0 {
		return "", fmt.Errorf("Session %s has no messages to fork", sourceSessionID)
	}

	forkedSessionID := uuid.NewString()
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")

	outEntries := make([]map[string]any, 0, len(filtered)+8)

	// Leading sideband metadata.
	if parsed.historySuppressed {
		outEntries = append(outEntries, map[string]any{
			"type":      "history-suppression",
			"sessionId": forkedSessionID,
			"cause":     "fork_inherit",
			"ts":        nowISO,
		})
	}
	for _, orgUUID := range parsed.hybridOrgs {
		outEntries = append(outEntries, map[string]any{
			"type":             "hybrid-organization",
			"sessionId":        forkedSessionID,
			"organizationUuid": orgUUID,
		})
	}
	if parsed.owner != nil {
		rec := cloneShallowMap(parsed.owner)
		rec["type"] = "session-owner"
		rec["sessionId"] = forkedSessionID
		outEntries = append(outEntries, rec)
	}
	if parsed.chatMarked != nil {
		rec := cloneShallowMap(parsed.chatMarked)
		rec["type"] = "curious-sprout"
		rec["sessionId"] = forkedSessionID
		outEntries = append(outEntries, rec)
	}
	if parsed.heldToConnectors {
		outEntries = append(outEntries, map[string]any{
			"type":      "isolation-latch",
			"side":      "connectors",
			"sessionId": forkedSessionID,
		})
	}
	if len(parsed.requestRoutes) > 0 {
		for _, r := range parsed.requestRoutes {
			outEntries = append(outEntries, map[string]any{
				"type":       "api-request-route",
				"provider":   r.provider,
				"credential": r.credential,
				"sessionId":  forkedSessionID,
			})
		}
	} else {
		outEntries = append(outEntries, map[string]any{
			"type":       "api-request-route",
			"provider":   "unrecorded",
			"credential": "unrecorded",
			"sessionId":  forkedSessionID,
		})
	}

	// Remapped transcript messages.
	for idx, msg := range filtered {
		oldUUID, _ := msg["uuid"].(string)
		newUUID := uuidMap[oldUUID]

		// Walk parentUuid chain skipping "progress" entries with cycle protection.
		var newParentUUID any = nil
		curParent, _ := msg["parentUuid"].(string)
		var visited map[string]bool
		for curParent != "" {
			parentEntry, exists := byOldUUID[curParent]
			if !exists {
				break
			}
			if parentEntry["type"] != "progress" {
				if mapped, okM := uuidMap[curParent]; okM {
					newParentUUID = mapped
				}
				break
			}
			if visited == nil {
				visited = make(map[string]bool)
			}
			pUUID, _ := parentEntry["uuid"].(string)
			if visited[pUUID] {
				if mapped, okM := uuidMap[pUUID]; okM {
					newParentUUID = mapped
				}
				break
			}
			visited[pUUID] = true
			curParent, _ = parentEntry["parentUuid"].(string)
		}

		cloned := cloneShallowMap(msg)

		if lpRaw, hasLP := msg["logicalParentUuid"]; hasLP {
			if lpRaw == nil {
				cloned["logicalParentUuid"] = nil
			} else if lpStr, okStr := lpRaw.(string); okStr {
				if mapped, okM := uuidMap[lpStr]; okM {
					cloned["logicalParentUuid"] = mapped
				} else {
					cloned["logicalParentUuid"] = nil
				}
			} else {
				cloned["logicalParentUuid"] = nil
			}
		}

		if msg["type"] == "system" && msg["subtype"] == "model_refusal_fallback" {
			cloned["neutralizedByFork"] = true
		}

		if updatedCM, okCM := remapCompactMetadata(msg, filteredUUIDMap); okCM {
			cloned["compactMetadata"] = updatedCM
		}

		if updatedAtt, okAtt := remapAttachment(msg, uuidMap); okAtt {
			cloned["attachment"] = updatedAtt
		}

		if cmdObj := extractCommandObj(msg); cmdObj != nil {
			if srcUUID, okS := cmdObj["source_uuid"].(string); okS && srcUUID != "" {
				if mappedSrc, exists := uuidMap[srcUUID]; exists {
					if msg["type"] == "attachment" {
						attMap := cloneShallowMap(cloned["attachment"].(map[string]any))
						attMap["source_uuid"] = mappedSrc
						cloned["attachment"] = attMap
					} else if fold, okF := cloned["fold"].(map[string]any); okF && fold != nil {
						foldCopy := cloneShallowMap(fold)
						cmdCopy := cloneShallowMap(cmdObj)
						cmdCopy["source_uuid"] = mappedSrc
						foldCopy["command"] = cmdCopy
						cloned["fold"] = foldCopy
					}
				}
			}
		}

		// Reset K2 sidechain/team fields.
		cloned["isSidechain"] = false
		for _, k := range forkStripKeys {
			delete(cloned, k)
		}

		if reqSID, okRS := requestSessionIDFor(msg); okRS {
			cloned["requestSessionId"] = reqSID
		} else {
			delete(cloned, "requestSessionId")
		}

		ts := msg["timestamp"]
		if idx == len(filtered)-1 {
			ts = nowISO
		}

		cloned["uuid"] = newUUID
		cloned["parentUuid"] = newParentUUID
		cloned["sessionId"] = forkedSessionID
		cloned["timestamp"] = ts
		cloned["forkedFrom"] = map[string]any{
			"sessionId":   sourceSessionID,
			"messageUuid": oldUUID,
		}

		outEntries = append(outEntries, cloned)
	}

	// Trailing sideband metadata.
	if len(parsed.contentReplacements) > 0 {
		outEntries = append(outEntries, map[string]any{
			"type":         "content-replacement",
			"sessionId":    forkedSessionID,
			"replacements": parsed.contentReplacements,
			"uuid":         uuid.NewString(),
			"timestamp":    nowISO,
		})
	}
	if parsed.atisLatch != nil {
		outEntries = append(outEntries, map[string]any{
			"type":      "atis-latch",
			"sessionId": forkedSessionID,
			"atis":      *parsed.atisLatch,
		})
	}
	if parsed.hasToolsUsed {
		rec := map[string]any{
			"type":      "tools-used",
			"sessionId": forkedSessionID,
			"tools":     parsed.toolsUsed,
		}
		if parsed.hasToolsStated {
			rec["stated"] = parsed.toolsStated
		}
		outEntries = append(outEntries, rec)
	}
	if parsed.hasDataFlow {
		if len(parsed.dataFlowIncomplete) > 0 {
			outEntries = append(outEntries, map[string]any{
				"type":      "data-flow-incomplete",
				"v":         1,
				"sessionId": forkedSessionID,
				"codes":     parsed.dataFlowIncomplete,
			})
		}
		recs := parsed.dataFlowRecords
		if recs == nil {
			recs = []any{}
		}
		outEntries = append(outEntries, map[string]any{
			"type":      "data-flow-records",
			"v":         1,
			"sessionId": forkedSessionID,
			"records":   recs,
			"snapshot":  true,
		})
	}
	if parsed.hasDataFlow || parsed.hasDerivedFrom {
		seenDerived := make(map[string]bool)
		var sessions []map[string]any
		addDerived := func(item map[string]any) {
			b, _ := json.Marshal(item)
			key := string(b)
			if !seenDerived[key] {
				seenDerived[key] = true
				sessions = append(sessions, item)
			}
		}
		seenIDs := make(map[string]bool)
		for _, item := range parsed.derivedFrom {
			addDerived(item)
			if id, ok := item["id"].(string); ok && id != "" {
				seenIDs[id] = true
			}
		}
		for _, entry := range parsed.transcript {
			if ff, ok := entry["forkedFrom"].(map[string]any); ok && ff != nil {
				if sid, okS := ff["sessionId"].(string); okS && forkSessionUUIDRe.MatchString(sid) && !seenIDs[sid] {
					seenIDs[sid] = true
					addDerived(map[string]any{
						"type": "claude_code_session",
						"id":   sid,
						"via":  "fork",
					})
				}
			}
		}
		addDerived(map[string]any{
			"type": "claude_code_session",
			"id":   sourceSessionID,
			"via":  "fork",
		})
		outEntries = append(outEntries, map[string]any{
			"type":      "derived-from",
			"v":         1,
			"sessionId": forkedSessionID,
			"sessions":  sessions,
		})
	}
	if parsed.relocatedCwd != "" {
		outEntries = append(outEntries, map[string]any{
			"type":         "relocated",
			"sessionId":    forkedSessionID,
			"relocatedCwd": parsed.relocatedCwd,
		})
	}

	title := strings.TrimSpace(opts.Title)
	if title == "" {
		derived := parsed.customTitle
		if derived == "" {
			derived = parsed.aiTitle
		}
		if derived == "" {
			derived = firstPromptTitle(mainChain)
		}
		if derived == "" {
			derived = "Forked session"
		}
		title = derived + " (fork)"
	}
	outEntries = append(outEntries, map[string]any{
		"type":        "custom-title",
		"sessionId":   forkedSessionID,
		"customTitle": title,
		"uuid":        uuid.NewString(),
		"timestamp":   nowISO,
	})

	var outBuf bytes.Buffer
	for _, entry := range outEntries {
		lineBytes, mErr := json.Marshal(entry)
		if mErr != nil {
			return "", mErr
		}
		outBuf.Write(lineBytes)
		outBuf.WriteByte('\n')
	}

	targetPath := filepath.Join(projectDir, forkedSessionID+".jsonl")
	if err := os.WriteFile(targetPath, outBuf.Bytes(), 0o600); err != nil {
		return "", err
	}
	return forkedSessionID, nil
}
