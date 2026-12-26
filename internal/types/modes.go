package types

import (
	"encoding/json"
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

// StripAgentModeTriggers removes inline mode announcements outside Markdown code.
func StripAgentModeTriggers(text string, onMode func(string)) string {
	return NewModeTriggerStream(onMode).consume(text)
}

// ReplyModeStream normalizes leading announcements before publishing
// the first reply bytes. Once ordinary text starts, only inline triggers
// need buffering. The visible stream is also the text kept in history.
type ReplyModeStream struct {
	inline    *ModeTriggerStream
	prefix    string
	announced int
	started   bool
}

func NewReplyModeStream(onMode func(string)) *ReplyModeStream {
	return &ReplyModeStream{inline: NewModeTriggerStream(onMode)}
}

func (s *ReplyModeStream) Push(chunk string) string {
	if s.started {
		return s.inline.Push(chunk)
	}
	// Resolve an unterminated prefix at the same byte boundary regardless
	// of provider callback sizes. Never buffer the whole reply.
	const maxPrefixBytes = 4096
	if remaining := maxPrefixBytes - len(s.prefix); len(chunk) >= remaining {
		s.prefix += chunk[:remaining]
		return s.begin(true) + s.inline.Push(chunk[remaining:])
	}
	s.prefix += chunk
	return s.begin(false)
}

func (s *ReplyModeStream) Flush() string {
	var first string
	if !s.started {
		first = s.begin(true)
	}
	return first + s.inline.Flush()
}

func (s *ReplyModeStream) begin(final bool) string {
	body := StripLeadingModeMarkers(s.prefix)
	consumed := len(s.prefix) - len(body)
	if consumed > s.announced {
		// Publish a mode as soon as its marker closes, even if the body
		// starts in a later callback. Never re-announce a buffered marker.
		StripAgentModeTriggers(s.prefix[s.announced:consumed], s.inline.onMode)
		s.announced = consumed
	}
	if !final && possibleModePrefix(body) {
		return ""
	}
	s.started = true
	s.prefix = ""
	return s.inline.Push(body)
}

func possibleModePrefix(raw string) bool {
	text := strings.TrimLeft(raw, " \t\n\r\f")
	if text == "" || text == "*" || text == "_" {
		return true
	}
	if strings.HasPrefix(text, "**") || strings.HasPrefix(text, "__") {
		text = text[2:]
	}
	if text == "" {
		return true
	}
	if text[0] != '[' {
		return false
	}
	mode := strings.TrimLeft(text[1:], " \t\n\r\f")
	if len(mode) < 4 {
		return strings.EqualFold(mode, "MODE"[:len(mode)])
	}
	if !strings.EqualFold(mode[:4], "MODE") {
		return false
	}
	rest := strings.TrimLeft(mode[4:], " \t\n\r\f")
	// [MODE:...] and [MODE]...[/MODE] each need one last closing bracket.
	return rest == "" || ((rest[0] == ':' || rest[0] == ']') && !strings.Contains(rest[1:], "]"))
}

// ModeTriggerStream buffers partial trailing MODE:* prefixes across streaming chunks.
type ModeTriggerStream struct {
	code         modeCode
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
	var out strings.Builder
	scanned, written := 0, 0
	for _, span := range modeTriggerInlineRe.FindAllStringIndex(text, -1) {
		start, end := span[0], span[1]
		// The first character settles any pending Markdown delimiter.
		s.code.advance(text[scanned : start+1])
		scanned = start + 1
		if s.code.literal() || (previousWord && start == 0 && text[0] != '[') {
			continue
		}
		out.WriteString(text[written:start])
		written = end
		if s.onMode != nil {
			if mode := ResolveAgentMode(text[start:end]); mode != "" {
				s.onMode(mode)
			}
		}
	}
	s.code.advance(text[scanned:])
	if written == 0 {
		return text
	}
	out.WriteString(text[written:])
	return out.String()
}

func (s *ModeTriggerStream) Flush() string {
	rest := s.consume(s.pending)
	s.pending = ""
	s.previousWord = false
	s.code = modeCode{}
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
		// A marker in an indented code sample is part of the reply.
		var code modeCode
		code.advance(cur[:strings.IndexByte(cur, '[')+1])
		if code.literal() {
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
	case float64, int, int64, json.Number:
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
