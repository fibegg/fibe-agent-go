package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

// ArgEntry represents an ordered default or blocked CLI flag value.
// Value may be bool (true = flag present; false = remove flag in BlockedArgs) or string.
type ArgEntry struct {
	Flag  string
	Value any
}

// ProviderArgsConfig specifies strategy default flags and non-overrideable blocked flags.
type ProviderArgsConfig struct {
	DefaultArgs []ArgEntry
	BlockedArgs []ArgEntry
}

func normalizeFlagKey(key string) string {
	if strings.HasPrefix(key, "-") {
		return key
	}
	if len(key) == 1 {
		return "-" + key
	}
	return "--" + key
}

func normalizeUserArgValue(v any) (any, bool) {
	switch val := v.(type) {
	case bool:
		if val {
			return true, true
		}
		return "false", true
	case string:
		return val, true
	case json.Number:
		f, err := val.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return val.String(), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil, false
		}
		return strconv.FormatFloat(val, 'f', -1, 64), true
	default:
		return nil, false
	}
}

// parseOrderedJSONEntries decodes a JSON object preserving key order.
func parseOrderedJSONEntries(raw string) ([]ArgEntry, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false
	}
	var out []ArgEntry
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, false
		}
		var val any
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		out = append(out, ArgEntry{Flag: key, Value: val})
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	return out, true
}

// BuildProviderArgs merges defaultArgs, PROVIDER_ARGS env JSON overrides, and blockedArgs into CLI tokens.
func BuildProviderArgs(cfg ProviderArgsConfig) []string {
	var order []string
	values := make(map[string]any)
	setFlag := func(flag string, val any) {
		if _, exists := values[flag]; !exists {
			order = append(order, flag)
		}
		values[flag] = val
	}
	delFlag := func(flag string) {
		delete(values, flag)
	}

	for _, entry := range cfg.DefaultArgs {
		flag := normalizeFlagKey(entry.Flag)
		if b, isBool := entry.Value.(bool); isBool && b {
			setFlag(flag, true)
		} else if s, isStr := entry.Value.(string); isStr {
			setFlag(flag, s)
		}
	}

	blockedSet := make(map[string]any, len(cfg.BlockedArgs))
	var blockedOrder []string
	for _, entry := range cfg.BlockedArgs {
		flag := normalizeFlagKey(entry.Flag)
		if _, exists := blockedSet[flag]; !exists {
			blockedOrder = append(blockedOrder, flag)
		}
		blockedSet[flag] = entry.Value
	}

	if raw := os.Getenv("PROVIDER_ARGS"); raw != "" {
		if userEntries, ok := parseOrderedJSONEntries(raw); ok {
			for _, entry := range userEntries {
				flag := normalizeFlagKey(entry.Flag)
				if _, isBlocked := blockedSet[flag]; isBlocked {
					continue
				}
				if normVal, valid := normalizeUserArgValue(entry.Value); valid {
					setFlag(flag, normVal)
				}
			}
		}
	}

	for _, flag := range blockedOrder {
		bVal := blockedSet[flag]
		if b, isBool := bVal.(bool); isBool && !b {
			delFlag(flag)
			continue
		}
		setFlag(flag, bVal)
	}

	var tokens []string
	for _, flag := range order {
		val, exists := values[flag]
		if !exists {
			continue
		}
		tokens = append(tokens, flag)
		if s, isStr := val.(string); isStr {
			tokens = append(tokens, s)
		}
	}
	return tokens
}

// ConversationPathsOptions configures ConversationPaths.
type ConversationPathsOptions struct {
	ConversationDataDir  ConversationDataDirProvider
	WorkspaceSubdir      string
	FallbackWorkspaceDir string
	SessionMarkerFile    string
}

// ConversationPaths shares the provider workspace directory across conversations
// while isolating session marker files per conversation (with legacy fallback for "default").
type ConversationPaths struct {
	opts ConversationPathsOptions
}

func NewConversationPaths(opts ConversationPathsOptions) *ConversationPaths {
	return &ConversationPaths{opts: opts}
}

