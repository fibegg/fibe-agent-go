package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const (
	maxFramedMessageBytes = 64 * 1024 * 1024 // 64 MiB defensive upper bound for Content-Length frames
	mcpProtocolVersion    = "2024-11-05"
	mcpServerVersion      = "1.0.0"
)

// ToolDefinition matches the MCP tools/list item schema.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// LocalToolDefinitions returns the exact 7 fibe-agent-local MCP tool definitions matching local-mcp.server.ts.
func LocalToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name: ToolAskUser,
			Description: "Ask the operator (user) a question and wait for their typed answer. " +
				"Returns { answer: string }. Use for open-ended questions.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question": map[string]any{
						"type":        "string",
						"description": "The question to display to the user.",
					},
					"placeholder": map[string]any{
						"type":        "string",
						"description": "Optional hint text inside the input field.",
					},
					"questions": map[string]any{
						"type":        "array",
						"minItems":    1,
						"maxItems":    8,
						"description": "Optional ordered form. Include a plain-text summary in question. Returns answers as one list of strings per question, or skipped.",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"prompt"},
							"properties": map[string]any{
								"prompt":          map[string]any{"type": "string"},
								"header":          map[string]any{"type": "string"},
								"multiSelect":     map[string]any{"type": "boolean"},
								"allowCustomText": map[string]any{"type": "boolean"},
								"options": map[string]any{
									"type":     "array",
									"maxItems": 16,
									"items": map[string]any{
										"type":     "object",
										"required": []string{"label"},
										"properties": map[string]any{
											"label":       map[string]any{"type": "string"},
											"description": map[string]any{"type": "string"},
										},
									},
								},
							},
						},
					},
					"suggestions": map[string]any{
						"type":        "array",
						"description": "Optional short suggested replies. The question must also make sense without them. The user can type any answer.",
						"maxItems":    6,
						"items": map[string]any{
							"type":      "string",
							"minLength": 1,
							"maxLength": 80,
						},
					},
				},
				"required": []string{"question"},
			},
		},
		{
			Name: ToolConfirmAction,
			Description: "Ask the operator to confirm or deny an action. Returns { confirmed: boolean }. " +
				"Use before irreversible operations.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message": map[string]any{
						"type":        "string",
						"description": "Description of the action to confirm.",
					},
					"confirmLabel": map[string]any{
						"type":        "string",
						"description": `Label for the confirm button (default: "Yes").`,
					},
					"cancelLabel": map[string]any{
						"type":        "string",
						"description": `Label for the cancel button (default: "No").`,
					},
				},
				"required": []string{"message"},
			},
		},
		{
			Name: ToolAttachFile,
			Description: "Attach a completed workspace file to your current reply. Use this for deliverables, including images, PDF and interactive self-contained GLB 2.0 models. " +
				"Save the file first. Never send local paths as links to the user. Up to five files, 20 MiB each. Each revision is a separate snapshot.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Relative file path in your working directory. No URLs or data.",
					},
					"caption": map[string]any{
						"type":        "string",
						"maxLength":   500,
						"description": "Optional plain text description.",
					},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
		},
		{
			Name: ToolSetMode,
			Description: "Set the agent mode. Returns { ok: true, mode: string }. " +
				"Valid values: exploring, casting, overseeing, build.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"mode": map[string]any{
						"type":        "string",
						"enum":        []string{"exploring", "casting", "overseeing", "build"},
						"description": "The new agent mode.",
					},
				},
				"required": []string{"mode"},
			},
		},
		{
			Name:        ToolGetMode,
			Description: "Return the current agent mode display string. Returns { mode: string }.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name: ToolNotify,
			Description: "Send a non-blocking toast notification to the chat UI. " +
				"Returns { ok: true }. The agent continues immediately.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message": map[string]any{
						"type":        "string",
						"description": "Notification message.",
					},
					"level": map[string]any{
						"type":        "string",
						"enum":        []string{"info", "success", "warning", "error"},
						"description": "Severity level (default: info).",
					},
				},
				"required": []string{"message"},
			},
		},
		{
			Name: ToolSetTitle,
			Description: "Update the activity title shown in the sidebar for this run. " +
				"Returns { ok: true }.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title": map[string]any{
						"type":        "string",
						"description": "New title to display.",
					},
				},
				"required": []string{"title"},
			},
		},
	}
}

