package postinit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const (
	StatePending   = "pending"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"

	StateFilename      = "post-init-state.json"
	LockDirectory      = ".post-init-execution.lock"
	OutputLimit        = 65536
	ErrorLimit         = 1024
	DefaultTimeoutMs   = 600_000
	DefaultKillGraceMs = 500
	// outputDrainGrace is how long a finished script's output is waited for.
	outputDrainGrace = time.Second
)

var (
	instanceID     = uuid.NewString()
	secretEnvKeyRe = regexp.MustCompile(`(?i)TOKEN|SECRET|PASSWORD|API_?KEY|CREDENTIAL|AUTH|ENCRYPTION_?KEY|PRIVATE_?KEY`)
	postInitLog    = logger.New("PostInit")
)

// PostInitConflictError indicates setup execution is already active or retry is not allowed (HTTP 409).
type PostInitConflictError struct{}

func (e *PostInitConflictError) Error() string {
	return "Setup execution is already active or retry is not allowed"
}

// ErrPostInitConflict is returned when retry is rejected due to an active claim or non-failed state.
var ErrPostInitConflict = &PostInitConflictError{}

// PostInitStateFile is the on-disk JSON schema of <dataDir>/post-init-state.json.
type PostInitStateFile struct {
	State           string `json:"state"`
	RunID           string `json:"runId,omitempty"`
	ScriptDigest    string `json:"scriptDigest,omitempty"`
	Output          string `json:"output,omitempty"`
	Error           string `json:"error,omitempty"`
	StartedAt       string `json:"startedAt,omitempty"`
	FinishedAt      string `json:"finishedAt,omitempty"`
	NoSetupRequired bool   `json:"noSetupRequired,omitempty"`
}

// InitStatusResponse is the HTTP wire response for GET /api/init-status and POST /api/init-status/retry.
type InitStatusResponse struct {
	State           string `json:"state"`
	Output          string `json:"output,omitempty"`
	Error           string `json:"error,omitempty"`
	FinishedAt      string `json:"finishedAt,omitempty"`
	SystemPrompt    string `json:"systemPrompt,omitempty"`
	RunID           string `json:"runId,omitempty"`
	ScriptDigest    string `json:"scriptDigest,omitempty"`
	NoSetupRequired bool   `json:"noSetupRequired,omitempty"`
}

// PostInitOptions configures script environment overrides and execution deadlines.
type PostInitOptions struct {
	Env         map[string]string
	TimeoutMs   int
	KillGraceMs int
}

type claim struct {
	RunID        string  `json:"runId"`
	PID          int     `json:"pid"`
	InstanceID   string  `json:"instanceId"`
	ProcessStart *string `json:"processStart"`
}

// PostInitRunner exposes post-init execution, boot recovery, and status formatting methods.
type PostInitRunner struct{}

// NewPostInitRunner returns a new PostInitRunner.
func NewPostInitRunner() *PostInitRunner {
	return &PostInitRunner{}
}

func (r *PostInitRunner) ReadState(dataDir string) *PostInitStateFile {
	return ReadPostInitState(dataDir)
}

func (r *PostInitRunner) WriteState(dataDir string, payload PostInitStateFile) error {
	return WritePostInitState(dataDir, payload)
}

func (r *PostInitRunner) RecoverOnBoot(dataDir string) *PostInitStateFile {
	return RecoverPostInitOnBoot(dataDir)
}

func (r *PostInitRunner) StartOnce(dataDir, script, cwd string, opts ...PostInitOptions) (<-chan struct{}, error) {
	return StartPostInitOnce(dataDir, script, cwd, opts...)
}

func (r *PostInitRunner) RunOnce(dataDir, script, cwd string, opts ...PostInitOptions) error {
	return RunPostInitOnce(dataDir, script, cwd, opts...)
}

func (r *PostInitRunner) StartRetryFailed(dataDir, script, cwd string, opts ...PostInitOptions) (<-chan struct{}, error) {
	return StartRetryPostInitFailed(dataDir, script, cwd, opts...)
}

func (r *PostInitRunner) RetryFailed(dataDir, script, cwd string, opts ...PostInitOptions) error {
	return RetryPostInitFailed(dataDir, script, cwd, opts...)
}

func (r *PostInitRunner) GetInitStatusResponse(dataDir, script, systemPrompt string) InitStatusResponse {
	return GetInitStatusResponse(dataDir, script, systemPrompt)
}