func (p *ConversationPaths) GetWorkspaceDir() string {
	var shared string
	if p.opts.ConversationDataDir != nil {
		shared = p.opts.ConversationDataDir.GetDefaultConversationDataDir()
		if shared == "" {
			shared = p.opts.ConversationDataDir.GetConversationDataDir()
		}
	}
	if shared != "" {
		return filepath.Join(shared, p.opts.WorkspaceSubdir)
	}
	return p.opts.FallbackWorkspaceDir
}

func (p *ConversationPaths) GetConversationStateDir() string {
	if p.opts.ConversationDataDir == nil {
		return ""
	}
	return p.opts.ConversationDataDir.GetConversationDataDir()
}

func (p *ConversationPaths) GetSessionMarkerPath() string {
	if stateDir := p.GetConversationStateDir(); stateDir != "" {
		return filepath.Join(stateDir, p.opts.SessionMarkerFile)
	}
	return p.GetLegacyWorkspaceMarkerPath()
}

func (p *ConversationPaths) GetLegacyWorkspaceMarkerPath() string {
	return filepath.Join(p.GetWorkspaceDir(), p.opts.SessionMarkerFile)
}

func (p *ConversationPaths) PrepareWorkspace() {
	ws := p.GetWorkspaceDir()
	_ = os.MkdirAll(ws, 0o755)
}

func (p *ConversationPaths) shouldReadLegacyWorkspaceMarker() bool {
	prov := p.opts.ConversationDataDir
	if prov == nil {
		return true
	}
	if prov.GetConversationID() == "default" {
		return true
	}
	defDir := prov.GetDefaultConversationDataDir()
	return defDir != "" && defDir == prov.GetConversationDataDir()
}

