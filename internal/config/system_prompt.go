package config

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
)

//go:embed assets/SYSTEM_PROMPT.md
var defaultSystemPrompt string

// DefaultSystemPrompt returns the embedded built-in SYSTEM_PROMPT.md content.
func DefaultSystemPrompt() string {
	return defaultSystemPrompt
}

// marshalJSON encodes v as compact JSON without HTML escaping (<, >, &),
// matching JavaScript's JSON.stringify behavior.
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

// marshalJSONIndent encodes v as 2-space indented JSON without HTML escaping,
// matching JavaScript's JSON.stringify(v, null, 2).
func marshalJSONIndent(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// decodeJSONAny decodes JSON preserving numeric precision as json.Number.
func decodeJSONAny(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	// Ensure no trailing non-whitespace garbage.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}
