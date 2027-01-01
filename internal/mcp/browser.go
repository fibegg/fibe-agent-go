package mcp

// BrowserTools is advertised only by an authenticated, managed Agent.
func BrowserTools() []ToolDefinition {
	text := func(help string) map[string]any { return map[string]any{"type": "string", "description": help} }
	schema := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	return []ToolDefinition{
		{Name: "browser_status", Description: "Check the shared Agent browser without starting it.", InputSchema: schema(map[string]any{})},
		{Name: "browser_open", Description: "Start or reattach to this Agent's shared browser for the user's task. Preserve the active tab when no URL is given.", InputSchema: schema(map[string]any{"url": text("HTTP(S) destination without credentials.")})},
		{Name: "browser_action", Description: "Use Playwright on the Agent browser. For click pass arguments as a JSON string with target equal to the latest snapshot reference, for example {\"target\":\"e4\"}.", InputSchema: schema(map[string]any{
			"action":    map[string]any{"type": "string", "enum": []string{"snapshot", "click", "type", "press_key", "select_option", "tabs", "hover", "navigate_back", "wait_for", "fill_form", "take_screenshot"}},
			"arguments": text("Playwright MCP arguments encoded as a JSON object string. Omit for a snapshot."),
		}, "action")},
		{Name: "browser_request_takeover", Description: "Pause all browser actions and invite the user to take control. Wait for explicit return. Never ask for passwords in chat.", InputSchema: schema(map[string]any{"reason": text("A short instruction for the user without sensitive details.")}, "reason")},
		{Name: "browser_release", Description: "Finish the browser task and release control without erasing the profile.", InputSchema: schema(map[string]any{})},
	}
}