// BuildInitStatusResponse converts script, systemPrompt, and persisted state into the API response shape.
func BuildInitStatusResponse(script, systemPrompt string, stateFile *PostInitStateFile) InitStatusResponse {
	if stateFile == nil && script == "" {
		return InitStatusResponse{
			State:           StateSucceeded,
			NoSetupRequired: true,
			SystemPrompt:    systemPrompt,
		}
	}
	if stateFile == nil {
		return InitStatusResponse{
			State:        StatePending,
			SystemPrompt: systemPrompt,
		}
	}
	return InitStatusResponse{
		State:           stateFile.State,
		RunID:           stateFile.RunID,
		ScriptDigest:    stateFile.ScriptDigest,
		NoSetupRequired: stateFile.NoSetupRequired,
		Output:          stateFile.Output,
		Error:           stateFile.Error,
		FinishedAt:      stateFile.FinishedAt,
		SystemPrompt:    systemPrompt,
	}
}

// GetInitStatusResponse reads post-init-state.json from dataDir and builds the InitStatusResponse.
func GetInitStatusResponse(dataDir, script, systemPrompt string) InitStatusResponse {
	return BuildInitStatusResponse(script, systemPrompt, ReadPostInitState(dataDir))
}

func nowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

func processStart(pid int) *string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil
	}
	content := string(data)
	idx := strings.LastIndex(content, ") ")
	if idx < 0 {
		return nil
	}
	fields := strings.Split(content[idx+2:], " ")
	if len(fields) <= 19 || fields[19] == "" {
		return nil
	}
	val := fields[19]
	return &val
}

func claimPath(dataDir string) string {
	return filepath.Join(dataDir, LockDirectory, "claim.json")
}

func readClaim(dataDir string) *claim {
	data, err := os.ReadFile(claimPath(dataDir))
	if err != nil {
		return nil
	}
	var c claim
	if err := json.Unmarshal(data, &c); err != nil {
		return nil
	}
	return &c
}

func claimAlive(c *claim) bool {
	if c == nil || c.PID <= 0 {
		return false
	}
	if err := syscall.Kill(c.PID, 0); err != nil {
		return false
	}
	start := processStart(c.PID)
	if c.ProcessStart != nil && *c.ProcessStart != "" && start != nil && *start != "" {
		return *c.ProcessStart == *start
	}
	return c.PID != os.Getpid() || c.InstanceID == instanceID
}

func releaseLock(dataDir, runID string) {
	c := readClaim(dataDir)
	if c != nil && c.RunID == runID {
		_ = os.RemoveAll(filepath.Join(dataDir, LockDirectory))
	}
}

// ReadPostInitState reads and validates <dataDir>/post-init-state.json.
// Returns nil if the file does not exist; returns a failed state if unreadable or invalid.
func ReadPostInitState(dataDir string) *PostInitStateFile {
	p := filepath.Join(dataDir, StateFilename)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &PostInitStateFile{
			State: StateFailed,
			Error: "Persisted setup status is unreadable; explicit retry is required",
		}
	}

	var value PostInitStateFile
	if err := json.Unmarshal(data, &value); err != nil {
		return &PostInitStateFile{
			State: StateFailed,
			Error: "Persisted setup status is unreadable; explicit retry is required",
		}
	}
	if value.State == "done" {
		value.State = StateSucceeded
	}
	switch value.State {
	case StatePending, StateRunning, StateSucceeded, StateFailed:
		return &value
	default:
		return &PostInitStateFile{
			State: StateFailed,
			Error: "Persisted setup status is unreadable; explicit retry is required",
		}
	}
}