func readTrimmedMarker(filePath string) string {
	b, err := os.ReadFile(filePath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (p *ConversationPaths) ReadSessionMarker() string {
	if v := readTrimmedMarker(p.GetSessionMarkerPath()); v != "" {
		return v
	}
	if p.shouldReadLegacyWorkspaceMarker() {
		return readTrimmedMarker(p.GetLegacyWorkspaceMarkerPath())
	}
	return ""
}

func (p *ConversationPaths) WriteSessionMarker(sessionID string) error {
	markerPath := p.GetSessionMarkerPath()
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(markerPath, []byte(sessionID), 0o600)
}

func (p *ConversationPaths) ClearSessionMarker() error {
	err := RemoveIfExists(p.GetSessionMarkerPath())
	if p.shouldReadLegacyWorkspaceMarker() {
		err = errors.Join(err, RemoveIfExists(p.GetLegacyWorkspaceMarkerPath()))
	}
	return err
}

// RemoveIfExists removes a file. A file that is already gone is not an error.
func RemoveIfExists(filePath string) error {
	if err := os.Remove(filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// --- Question Forms & Elicitation (question-form.ts, provider-questions.ts) ---

func asObject(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func trimmedString(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func isTruthy(v any) bool {
	switch val := v.(type) {
	case nil:
		return false
	case bool:
		return val
	case string:
		return val != ""
	case float64:
		return val != 0 && !math.IsNaN(val)
	case int:
		return val != 0
	default:
		return true
	}
}

func sliceRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// FormQuestions normalizes Claude, OpenCode, Codex, and local MCP question arrays.
// Returns nil if invalid; never drops individual items because answers are positional/ID-keyed.
func FormQuestions(input any) []types.FormQuestion {
	var items []any
	switch arr := input.(type) {
	case []any:
		items = arr
	case []map[string]any:
		items = make([]any, len(arr))
		for i, v := range arr {
			items[i] = v
		}
	default:
		return nil
	}
	if len(items) == 0 || len(items) > 8 {
		return nil
	}
	questions := make([]types.FormQuestion, 0, len(items))
	for _, raw := range items {
		if raw == nil {
			return nil
		}
		item, ok := raw.(map[string]any)
		if !ok {
			return nil
		}
		promptVal := item["question"]
		if promptVal == nil {
			promptVal = item["prompt"]
		}
		prompt := trimmedString(promptVal)
		if prompt == "" || len([]rune(prompt)) > 4000 || isTruthy(item["isSecret"]) || isTruthy(item["secret"]) {
			return nil
		}
		id := trimmedString(item["id"])
		if id == "" {
			id = strconv.Itoa(len(questions) + 1)
		}
		for _, existing := range questions {
			if existing.ID == id {
				return nil
			}
		}

		options := make([]types.FormOption, 0)
		if rawChoices, hasOpts := item["options"]; hasOpts && rawChoices != nil {
			choices, ok := rawChoices.([]any)
			if !ok || len(choices) > 16 {
				return nil
			}
			for _, choice := range choices {
				optObj := asObject(choice)
				label := trimmedString(optObj["label"])
				if label == "" || len([]rune(label)) > 500 {
					return nil
				}
				for _, prev := range options {
					if prev.Label == label {
						return nil
					}
				}
				desc := sliceRunes(trimmedString(optObj["description"]), 1000)
				options = append(options, types.FormOption{
					Label:       label,
					Description: desc,
				})
			}
		}
		header := sliceRunes(trimmedString(item["header"]), 150)
		multiSelect := item["multiSelect"] == true || item["multiple"] == true

		allowCustomVal := item["allowCustomText"]
		if allowCustomVal == nil {
			allowCustomVal = item["custom"]
		}
		if allowCustomVal == nil {
			allowCustomVal = item["isOther"]
		}
		allowCustomText := len(options) == 0 || allowCustomVal != false

		questions = append(questions, types.FormQuestion{
			ID:              id,
			Header:          header,
			Prompt:          prompt,
			Options:         options,
			MultiSelect:     multiSelect,
			AllowCustomText: allowCustomText,
		})
	}
	return questions
}

// FlatQuestion renders a FormQuestion list as a single plain-text prompt string.
func FlatQuestion(questions []types.FormQuestion) string {
	lines := make([]string, 0, len(questions))
	for i, q := range questions {
		var b strings.Builder
		if len(questions) > 1 {
			b.WriteString(strconv.Itoa(i + 1))
			b.WriteString(". ")
		}
		b.WriteString(q.Prompt)
		if len(q.Options) > 0 {
			b.WriteString(" (")
			for j, opt := range q.Options {
				if j > 0 {
					b.WriteString(", ")
				}
				b.WriteString(opt.Label)
			}
			b.WriteByte(')')
		}
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

// FormReplyResult holds validated structured answers and flattened text answer.
type FormReplyResult struct {
	Skipped bool
	Answers [][]string
	Answer  string
}

var numberedLinePrefixRe = regexp.MustCompile(`^\d+[.)]\s*`)

// FormReply validates and normalizes a PromptAnswer against FormQuestions, returning nil if invalid.
func FormReply(questions []types.FormQuestion, body types.PromptAnswer) *FormReplyResult {
	if body.Skipped != nil && *body.Skipped {
		return &FormReplyResult{Skipped: true, Answer: ""}
	}
	legacy := body.Answers == nil && body.Answer != nil
	var lines []string
	if legacy {
		trimmed := strings.TrimSpace(*body.Answer)
		lines = regexp.MustCompile(`\r?\n`).Split(trimmed, -1)
	}
	var values [][]string
	if legacy {
		if len(questions) == 1 {
			values = [][]string{{strings.Join(lines, "\n")}}
		} else {
			if len(lines) == 1 && len(questions) > 1 && lines[0] != "" {
				return FormReply(questions[:1], body)
			}
			values = make([][]string, len(lines))
			for i, line := range lines {
				values[i] = []string{numberedLinePrefixRe.ReplaceAllString(line, "")}
			}
		}
	} else {
		values = body.Answers
	}

	if values == nil || len(values) != len(questions) {
		return nil
	}

	answers := make([][]string, 0, len(questions))
	flatRows := make([]string, 0, len(questions))
	for i, q := range questions {
		row := values[i]
		maxChoices := 1
		if q.MultiSelect {
			maxChoices = len(q.Options) + 1
		}
		if len(row) == 0 || len(row) > maxChoices {
			return nil
		}
		selected := make([]string, len(row))
		seen := make(map[string]bool, len(row))
		customCount := 0
		for j, rawSel := range row {
			s := strings.TrimSpace(rawSel)
			if s == "" || len([]rune(s)) > 8000 || seen[s] {
				return nil
			}
			seen[s] = true
			selected[j] = s
			isOpt := false
			for _, opt := range q.Options {
				if opt.Label == s {
					isOpt = true
					break
				}
			}
			if !isOpt {
				customCount++
			}
		}
		maxCustom := 0
		if q.AllowCustomText || legacy {
			maxCustom = 1
		}
		if customCount > maxCustom {
			return nil
		}
		answers = append(answers, selected)
		flatRows = append(flatRows, strings.Join(selected, ", "))
	}
	return &FormReplyResult{
		Answers: answers,
		Answer:  strings.Join(flatRows, "\n"),
	}
}

// CodexAnswers formats askQuestions answers for Codex app-server item/tool/requestUserInput.
func CodexAnswers(ctx context.Context, input any, ask func(context.Context, []types.FormQuestion) ([][]string, error)) map[string]any {
	questions := FormQuestions(input)
	if len(questions) == 0 || ask == nil {
		return map[string]any{"answers": map[string]any{}}
	}
	values, err := ask(ctx, questions)
	if err != nil || len(values) != len(questions) {
		return map[string]any{"answers": map[string]any{}}
	}
	ansMap := make(map[string]any, len(questions))
	for i, q := range questions {
		ansMap[q.ID] = map[string]any{"answers": values[i]}
	}
	return map[string]any{"answers": ansMap}
}

// ClaudeAnswers formats askQuestions answers for Claude AskUserQuestion tool permission callbacks.
func ClaudeAnswers(ctx context.Context, input map[string]any, ask func(context.Context, []types.FormQuestion) ([][]string, error)) map[string]any {
	deny := func() map[string]any {
		return map[string]any{
			"behavior": "deny",
			"message":  "No answer provided. Use your judgment without assuming consent.",
		}
	}
	if input == nil || ask == nil {
		return deny()
	}
	questions := FormQuestions(input["questions"])
	if len(questions) == 0 {
		return deny()
	}
	// Claude keys results by prompt text, so distinct IDs alone cannot
	// represent two questions whose normalized text matches.
	answers := make(map[string]string, len(questions))
	for _, q := range questions {
		if _, duplicate := answers[q.Prompt]; duplicate {
			return deny()
		}
		answers[q.Prompt] = ""
	}
	values, err := ask(ctx, questions)
	if err != nil || len(values) != len(questions) {
		return deny()
	}
	for i, q := range questions {
		row := values[i]
		if q.MultiSelect {
			// Keep the familiar comma-separated list. Quote a literal
			// delimiter or quote so a single choice stays distinguishable.
			row = append([]string(nil), row...)
			for j, choice := range row {
				if strings.Contains(choice, ", ") || strings.ContainsAny(choice, "\"\r\n") {
					row[j] = strconv.Quote(choice)
				}
			}
		}
		answers[q.Prompt] = strings.Join(row, ", ")
	}
	updated := make(map[string]any, len(input)+1)
	for k, v := range input {
		updated[k] = v
	}
	updated["answers"] = answers
	return map[string]any{
		"behavior":     "allow",
		"updatedInput": updated,
	}
}

var elicitSecretFieldRe = regexp.MustCompile(`(?i)password|secret|token|api.?key`)

type orderedSchemaField struct {
	id    string
	field map[string]any
}

func extractOrderedProperties(rawProps json.RawMessage) ([]orderedSchemaField, bool) {
	dec := json.NewDecoder(bytes.NewReader(rawProps))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false
	}
	var fields []orderedSchemaField
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, false
		}
		var val map[string]any
		if err := dec.Decode(&val); err != nil || val == nil {
			return nil, false
		}
		fields = append(fields, orderedSchemaField{id: key, field: val})
	}
	return fields, true
}

// Elicit handles MCP form elicitation requests safely (rejecting URL mode, secrets, and non-string schemas).
func Elicit(ctx context.Context, rawRequest json.RawMessage, ask func(context.Context, []types.FormQuestion) ([][]string, error)) map[string]any {
	cancel := map[string]any{"action": "cancel"}
	if ask == nil || len(rawRequest) == 0 {
		return cancel
	}
	var req struct {
		Mode            string          `json:"mode"`
		Message         string          `json:"message"`
		RequestedSchema json.RawMessage `json:"requestedSchema"`
	}
	if err := json.Unmarshal(rawRequest, &req); err != nil {
		return cancel
	}
	if req.Mode != "" && req.Mode != "form" {
		return cancel
	}
	var schema struct {
		Type       string          `json:"type"`
		Properties json.RawMessage `json:"properties"`
	}
	if len(req.RequestedSchema) == 0 || json.Unmarshal(req.RequestedSchema, &schema) != nil {
		return cancel
	}
	if schema.Type != "object" || len(schema.Properties) == 0 {
		return cancel
	}
	fields, ok := extractOrderedProperties(schema.Properties)
	if !ok || len(fields) == 0 {
		return cancel
	}

	rawQuestions := make([]any, 0, len(fields))
	for _, f := range fields {
		if f.field["type"] != "string" || isTruthy(f.field["format"]) || isTruthy(f.field["writeOnly"]) || isTruthy(f.field["pattern"]) {
			return cancel
		}
		title, _ := f.field["title"].(string)
		desc, _ := f.field["description"].(string)
		if elicitSecretFieldRe.MatchString(f.id + " " + title + " " + desc) {
			return cancel
		}
		var opts []any
		hasEnum := false
		if enumVal, exists := f.field["enum"]; exists && enumVal != nil {
			enumArr, ok := enumVal.([]any)
			if !ok {
				return cancel
			}
			hasEnum = true
			opts = make([]any, 0, len(enumArr))
			for _, label := range enumArr {
				opts = append(opts, map[string]any{"label": label})
			}
		}
		prompt := title
		if prompt == "" {
			prompt = desc
		}
		if prompt == "" {
			prompt = f.id
		}
		rawQuestions = append(rawQuestions, map[string]any{
			"id":              f.id,
			"header":          req.Message,
			"prompt":          prompt,
			"options":         opts,
			"allowCustomText": !hasEnum,
		})
	}

	questions := FormQuestions(rawQuestions)
	if len(questions) == 0 {
		return cancel
	}
	values, err := ask(ctx, questions)
	if err != nil || len(values) != len(fields) {
		return cancel
	}

	content := make(map[string]any, len(fields))
	for i, f := range fields {
		if len(values[i]) == 0 {
			return cancel
		}
		val := values[i][0]
		if enumVal, exists := f.field["enum"]; exists && enumVal != nil {
			enumArr, _ := enumVal.([]any)
			matched := false
			for _, item := range enumArr {
				if s, ok := item.(string); ok && s == val {
					matched = true
					break
				}
			}
			if !matched {
				return cancel
			}
		}
		minLen := 0
		if ml, ok := NumericFloat(f.field["minLength"]); ok {
			minLen = int(ml)
		}
		if len([]rune(val)) < minLen {
			return cancel
		}
		if ml, ok := NumericFloat(f.field["maxLength"]); ok {
			if float64(len([]rune(val))) > ml {
				return cancel
			}
		}
		content[f.id] = val
	}
	return map[string]any{
		"action":  "accept",
		"content": content,
	}
}

// --- Subagent Role Models (subagent-models.ts) ---

type RoleModel struct {
	Role  string
	Model string
}

var (
	reservedSubagentRoles = map[string]bool{
		"constructor":                        true,
		"prototype":                          true,
		"enabled":                            true,
		"max_threads":                        true,
		"max_concurrent_threads_per_session": true,
		"max_depth":                          true,
		"job_max_runtime_seconds":            true,
		"default_subagent_model":             true,
		"default_subagent_reasoning_effort":  true,
		"interrupt_message":                  true,
		"nickname_candidates":                true,
	}
	subagentRoleRe   = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,63}$`)
	subagentModelRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/@+-]{0,199}$`)
	opencodeModelRe  = regexp.MustCompile(`^[^/]+\/.+`)
	opencodeSkipRole = map[string]bool{
		"build": true, "plan": true, "compaction": true, "summary": true, "title": true,
	}

	codexRolesMu     sync.Mutex
	codexRolesDir    string
	codexModelLayers = make(map[string]string)
)

// SubagentModels parses SUBAGENT_MODELS (or raw[0]) into up to 32 validated RoleModel entries in key order.
func SubagentModels(raw ...string) []RoleModel {
	src := ""
	if len(raw) > 0 {
		src = raw[0]
	} else {
		src = os.Getenv("SUBAGENT_MODELS")
	}
	if src == "" {
		return nil
	}
	entries, ok := parseOrderedJSONEntries(src)
	if !ok {
		return nil
	}
	var out []RoleModel
	seen := make(map[string]int)
	for _, entry := range entries {
		role := entry.Flag
		model, isStr := entry.Value.(string)
		if !isStr || !subagentRoleRe.MatchString(role) || reservedSubagentRoles[role] || !subagentModelRe.MatchString(model) {
			continue
		}
		if idx, exists := seen[role]; exists {
			out[idx].Model = model
			continue
		}
		if len(out) == 32 {
			break
		}
		seen[role] = len(out)
		out = append(out, RoleModel{Role: role, Model: model})
	}
	return out
}

// ApplyClaudeRoleHook evaluates the PreToolUse Agent/Task subagent role model override hook.
func ApplyClaudeRoleHook(models []RoleModel, hookEventName, toolName string, toolInput map[string]any) map[string]any {
	if len(models) == 0 || hookEventName != "PreToolUse" || (toolName != "Agent" && toolName != "Task") || toolInput == nil {
		return map[string]any{}
	}
	subType, ok := toolInput["subagent_type"].(string)
	if !ok || subType == "" {
		return map[string]any{}
	}
	mapped := ""
	for _, rm := range models {
		if rm.Role == subType {
			mapped = rm.Model
			break
		}
	}
	if mapped == "" {
		return map[string]any{}
	}
	updated := make(map[string]any, len(toolInput)+1)
	for k, v := range toolInput {
		updated[k] = v
	}
	updated["model"] = mapped
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse",
			"updatedInput":  updated,
		},
	}
}

// OpencodeRoles builds the OPENCODE_CONFIG_CONTENT.agent map for valid subagent models.
func OpencodeRoles(models []RoleModel) map[string]map[string]string {
	out := make(map[string]map[string]string)
	for _, rm := range models {
		if opencodeSkipRole[rm.Role] || !opencodeModelRe.MatchString(rm.Model) {
			continue
		}
		out[rm.Role] = map[string]string{
			"mode":  "subagent",
			"model": rm.Model,
		}
	}
	return out
}

// CodexRoleArgs writes private per-model TOML layer files and returns `-c agents.<role>.config_file="..."` flags.
func CodexRoleArgs(models ...[]RoleModel) []string {
	var list []RoleModel
	if len(models) > 0 {
		list = models[0]
	} else {
		list = SubagentModels()
	}
	if len(list) == 0 {
		return nil
	}
	codexRolesMu.Lock()
	defer codexRolesMu.Unlock()

	if codexRolesDir == "" {
		dir, err := os.MkdirTemp("", "fibe-codex-roles-*")
		if err != nil {
			return nil
		}
		codexRolesDir = dir
	}
	var args []string
	for _, rm := range list {
		file, exists := codexModelLayers[rm.Model]
		if !exists {
			file = filepath.Join(codexRolesDir, strconv.Itoa(len(codexModelLayers))+".toml")
			quotedModel, _ := json.Marshal(rm.Model)
			f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return nil
			}
			_, wErr := f.Write(append(append([]byte("model = "), quotedModel...), '\n'))
			_ = f.Close()
			if wErr != nil {
				return nil
			}
			codexModelLayers[rm.Model] = file
		}
		quotedFile, _ := json.Marshal(file)
		args = append(args, "-c", "agents."+rm.Role+".config_file="+string(quotedFile))
	}
	return args
}