// StdioServerConfig configures RunStdioServerWithConfig.
type StdioServerConfig struct {
	In                 io.Reader
	Out                io.Writer
	ToolCallURL        string
	AuthToken          string
	ConversationID     string
	ChatConversationID string
	HTTPClient         *http.Client
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  map[string]any  `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type framingMode int

const (
	framingNewline framingMode = iota
	framingContentLength
)

// RunStdioServer runs the minimal-memory MCP JSON-RPC 2.0 server over os.Stdin/os.Stdout
// when invoked with FIBE_LOCAL_MCP_SERVER=1.
func RunStdioServer(ctx context.Context) error {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "3000"
	}
	token := os.Getenv("FIBE_LOCAL_MCP_TOKEN")
	if token == "" {
		token = os.Getenv("AGENT_PASSWORD")
	}
	return RunStdioServerWithConfig(ctx, StdioServerConfig{
		In:                 os.Stdin,
		Out:                os.Stdout,
		ToolCallURL:        fmt.Sprintf("http://127.0.0.1:%s/api/local-tool-call", port),
		AuthToken:          token,
		ConversationID:     os.Getenv("CONVERSATION_ID"),
		ChatConversationID: os.Getenv("FIBE_CHAT_CONVERSATION_ID"),
	})
}

// RunStdioServerWithConfig runs the MCP JSON-RPC 2.0 stdio server with explicit I/O and target settings.
// Auto-detects both standard MCP newline-delimited JSON-RPC 2.0 and LSP/Content-Length framed JSON-RPC 2.0.
func RunStdioServerWithConfig(ctx context.Context, cfg StdioServerConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.ToolCallURL == "" {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			port = "3000"
		}
		cfg.ToolCallURL = fmt.Sprintf("http://127.0.0.1:%s/api/local-tool-call", port)
	}
	if cfg.HTTPClient == nil {
		// No short timeout: interactive ask_user/confirm_action calls may wait minutes.
		cfg.HTTPClient = &http.Client{}
	}

	tools := LocalToolDefinitions()
	knownTools := make(map[string]bool, len(tools))
	for _, t := range tools {
		knownTools[t.Name] = true
	}

	srv := &stdioServer{
		cfg:        cfg,
		tools:      tools,
		knownTools: knownTools,
	}

	reader := bufio.NewReader(cfg.In)
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		payload, mode, err := readNextMessage(reader)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			// Malformed framing header: respond with Parse error and keep going if possible.
			srv.writeError(json.RawMessage("null"), -32700, "Parse error", mode)
			if err == io.ErrUnexpectedEOF {
				return nil
			}
			continue
		}
		if len(payload) == 0 {
			continue
		}

		var msg jsonRPCRequest
		if err := json.Unmarshal(payload, &msg); err != nil {
			srv.writeError(json.RawMessage("null"), -32700, "Parse error", mode)
			continue
		}

		// Execute fast local protocol methods and validation synchronously to preserve
		// handshake/error ordering, and run valid tools/call HTTP forwards asynchronously so
		// ping and concurrent tool calls never stall behind a blocking ask_user/confirm_action.
		if msg.Method == "tools/call" {
			toolName, _ := msg.Params["name"].(string)
			if srv.knownTools[toolName] {
				wg.Add(1)
				go func(req jsonRPCRequest, m framingMode) {
					defer wg.Done()
					srv.handleMessage(ctx, req, m)
				}(msg, mode)
				continue
			}
		}
		srv.handleMessage(ctx, msg, mode)
	}
}

type stdioServer struct {
	cfg        StdioServerConfig
	tools      []ToolDefinition
	knownTools map[string]bool
	writeMu    sync.Mutex
}

func readNextMessage(r *bufio.Reader) ([]byte, framingMode, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil && len(line) == 0 {
			return nil, framingNewline, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err != nil {
				return nil, framingNewline, err
			}
			continue
		}

		if isHeaderLine(trimmed) {
			contentLength, hdrErr := parseHeaders(trimmed, r)
			if hdrErr != nil {
				return nil, framingContentLength, hdrErr
			}
			if contentLength <= 0 || contentLength > maxFramedMessageBytes {
				return nil, framingContentLength, fmt.Errorf("invalid Content-Length: %d", contentLength)
			}
			body := make([]byte, contentLength)
			if _, readErr := io.ReadFull(r, body); readErr != nil {
				return nil, framingContentLength, readErr
			}
			return body, framingContentLength, nil
		}

		return []byte(trimmed), framingNewline, nil
	}
}

func isHeaderLine(trimmed string) bool {
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "content-length:") || strings.HasPrefix(lower, "content-type:")
}

func parseHeaders(firstLine string, r *bufio.Reader) (int, error) {
	contentLength := -1
	apply := func(line string) error {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			return fmt.Errorf("malformed header: %q", line)
		}
		name := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := strings.TrimSpace(line[colon+1:])
		if name == "content-length" {
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 {
				return fmt.Errorf("invalid content-length: %q", val)
			}
			contentLength = n
		}
		return nil
	}

	if err := apply(firstLine); err != nil {
		return -1, err
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil && len(line) == 0 {
			return -1, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if err := apply(trimmed); err != nil {
			return -1, err
		}
		if err != nil {
			return -1, err
		}
	}

	if contentLength < 0 {
		return -1, fmt.Errorf("missing Content-Length header")
	}
	return contentLength, nil
}

func normalizeID(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

func (s *stdioServer) handleMessage(ctx context.Context, msg jsonRPCRequest, mode framingMode) {
	id := normalizeID(msg.ID)

	switch msg.Method {
	case "initialize":
		s.writeResult(id, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": false,
				},
			},
			"serverInfo": map[string]any{
				"name":    LocalMCPServerName,
				"version": mcpServerVersion,
			},
		}, mode)
		return

	case "notifications/initialized":
		// Notifications require no response.
		return

	case "ping":
		s.writeResult(id, map[string]any{}, mode)
		return

	case "tools/list":
		s.writeResult(id, map[string]any{
			"tools": s.tools,
		}, mode)
		return

	case "tools/call":
		toolName, _ := msg.Params["name"].(string)
		toolArgs, _ := msg.Params["arguments"].(map[string]any)
		if toolArgs == nil {
			toolArgs = map[string]any{}
		}

		if !s.knownTools[toolName] {
			s.writeError(id, -32601, fmt.Sprintf("Unknown tool: %s", toolName), mode)
			return
		}

		result, err := s.callLocalAPI(ctx, toolName, toolArgs)
		if err != nil {
			s.writeResult(id, map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": err.Error()},
				},
				"isError": true,
			}, mode)
			return
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			s.writeResult(id, map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": err.Error()},
				},
				"isError": true,
			}, mode)
			return
		}
		s.writeResult(id, map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": string(encoded)},
			},
			"isError": false,
		}, mode)
		return

	default:
		// If it's a JSON-RPC notification without id (other than notifications/initialized),
		// still match local-mcp.server.ts which replies -32601 unless method == notifications/initialized.
		s.writeError(id, -32601, fmt.Sprintf("Method not found: %s", msg.Method), mode)
	}
}

func (s *stdioServer) callLocalAPI(ctx context.Context, tool string, args map[string]any) (any, error) {
	convID := resolveToolConversationID(tool, args, s.cfg.ChatConversationID, s.cfg.ConversationID)
	payload := LocalToolCallRequest{
		RequestID:      uuid.NewString(),
		Tool:           tool,
		Args:           args,
		ConversationID: convID,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.ToolCallURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.AuthToken)
	}

	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Local tool call failed (HTTP %d): %s", resp.StatusCode, string(respBytes))
	}

	var toolResp LocalToolCallResponse
	if err := json.Unmarshal(respBytes, &toolResp); err != nil {
		return nil, err
	}
	if !toolResp.OK {
		if toolResp.Error != "" {
			return nil, fmt.Errorf("%s", toolResp.Error)
		}
		return nil, fmt.Errorf("Unknown error from local tool handler")
	}
	return toolResp.Result, nil
}

func resolveToolConversationID(tool string, args map[string]any, chatConvID, convID string) string {
	if (tool == ToolAttachFile || (tool == ToolAskUser && isTruthyArg(args["questions"]))) && chatConvID != "" {
		return chatConvID
	}
	if convID != "" {
		return convID
	}
	return ""
}

func isTruthyArg(v any) bool {
	switch val := v.(type) {
	case nil:
		return false
	case bool:
		return val
	case string:
		return val != ""
	case float64:
		return val != 0
	case int:
		return val != 0
	default:
		return true
	}
}

func (s *stdioServer) writeResult(id json.RawMessage, result any, mode framingMode) {
	s.writeResponse(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}, mode)
}

func (s *stdioServer) writeError(id json.RawMessage, code int, message string, mode framingMode) {
	s.writeResponse(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &jsonRPCError{Code: code, Message: message},
	}, mode)
}

func (s *stdioServer) writeResponse(resp jsonRPCResponse, mode framingMode) {
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if mode == framingContentLength {
		header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(b))
		_, _ = io.WriteString(s.cfg.Out, header)
		_, _ = s.cfg.Out.Write(b)
		return
	}
	b = append(b, '\n')
	_, _ = s.cfg.Out.Write(b)
}