// WritePostInitState atomically writes <dataDir>/post-init-state.json with mode 0600.
func WritePostInitState(dataDir string, payload PostInitStateFile) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	encoded, err := marshalJSON(payload)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, fmt.Sprintf("%s.%s.tmp", StateFilename, uuid.NewString()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, filepath.Join(dataDir, StateFilename)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// RecoverPostInitOnBoot cleans stale locks and marks interrupted running/pending states as failed.
// If an active claim is still alive, lock and state are left untouched.
func RecoverPostInitOnBoot(dataDir string) *PostInitStateFile {
	state := ReadPostInitState(dataDir)
	c := readClaim(dataDir)
	if c != nil && claimAlive(c) {
		return state
	}
	lockDir := filepath.Join(dataDir, LockDirectory)
	if c != nil {
		_ = os.RemoveAll(lockDir)
	} else if _, err := os.Stat(lockDir); err == nil {
		_ = os.RemoveAll(lockDir)
	}
	if state != nil && (state.State == StateRunning || state.State == StatePending) {
		failed := *state
		failed.State = StateFailed
		failed.Error = "Setup was interrupted by a runtime restart; explicit retry is required"
		failed.FinishedAt = nowISO()
		_ = WritePostInitState(dataDir, failed)
		return &failed
	}
	return state
}

func redactSecrets(value string, secrets []string) string {
	result := value
	for _, secret := range secrets {
		if secret != "" {
			result = strings.ReplaceAll(result, secret, "[REDACTED]")
		}
	}
	return result
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func splitTrailingIncompleteUTF8(b []byte) (complete, incomplete []byte) {
	n := len(b)
	if n == 0 {
		return b, nil
	}
	limit := n - 3
	if limit < 0 {
		limit = 0
	}
	for pos := n - 1; pos >= limit; pos-- {
		if (b[pos] & 0xC0) != 0x80 {
			if !utf8.FullRune(b[pos:]) {
				return b[:pos], b[pos:]
			}
			return b, nil
		}
	}
	return b, nil
}

func decodeValidUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		sb.WriteRune(r)
		b = b[size:]
	}
	return sb.String()
}

// OutputCapture buffers streamed UTF-8 output, redacting secrets across chunk and truncation
// boundaries while capping retained memory to OutputLimit runes.
type OutputCapture struct {
	mu        sync.Mutex
	secrets   []string
	hold      int
	limit     int
	utf8Tail  []byte
	pending   string
	buf       strings.Builder
	runeCount int
}

// NewOutputCapture constructs an OutputCapture holding at least hold bytes for boundary-safe redaction.
func NewOutputCapture(secrets []string, hold int) *OutputCapture {
	return NewOutputCaptureWithLimit(secrets, hold, OutputLimit)
}

// NewOutputCaptureWithLimit constructs an OutputCapture with an explicit rune limit.
func NewOutputCaptureWithLimit(secrets []string, hold, limit int) *OutputCapture {
	if hold < 1 {
		hold = 1
	}
	if limit < 0 {
		limit = 0
	}
	cp := make([]string, len(secrets))
	copy(cp, secrets)
	return &OutputCapture{
		secrets: cp,
		hold:    hold,
		limit:   limit,
	}
}

func (c *OutputCapture) appendCappedLocked(s string) {
	if c.runeCount >= c.limit || s == "" {
		return
	}
	remaining := c.limit - c.runeCount
	if len(s) <= remaining {
		c.buf.WriteString(s)
		c.runeCount += utf8.RuneCountInString(s)
		return
	}
	count := 0
	for i := range s {
		if count == remaining {
			c.buf.WriteString(s[:i])
			c.runeCount = c.limit
			return
		}
		count++
	}
	c.buf.WriteString(s)
	c.runeCount += count
}

// Append ingests raw output bytes, preserving multi-byte UTF-8 sequences and secret boundaries.
func (c *OutputCapture) Append(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	var combined []byte
	if len(c.utf8Tail) > 0 {
		combined = make([]byte, len(c.utf8Tail)+len(chunk))
		copy(combined, c.utf8Tail)
		copy(combined[len(c.utf8Tail):], chunk)
	} else {
		combined = chunk
	}

	complete, incomplete := splitTrailingIncompleteUTF8(combined)
	if len(incomplete) > 0 {
		c.utf8Tail = append(c.utf8Tail[:0], incomplete...)
	} else {
		c.utf8Tail = c.utf8Tail[:0]
	}

	if len(complete) > 0 {
		c.pending += decodeValidUTF8(complete)
	}
	if len(c.pending) <= c.hold {
		return
	}

	// Redact the entire overlap before selecting a bounded prefix. A secret
	// crossing either a chunk or the output limit cannot leave its prefix.
	cut := len(c.pending) - c.hold
	for cut > 0 && !utf8.RuneStart(c.pending[cut]) {
		cut--
	}
	safeCut := cut
	for _, secret := range c.secrets {
		if secret == "" {
			continue
		}
		searchFrom := cut - len(secret)
		if searchFrom < 0 {
			searchFrom = 0
		}
		for pos := searchFrom; pos < cut; {
			idx := strings.Index(c.pending[pos:], secret)
			if idx < 0 {
				break
			}
			start := pos + idx
			if start >= cut {
				break
			}
			if start+len(secret) > cut && start < safeCut {
				safeCut = start
			}
			pos = start + 1
		}
	}

	if safeCut > 0 {
		if c.runeCount < c.limit {
			c.appendCappedLocked(redactSecrets(c.pending[:safeCut], c.secrets))
		}
		c.pending = c.pending[safeCut:]
	}
}