// CleanupCodexRoleArgsDir removes any temporary codex role config directory on process shutdown.
func CleanupCodexRoleArgsDir() {
	codexRolesMu.Lock()
	dir := codexRolesDir
	codexRolesDir = ""
	codexModelLayers = make(map[string]string)
	codexRolesMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// --- ToolUseToEvent & SanitizeLogValue ---

func toStringSlice(v any) ([]string, bool) {
	switch arr := v.(type) {
	case []string:
		return arr, true
	case []any:
		out := make([]string, len(arr))
		for i, item := range arr {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func buildCommandFromInput(input map[string]any) string {
	if input == nil {
		return ""
	}
	argsObj, _ := input["arguments"].(map[string]any)
	base, _ := input["command"].(string)
	if base == "" && argsObj != nil {
		base, _ = argsObj["command"].(string)
	}
	extraArgs, ok := toStringSlice(input["args"])
	if !ok && argsObj != nil {
		extraArgs, ok = toStringSlice(argsObj["args"])
	}
	if !ok {
		extraArgs, _ = toStringSlice(input["arguments"])
	}
	if base != "" && len(extraArgs) > 0 {
		return strings.TrimSpace(strings.TrimSpace(base) + " " + strings.Join(extraArgs, " "))
	}
	if base != "" {
		return base
	}
	if len(extraArgs) > 0 {
		return strings.Join(extraArgs, " ")
	}
	return ""
}

// ToolUseToEvent converts a tool invocation name + input into a legacy ToolEvent.
func ToolUseToEvent(name string, input map[string]any) ToolEvent {
	command := buildCommandFromInput(input)
	var summary, details string
	if input != nil {
		if b, err := json.Marshal(input); err == nil {
			s := string(b)
			if command == "" {
				summary = sliceRunes(s, 200)
			}
			details = sliceRunes(s, 500)
		}
	}
	lower := strings.ToLower(name)
	isFileTool := lower == "write_file" || lower == "edit_file" || lower == "search_replace"
	pathFromInput := ""
	if input != nil {
		if s, ok := input["path"].(string); ok && s != "" {
			pathFromInput = s
		} else if s, ok := input["file_path"].(string); ok && s != "" {
			pathFromInput = s
		} else if s, ok := input["path_input"].(string); ok && s != "" {
			pathFromInput = s
		} else if isFileTool {
			if s, ok := input["name"].(string); ok && s != "" {
				pathFromInput = s
			}
		}
	}
	targetPath := pathFromInput
	if targetPath == "" {
		targetPath = name
	}
	if isFileTool && targetPath != "" {
		displayName := name
		if pathFromInput != "" {
			parts := strings.FieldsFunc(pathFromInput, func(r rune) bool { return r == '/' || r == '\\' })
			if len(parts) > 0 {
				displayName = parts[len(parts)-1]
			}
		}
		if displayName == "" {
			displayName = "file"
		}
		return ToolEvent{
			Kind:    "file_created",
			Name:    displayName,
			Path:    targetPath,
			Summary: summary,
		}
	}
	toolName := name
	if toolName == "" {
		toolName = "tool"
	}
	return ToolEvent{
		Kind:    "tool_call",
		Name:    toolName,
		Summary: summary,
		Command: command,
		Details: details,
	}
}

var (
	apiKeyLogRe        = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[A-Za-z0-9_-]{8,})\b`)
	secretFieldLogRe   = regexp.MustCompile(`(?i)(\b(?:authorization|x-api-key|[\w-]*(?:api[-_]?key|token|password|secret))["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|(?:(?:Bearer|Basic)\s+)?(?:\[redacted\]|[^\s,;}\]]+))`)
	authSchemeLogRe    = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/-]+=*`)
	urlCredentialLogRe = regexp.MustCompile(`(?i)\b(https?://)[^/\s@]+@`)
)

// SanitizeLogValue strips ANSI escapes, redacts tokens/keys/URL credentials, and caps output at 500 chars.
func SanitizeLogValue(value string) string {
	s := types.StripANSI(value)
	s = secretFieldLogRe.ReplaceAllString(s, "${1}[redacted]")
	s = authSchemeLogRe.ReplaceAllString(s, "${1} [redacted]")
	s = urlCredentialLogRe.ReplaceAllString(s, "${1}[redacted]@")
	s = apiKeyLogRe.ReplaceAllString(s, "[redacted]")
	return sliceRunes(s, 500)
}
