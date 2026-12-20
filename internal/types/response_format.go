package types

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// StructuredOutput error codes matching docs/API.md.
const (
	ErrCodeInvalidResponseFormat       = "INVALID_RESPONSE_FORMAT"
	ErrCodeStructuredOutputUnsupported = "STRUCTURED_OUTPUT_UNSUPPORTED"
	ErrCodeStructuredOutputInvalid     = "STRUCTURED_OUTPUT_INVALID"
	ErrCodeStructuredOutputFailed      = "STRUCTURED_OUTPUT_FAILED"
	ErrCodeStructuredOutputInterrupted = "STRUCTURED_OUTPUT_INTERRUPTED"
)

// StructuredOutputError carries an admission or runtime structured-output error code and message.
type StructuredOutputError struct {
	Code    string
	Message string
}

func (e *StructuredOutputError) Error() string {
	return e.Message
}

// ResponseFormat represents the wire { type: "json_schema", schema: {...} } request field.
type ResponseFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
	Raw    json.RawMessage `json:"-"`
}

// CompiledResponseFormat holds a validated schema and its strict Draft-07 validator.
type CompiledResponseFormat struct {
	Format   ResponseFormat
	compiled *jsonschema.Schema
}

// Allowed JSON Schema Draft-07 keywords (matching Ajv v8 strict Draft-07 mode).
var allowedDraft07Keywords = map[string]bool{
	"$id": true, "$schema": true, "$ref": true, "$comment": true,
	"title": true, "description": true, "default": true, "readOnly": true, "writeOnly": true,
	"examples": true, "multipleOf": true, "maximum": true, "exclusiveMaximum": true,
	"minimum": true, "exclusiveMinimum": true, "maxLength": true, "minLength": true,
	"pattern": true, "additionalItems": true, "items": true, "maxItems": true,
	"minItems": true, "uniqueItems": true, "contains": true, "maxProperties": true,
	"minProperties": true, "required": true, "additionalProperties": true,
	"definitions": true, "$defs": true, "properties": true, "patternProperties": true,
	"dependencies": true, "propertyNames": true, "const": true, "enum": true,
	"type": true, "format": true, "contentMediaType": true, "contentEncoding": true,
	"if": true, "then": true, "else": true, "allOf": true, "anyOf": true, "oneOf": true, "not": true,
}

// Allowed ajv-formats format names.
var allowedAjvFormats = map[string]bool{
	"date": true, "time": true, "date-time": true, "duration": true,
	"uri": true, "uri-reference": true, "uri-template": true, "url": true,
	"email": true, "hostname": true, "ipv4": true, "ipv6": true,
	"regex": true, "uuid": true, "json-pointer": true, "relative-json-pointer": true,
	"byte": true, "int32": true, "int64": true, "float": true, "double": true, "password": true, "binary": true,
	"iso-time": true, "iso-date-time": true,
}