// Finish flushes any buffered trailing bytes and pending overlap, returning the redacted capped output.
func (c *OutputCapture) Finish() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.utf8Tail) > 0 {
		c.pending += decodeValidUTF8(c.utf8Tail)
		c.utf8Tail = c.utf8Tail[:0]
	}
	if c.pending != "" {
		if c.runeCount < c.limit {
			c.appendCappedLocked(redactSecrets(c.pending, c.secrets))
		}
		c.pending = ""
	}
	return c.buf.String()
}

func mergeEnvironment(overrides map[string]string) (envMap map[string]string, envSlice []string) {
	envMap = make(map[string]string)
	for _, kv := range os.Environ() {
		if eq := strings.IndexByte(kv, '='); eq >= 0 {
			envMap[kv[:eq]] = kv[eq+1:]
		}
	}
	for k, v := range overrides {
		envMap[k] = v
	}
	envSlice = make([]string, 0, len(envMap))
	for k, v := range envMap {
		// Preserve promoted script inputs, including MCP_CONFIG_JSON, while
		// keeping aggregate settings and the storage key private.
		switch k {
		case "ENCRYPTION_KEY", "FIBE_SETTINGS_JSON", "OPENCODE_CONFIG_CONTENT":
			continue
		}
		envSlice = append(envSlice, k+"="+v)
	}
	return envMap, envSlice
}

// A script can print an individual input without printing the JSON that
// transported it. Include sensitive leaves in the streaming redaction set.
func collectConfigSecrets(value any, sensitive bool, secrets *[]string) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			private := sensitive || secretEnvKeyRe.MatchString(key) ||
				key == "headers" || key == "env" || key == "environment"
			collectConfigSecrets(child, private, secrets)
		}
	case []any:
		for _, child := range v {
			collectConfigSecrets(child, sensitive, secrets)
		}
	case string:
		if sensitive && v != "" {
			*secrets = append(*secrets, v)
			if bearer, ok := strings.CutPrefix(v, "Bearer "); ok && bearer != "" {
				*secrets = append(*secrets, bearer)
			}
		}
	}
}

func extractSecrets(envMap map[string]string) []string {
	var secrets []string
	for k, v := range envMap {
		if v == "" {
			continue
		}
		switch k {
		case "MCP_CONFIG_JSON", "FIBE_SETTINGS_JSON", "OPENCODE_CONFIG_CONTENT":
			var parsed any
			before := len(secrets)
			if json.Unmarshal([]byte(v), &parsed) == nil {
				collectConfigSecrets(parsed, false, &secrets)
			} else {
				secrets = append(secrets, v)
				continue
			}
			if k != "MCP_CONFIG_JSON" || len(secrets) != before {
				secrets = append(secrets, v)
			}
		}
		if strings.HasPrefix(k, "FIBE_PRESET_INPUT_") || secretEnvKeyRe.MatchString(k) {
			secrets = append(secrets, v)
		}
	}
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	return secrets
}

func formatSignalName(sig syscall.Signal) string {
	if name := unix.SignalName(sig); name != "" {
		return name
	}
	return fmt.Sprintf("SIG%d", int(sig))
}

func killProcessGroup(pid int, sig syscall.Signal) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, sig)
}

