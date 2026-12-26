package types

import (
	"regexp"
	"regexp/syntax"
	"strings"
)

const DefaultAgentMode = "Exploring..."

var AgentModes = map[string]string{
	"exploring":  "Exploring...",
	"casting":    "Casting...",
	"overseeing": "Overseeing...",
	"build":      "Building...",
}

var AgentModeTriggerValues = map[string]string{
	"EXPLORING":  "Exploring...",
	"CASTING":    "Casting...",
	"OVERSEEING": "Overseeing...",
	"BUILD":      "Building...",
	"BUILDING":   "Building...",
}

var agentModeTriggerWords = []string{
	"MODE:EXPLORING",
	"MODE:CASTING",
	"MODE:OVERSEEING",
	"MODE:BUILD",
	"MODE:BUILDING",
}

var (
	modeTriggerExactRe  = regexp.MustCompile(`(?i)^\[?\s*MODE\s*:\s*([A-Z][A-Z0-9_-]*)\s*\]?$`)
	modeTriggerSepRe    = regexp.MustCompile(`[\s_-]+`)
	modeTriggerInlineRe = regexp.MustCompile(`(?i)\[?\bMODE\s*:\s*(EXPLORING|CASTING|OVERSEEING|BUILDING|BUILD)\b\]?`)
	whitespaceRe        = regexp.MustCompile(`\s`)
	leadingMarkerRe     = regexp.MustCompile(`(?i)^\s*(?:\*\*|__)?\[\s*MODE\s*(?::\s*(?:DIALOG(?:UE)?|SIDE[ _-]?EFFECTS?|GREENFIELD(?:ING)?|BROWNFIELD(?:ING)?|OVERSEER|OVERSEEING|EXPLORING|CASTING|BUILDING|BUILD)\s*\]|\]\s*(?:DIALOG(?:UE)?|SIDE[ _-]?EFFECTS?|GREENFIELD(?:ING)?|BROWNFIELD(?:ING)?|OVERSEER|OVERSEEING|EXPLORING|CASTING|BUILDING|BUILD)(?:\.\.\.|…)?\s*\[\s*/\s*MODE\s*\])(?:\*\*|__)?[ \t]*(?:\r?\n)*`)
)

// ResolveAgentModeTrigger resolves a "[MODE:CASTING]" or "MODE:BUILD" trigger string, or "" if invalid.
func ResolveAgentModeTrigger(raw string) string {
	trimmed := strings.TrimSpace(raw)
	m := modeTriggerExactRe.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return ""
	}
	key := strings.ToUpper(modeTriggerSepRe.ReplaceAllString(m[1], ""))
	return AgentModeTriggerValues[key]
}

// ResolveAgentMode resolves a mode key, display label, or MODE:* trigger into its canonical display label, or "".
func ResolveAgentMode(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trig := ResolveAgentModeTrigger(trimmed); trig != "" {
		return trig
	}
	lower := strings.ToLower(trimmed)
	if val, ok := AgentModes[lower]; ok {
		return val
	}
	for _, val := range AgentModes {
		if strings.ToLower(val) == lower {
			return val
		}
	}
	return ""
}

// StripAgentModeTriggers removes inline [MODE:...] triggers and invokes onMode for each match.
func StripAgentModeTriggers(text string, onMode func(string)) string {
	return modeTriggerInlineRe.ReplaceAllStringFunc(text, func(match string) string {
		if resolved := ResolveAgentMode(match); resolved != "" && onMode != nil {
			onMode(resolved)
		}
		return ""
	})
}

// ModeTriggerStream buffers partial trailing MODE:* prefixes across streaming chunks.
type ModeTriggerStream struct {
	pending      string
	previousWord bool
	onMode       func(string)
}

func NewModeTriggerStream(onMode func(string)) *ModeTriggerStream {
	return &ModeTriggerStream{onMode: onMode}
}

func (s *ModeTriggerStream) Push(chunk string) string {
	if chunk == "" {
		return ""
	}
	combined := s.pending + chunk
	cut := len(combined)
	// No marker contains a second M or an opening bracket. Retain the
	// last possible prefix, including a complete bare word until we know
	// its boundary. BUILD may still grow into BUILDING or BUILDER.
	start := strings.LastIndexAny(combined, "[mM")
	if start >= 0 && len(combined)-start <= 256 {
		if combined[start] == '[' {
			if start == len(combined)-1 {
				cut = start
			}
		} else if (start == 0 && !s.previousWord) || (start > 0 && !syntax.IsWordChar(rune(combined[start-1]))) {
			candidate := strings.ToUpper(whitespaceRe.ReplaceAllString(combined[start:], ""))
			for _, word := range agentModeTriggerWords {
				if strings.HasPrefix(word, candidate) {
					cut = start
					if start > 0 && combined[start-1] == '[' {
						cut--
					}
					break
				}
			}
		}
	}
	s.pending = strings.Clone(combined[cut:])
	return s.consume(combined[:cut])
}

func (s *ModeTriggerStream) consume(text string) string {
	if text == "" {
		return ""
	}
	previousWord := s.previousWord
	s.previousWord = syntax.IsWordChar(rune(text[len(text)-1]))
	if previousWord && (text[0] == 'M' || text[0] == 'm') {
		// Preserve the regular expression's left word boundary across calls.
		return StripAgentModeTriggers("x"+text, s.onMode)[1:]
	}
	return StripAgentModeTriggers(text, s.onMode)
}

func (s *ModeTriggerStream) Flush() string {
	rest := s.consume(s.pending)
	s.pending = ""
	s.previousWord = false
	return rest
}

// StripLeadingModeMarkers repeatedly strips leading [MODE:...] or [MODE]...[/MODE] blocks.
func StripLeadingModeMarkers(text string) string {
	cur := text
	for {
		loc := leadingMarkerRe.FindStringIndex(cur)
		if loc == nil || loc[0] != 0 || loc[1] == 0 {
			return cur
		}
		cur = cur[loc[1]:]
	}
}

// WithoutAnnouncedMode strips leading mode markers from generative-chat structured output objects
// ({version: number, text: string, a2uiMessages: [...]}) if non-empty after stripping.
func WithoutAnnouncedMode(output any) any {
	m, ok := output.(map[string]any)
	if !ok || m == nil {
		return output
	}
	switch m["version"].(type) {
	case float64, int, int64:
	default:
		return output
	}
	textVal, ok := m["text"].(string)
	if !ok {
		return output
	}
	if _, ok := m["a2uiMessages"].([]any); !ok {
		return output
	}
	stripped := StripLeadingModeMarkers(textVal)
	if strings.TrimSpace(stripped) == "" || stripped == textVal {
		return output
	}
	cloned := make(map[string]any, len(m))
	for k, v := range m {
		cloned[k] = v
	}
	cloned["text"] = stripped
	return cloned
}