func checkSchemaDepthAndRefs(v any, depth int) error {
	if depth > 32 {
		return &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: "schema exceeds maximum nesting depth of 32",
		}
	}
	switch node := v.(type) {
	case map[string]any:
		for k, child := range node {
			if k == "$ref" {
				if refStr, ok := child.(string); ok && !strings.HasPrefix(refStr, "#") {
					return &StructuredOutputError{
						Code:    ErrCodeInvalidResponseFormat,
						Message: "only local schema references are supported",
					}
				}
			}
			if err := checkSchemaDepthAndRefs(child, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range node {
			if err := checkSchemaDepthAndRefs(child, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkStrictSchemaKeywords enforces Ajv strict mode (unknown keywords and unknown formats rejected)
// on schema objects (while skipping free-form map children like "properties", "definitions", "$defs", "patternProperties", "dependencies" keys, "const", "enum", "default", "examples").
func checkStrictSchemaNode(v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for k, child := range m {
		if !allowedDraft07Keywords[k] {
			return &StructuredOutputError{
				Code:    ErrCodeInvalidResponseFormat,
				Message: fmt.Sprintf("strict mode: unknown keyword: %q", k),
			}
		}
		switch k {
		case "format":
			fmtStr, ok := child.(string)
			if !ok || !allowedAjvFormats[fmtStr] {
				return &StructuredOutputError{
					Code:    ErrCodeInvalidResponseFormat,
					Message: fmt.Sprintf("unknown format %q", child),
				}
			}
		case "properties", "patternProperties", "definitions", "$defs":
			if subMap, ok := child.(map[string]any); ok {
				for _, propSchema := range subMap {
					if _, isBool := propSchema.(bool); !isBool {
						if _, isObj := propSchema.(map[string]any); !isObj {
							return &StructuredOutputError{
								Code:    ErrCodeInvalidResponseFormat,
								Message: fmt.Sprintf("%s values must be valid JSON Schemas", k),
							}
						}
					}
					if err := checkStrictSchemaNode(propSchema); err != nil {
						return err
					}
				}
			} else {
				return &StructuredOutputError{
					Code:    ErrCodeInvalidResponseFormat,
					Message: fmt.Sprintf("%s must be an object", k),
				}
			}
		case "dependencies":
			if depMap, ok := child.(map[string]any); ok {
				for _, depVal := range depMap {
					if _, isMap := depVal.(map[string]any); isMap {
						if err := checkStrictSchemaNode(depVal); err != nil {
							return err
						}
					}
				}
			}
		case "items":
			switch it := child.(type) {
			case map[string]any:
				if err := checkStrictSchemaNode(it); err != nil {
					return err
				}
			case []any:
				for _, elem := range it {
					if err := checkStrictSchemaNode(elem); err != nil {
						return err
					}
				}
			case bool:
			default:
				return &StructuredOutputError{
					Code:    ErrCodeInvalidResponseFormat,
					Message: "items must be a schema or array of schemas",
				}
			}
		case "additionalProperties", "additionalItems", "contains", "propertyNames", "if", "then", "else", "not":
			switch sub := child.(type) {
			case map[string]any:
				if err := checkStrictSchemaNode(sub); err != nil {
					return err
				}
			case bool:
			default:
				return &StructuredOutputError{
					Code:    ErrCodeInvalidResponseFormat,
					Message: fmt.Sprintf("%s must be a boolean or object schema", k),
				}
			}
		case "allOf", "anyOf", "oneOf":
			arr, ok := child.([]any)
			if !ok || len(arr) == 0 {
				return &StructuredOutputError{
					Code:    ErrCodeInvalidResponseFormat,
					Message: fmt.Sprintf("%s must be a non-empty array of schemas", k),
				}
			}
			for _, elem := range arr {
				if err := checkStrictSchemaNode(elem); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CompileResponseFormat validates and compiles a raw responseFormat value (or returns nil, nil if value is nil/empty).
func CompileResponseFormat(raw json.RawMessage) (*CompiledResponseFormat, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}

	var top any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: "responseFormat must be an object",
		}
	}
	obj, ok := top.(map[string]any)
	if !ok {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: "responseFormat must be an object",
		}
	}
	typeVal, hasType := obj["type"].(string)
	schemaRaw, hasSchema := obj["schema"]
	if !hasType || typeVal != "json_schema" || !hasSchema || len(obj) != 2 {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: "responseFormat must contain type: json_schema and schema",
		}
	}

	schemaObj, ok := schemaRaw.(map[string]any)
	if !ok || schemaObj["type"] != "object" {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: "schema must be a JSON Schema with type: object",
		}
	}

	schemaBytes, err := json.Marshal(schemaObj)
	if err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: err.Error(),
		}
	}
	if len(schemaBytes) > 65_536 {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: "schema exceeds 64 KiB",
		}
	}

	if err := checkSchemaDepthAndRefs(schemaObj, 0); err != nil {
		return nil, err
	}
	if err := checkStrictSchemaNode(schemaObj); err != nil {
		return nil, err
	}

	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft7)
	compiler.AssertFormat()

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaBytes))
	if err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: err.Error(),
		}
	}
	const schemaURI = "https://fibe.local/response-format.schema.json"
	if err := compiler.AddResource(schemaURI, doc); err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: err.Error(),
		}
	}
	compiled, err := compiler.Compile(schemaURI)
	if err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeInvalidResponseFormat,
			Message: err.Error(),
		}
	}

	// Re-decode schema without json.Number for clean map[string]any usage by strategies
	var cleanSchema map[string]any
	_ = json.Unmarshal(schemaBytes, &cleanSchema)

	return &CompiledResponseFormat{
		Format: ResponseFormat{
			Type:   "json_schema",
			Schema: cleanSchema,
			Raw:    append(json.RawMessage(nil), trimmed...),
		},
		compiled: compiled,
	}, nil
}

// AssertStructuredOutputSupport returns STRUCTURED_OUTPUT_UNSUPPORTED if format != nil and supported is false.
func AssertStructuredOutputSupport(supported bool, format *CompiledResponseFormat) error {
	if format != nil && !supported {
		return &StructuredOutputError{
			Code:    ErrCodeStructuredOutputUnsupported,
			Message: "The active provider or transport does not support responseFormat. Use Claude SDK, Codex app-server, or OpenCode server.",
		}
	}
	return nil
}

// ParseStructuredOutput strictly parses JSON text without stripping markdown fences.
func ParseStructuredOutput(text string) (any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return valid final JSON.",
		}
	}
	val, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return valid final JSON.",
		}
	}
	// Also normalize numbers to standard Go any (float64/map/slice) for JSON re-serialization
	var standard any
	if err := json.Unmarshal([]byte(text), &standard); err != nil {
		return nil, &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return valid final JSON.",
		}
	}
	_ = val
	return standard, nil
}

// Validate checks a parsed value against the compiled JSON Schema without type coercion.
func (c *CompiledResponseFormat) Validate(value any) error {
	if c == nil {
		return nil
	}
	if value == nil {
		return &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return a final JSON object matching the requested schema.",
		}
	}
	// Re-marshal and unmarshal via jsonschema.UnmarshalJSON so numeric precision matches Draft-07 validation
	raw, err := json.Marshal(value)
	if err != nil {
		return &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return a final JSON object matching the requested schema.",
		}
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return a final JSON object matching the requested schema.",
		}
	}
	if err := c.compiled.Validate(doc); err != nil {
		return &StructuredOutputError{
			Code:    ErrCodeStructuredOutputInvalid,
			Message: "The provider did not return a final JSON object matching the requested schema.",
		}
	}
	return nil
}