func startRun(dataDir, script, cwd string, opts PostInitOptions, retry bool) (<-chan struct{}, error) {
	closedDone := make(chan struct{})
	close(closedDone)

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	lockDir := filepath.Join(dataDir, LockDirectory)
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		if retry {
			return nil, ErrPostInitConflict
		}
		return closedDone, nil
	}

	runID := uuid.NewString()
	c := claim{
		RunID:        runID,
		PID:          os.Getpid(),
		InstanceID:   instanceID,
		ProcessStart: processStart(os.Getpid()),
	}
	claimBytes, err := marshalJSON(c)
	if err != nil {
		_ = os.RemoveAll(lockDir)
		return nil, err
	}
	if err := os.WriteFile(claimPath(dataDir), claimBytes, 0o600); err != nil {
		_ = os.RemoveAll(lockDir)
		return nil, err
	}
	_ = os.Chmod(claimPath(dataDir), 0o600)

	existing := ReadPostInitState(dataDir)
	if (retry && (existing == nil || existing.State != StateFailed)) || (!retry && existing != nil) {
		releaseLock(dataDir, runID)
		if retry {
			return nil, ErrPostInitConflict
		}
		return closedDone, nil
	}

	sum := sha256.Sum256([]byte(script))
	scriptDigest := hex.EncodeToString(sum[:])
	startedAt := nowISO()
	envMap, envSlice := mergeEnvironment(opts.Env)
	secrets := extractSecrets(envMap)

	// Persist running state synchronously before returning so concurrent callers and
	// POST /api/init-status/retry immediately observe the new runId and running state.
	if err := WritePostInitState(dataDir, PostInitStateFile{
		State:        StateRunning,
		RunID:        runID,
		ScriptDigest: scriptDigest,
		StartedAt:    startedAt,
	}); err != nil {
		releaseLock(dataDir, runID)
		return nil, err
	}

	if script == "" {
		_ = WritePostInitState(dataDir, PostInitStateFile{
			State:           StateSucceeded,
			RunID:           runID,
			ScriptDigest:    scriptDigest,
			StartedAt:       startedAt,
			FinishedAt:      nowISO(),
			NoSetupRequired: true,
		})
		releaseLock(dataDir, runID)
		return closedDone, nil
	}

	timeoutMs := opts.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = DefaultTimeoutMs
	}
	killGraceMs := opts.KillGraceMs
	if killGraceMs <= 0 {
		killGraceMs = DefaultKillGraceMs
	}

	hold := 1
	for _, s := range secrets {
		if len(s) > hold {
			hold = len(s)
		}
	}
	stdoutCap := NewOutputCapture(secrets, hold)
	stderrCap := NewOutputCapture(secrets, hold)

	done := make(chan struct{})
	var finishMu sync.Mutex
	terminal := false

	writeTerminalState := func(state, errMsg string) bool {
		finishMu.Lock()
		if terminal {
			finishMu.Unlock()
			return false
		}
		terminal = true
		finishMu.Unlock()

		current := ReadPostInitState(dataDir)
		if current != nil && current.RunID == runID && current.State == StateRunning {
			parts := make([]string, 0, 2)
			if out := stdoutCap.Finish(); out != "" {
				parts = append(parts, out)
			}
			if errOut := stderrCap.Finish(); errOut != "" {
				parts = append(parts, errOut)
			}
			output := truncateRunes(redactSecrets(strings.Join(parts, "\n"), secrets), OutputLimit)
			errText := ""
			if errMsg != "" {
				errText = truncateRunes(redactSecrets(errMsg, secrets), ErrorLimit)
			}
			_ = WritePostInitState(dataDir, PostInitStateFile{
				State:        state,
				RunID:        runID,
				ScriptDigest: scriptDigest,
				StartedAt:    startedAt,
				FinishedAt:   nowISO(),
				Output:       output,
				Error:        errText,
			})
		}
		return true
	}

	go func() {
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = cwd
		cmd.Env = envSlice
		cmd.Stdin = nil
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		// Own pipes: with Cmd's, Wait closes the read end, and a service the script
		// left running would be stopped by its next write.
		stdoutPipe, stdoutWrite, errOut := os.Pipe()
		stderrPipe, stderrWrite, errErr := os.Pipe()
		cmd.Stdout, cmd.Stderr = stdoutWrite, stderrWrite
		startErr := errors.Join(errOut, errErr)
		if startErr == nil {
			startErr = cmd.Start()
		}
		// The script holds its own copies of the write ends.
		for _, f := range []*os.File{stdoutWrite, stderrWrite} {
			if f != nil {
				_ = f.Close()
			}
		}
		if startErr != nil {
			for _, f := range []*os.File{stdoutPipe, stderrPipe} {
				if f != nil {
					_ = f.Close()
				}
			}
			writeTerminalState(StateFailed, "Setup process could not be started")
			releaseLock(dataDir, runID)
			close(done)
			return
		}

		pid := cmd.Process.Pid
		reaped := make(chan struct{})

		var readWG sync.WaitGroup
		readPipe := func(r io.ReadCloser, cap *OutputCapture) {
			defer readWG.Done()
			defer r.Close()
			buf := make([]byte, 4096)
			for {
				n, rErr := r.Read(buf)
				if n > 0 {
					cap.Append(buf[:n])
				}
				if rErr != nil {
					return
				}
			}
		}
		readWG.Add(2)
		go readPipe(stdoutPipe, stdoutCap)
		go readPipe(stderrPipe, stderrCap)

		timer := time.AfterFunc(time.Duration(timeoutMs)*time.Millisecond, func() {
			timeoutSecs := strconv.FormatFloat(float64(timeoutMs)/1000.0, 'f', -1, 64)
			if !writeTerminalState(StateFailed, fmt.Sprintf("Script timed out after %s seconds", timeoutSecs)) {
				return
			}
			killProcessGroup(pid, syscall.SIGTERM)
			postInitLog.Warn("Post-init setup failed: execution deadline exceeded")
			time.Sleep(time.Duration(killGraceMs) * time.Millisecond)
			killProcessGroup(pid, syscall.SIGKILL)
			select {
			case <-reaped:
			case <-time.After(50 * time.Millisecond):
			}
			releaseLock(dataDir, runID)
			close(done)
		})

		// The script's own exit decides the outcome. A service it started may keep
		// the output open, so that is only waited for briefly and then drained.
		waitErr := cmd.Wait()
		close(reaped)
		// The deadline is for the script, not for the wait on its output.
		timer.Stop()
		drained := make(chan struct{})
		go func() {
			readWG.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(outputDrainGrace):
		}

		var state, errMsg string
		if cmd.ProcessState != nil {
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
				if ws.Signaled() {
					state = StateFailed
					errMsg = fmt.Sprintf("Exit code null, signal %s", formatSignalName(ws.Signal()))
				} else if ws.Exited() {
					code := ws.ExitStatus()
					if code == 0 {
						state = StateSucceeded
					} else {
						state = StateFailed
						errMsg = fmt.Sprintf("Exit code %d", code)
					}
				} else if waitErr != nil {
					state = StateFailed
					errMsg = "Exit code null"
				} else {
					state = StateSucceeded
				}
			} else if waitErr != nil {
				state = StateFailed
				errMsg = fmt.Sprintf("Exit code %d", cmd.ProcessState.ExitCode())
			} else {
				state = StateSucceeded
			}
		} else if waitErr != nil {
			state = StateFailed
			errMsg = "Exit code null"
		} else {
			state = StateSucceeded
		}

		if writeTerminalState(state, errMsg) {
			releaseLock(dataDir, runID)
			close(done)
		}
	}()

	return done, nil
}

