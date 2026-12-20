package mcp

import (
	"errors"
	"os"
	"time"
)

// LocalMCPServerName is the MCP serverInfo.name advertised by the local stdio MCP server.
const LocalMCPServerName = "fibe-agent-local"

// DefaultAskTimeout is how long interactive prompts wait for an operator reply before timing out.
const DefaultAskTimeout = 5 * time.Minute

// InboxConversationID is the system inbox conversation, which never has interactive UI listeners.
const InboxConversationID = "inbox"

// Local runtime MCP tool names exposed by fibe-agent-local.
const (
	ToolAskUser       = "ask_user"
	ToolConfirmAction = "confirm_action"
	ToolAttachFile    = "attach_file"
	ToolSetMode       = "set_mode"
	ToolGetMode       = "get_mode"
	ToolNotify        = "notify"
	ToolSetTitle      = "set_title"
)

// Sentinel errors returned by LocalMCPService prompt operations.
var (
	// ErrStalePrompt maps to HTTP 409 {"error":"stale_prompt"} and WS error {error:"stale_prompt",statusCode:409}.
	ErrStalePrompt = errors.New("stale_prompt")
	// ErrInvalidAnswers maps to HTTP 400 Bad Request for malformed form answers.
	ErrInvalidAnswers = errors.New("invalid_answers")
	// ErrPromptCancelled is returned to callers waiting on a prompt that was cancelled.
	ErrPromptCancelled = errors.New("prompt_cancelled")
	// ErrServerShuttingDown matches the shutdown error string emitted when LocalMCPService closes.
	ErrServerShuttingDown = errors.New("Server shutting down")
)

// LocalToolCallRequest is the payload POSTed to /api/local-tool-call by the stdio MCP child.
type LocalToolCallRequest struct {
	RequestID      string         `json:"requestId"`
	Tool           string         `json:"tool"`
	Args           map[string]any `json:"args"`
	ConversationID string         `json:"conversationId,omitempty"`
}

// LocalToolCallResponse is the JSON body returned by /api/local-tool-call (HTTP 200 when authenticated).
type LocalToolCallResponse struct {
	RequestID string `json:"requestId"`
	OK        bool   `json:"ok"`
	Result    any    `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
}

// OutboundEvent is emitted by LocalMCPService for WebSocket broadcast and side-effect routing.
type OutboundEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// LocalMCPLaunch describes how provider CLIs spawn the local stdio MCP server binary.
type LocalMCPLaunch struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// MCPServerEntry matches mcp-config-writer.ts McpServerEntry.
type MCPServerEntry struct {
	ServerURL         string            `json:"serverUrl,omitempty"`
	AuthHeader        string            `json:"authHeader,omitempty"`
	BearerTokenEnvVar string            `json:"bearerTokenEnvVar,omitempty"`
	Type              string            `json:"type,omitempty"`
	Command           string            `json:"command,omitempty"`
	Args              []string          `json:"args,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Headers           map[string]string `json:"headers,omitempty"`
	EnvHeaders        map[string]string `json:"envHeaders,omitempty"`
}

// ResolveLocalMCPLaunch builds the stdio launch spec for the current Go binary in FIBE_LOCAL_MCP_SERVER=1 mode.
func ResolveLocalMCPLaunch() LocalMCPLaunch {
	execPath, err := os.Executable()
	if err != nil || execPath == "" {
		if len(os.Args) > 0 {
			execPath = os.Args[0]
		}
	}
	return ResolveLocalMCPLaunchFromEnv(execPath, os.Getenv)
}

// ResolveLocalMCPLaunchFromEnv builds a LocalMCPLaunch using an explicit executable path and env lookup.
func ResolveLocalMCPLaunchFromEnv(execPath string, getenv func(string) string) LocalMCPLaunch {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	port := getenv("PORT")
	if port == "" {
		port = "3000"
	}
	env := map[string]string{
		"FIBE_LOCAL_MCP_SERVER": "1",
		"PORT":                  port,
	}
	if pw := getenv("AGENT_PASSWORD"); pw != "" {
		env["AGENT_PASSWORD"] = pw
	}
	if tok := getenv("FIBE_LOCAL_MCP_TOKEN"); tok != "" {
		env["FIBE_LOCAL_MCP_TOKEN"] = tok
	}
	if convID := getenv("CONVERSATION_ID"); convID != "" {
		env["CONVERSATION_ID"] = convID
	}
	return LocalMCPLaunch{
		Command: execPath,
		Args:    []string{},
		Env:     env,
	}
}