func firstOpts(opts []PostInitOptions) PostInitOptions {
	if len(opts) > 0 {
		return opts[0]
	}
	return PostInitOptions{}
}

// StartPostInitOnce synchronously claims execution if no state/lock exists, writes running state,
// and executes script asynchronously. Returns a channel closed upon completion.
func StartPostInitOnce(dataDir, script, cwd string, opts ...PostInitOptions) (<-chan struct{}, error) {
	return startRun(dataDir, script, cwd, firstOpts(opts), false)
}

// RunPostInitOnce executes StartPostInitOnce and waits until completion.
func RunPostInitOnce(dataDir, script, cwd string, opts ...PostInitOptions) error {
	done, err := StartPostInitOnce(dataDir, script, cwd, opts...)
	if err != nil {
		return err
	}
	<-done
	return nil
}

// StartRetryPostInitFailed synchronously verifies state=="failed" and no active lock,
// claims a new runId, writes running state, and launches the script asynchronously.
// Returns ErrPostInitConflict synchronously when retry is not allowed.
func StartRetryPostInitFailed(dataDir, script, cwd string, opts ...PostInitOptions) (<-chan struct{}, error) {
	return startRun(dataDir, script, cwd, firstOpts(opts), true)
}

// RetryPostInitFailed executes StartRetryPostInitFailed and waits until completion.
func RetryPostInitFailed(dataDir, script, cwd string, opts ...PostInitOptions) error {
	done, err := StartRetryPostInitFailed(dataDir, script, cwd, opts...)
	if err != nil {
		return err
	}
	<-done
	return nil
}
