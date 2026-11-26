package mcpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"api-inspector/backend/internal/db"
)

const (
	bodyChunkBytes    = 8 << 10
	jsonAnalysisBytes = 8 << 20
)

type captureInput struct {
	ID   string         `json:"id" jsonschema:"Capture ID from list_logs."`
	Side db.CaptureSide `json:"side" jsonschema:"request or response."`
}

func (input captureInput) validate() (captureInput, error) {
	input.ID = strings.TrimSpace(input.ID)
	if input.ID == "" {
		return input, errors.New("capture ID is required")
	}
	if input.Side != db.RequestSide && input.Side != db.ResponseSide {
		return input, errors.New("side must be request or response")
	}
	return input, nil
}

type logBodyInput struct {
	captureInput
	Cursor string `json:"cursor,omitempty"`
}

type logBodyResult struct {
	captureInput
	ContentType string `json:"contentType"`
	HTTPStatus  *int   `json:"httpStatus,omitempty"`
	NextCursor  string `json:"nextCursor,omitempty"`
	bodyPage
}

type bodyPage struct {
	OriginalBytes    int     `json:"originalBytes"`
	StoredBytes      int     `json:"storedBytes"`
	CaptureStatus    string  `json:"captureStatus"`
	HasStoredText    bool    `json:"hasStoredText"`
	Text             *string `json:"text,omitempty"`
	OmittedTailBytes int     `json:"omittedTailBytes,omitempty"`
	Reason           string  `json:"reason,omitempty"`
}

var errInvalidBodyCursor = errors.New("invalid body cursor for this capture and side")

type bodyCursor struct {
	captureInput
	Offset int `json:"offset"`
}

func (tools debuggingTools) getLogBody(ctx context.Context, _ *mcp.CallToolRequest, input logBodyInput) (*mcp.CallToolResult, logBodyResult, error) {
	capture, err := input.captureInput.validate()
	if err != nil {
		return nil, logBodyResult{}, err
	}
	var offset int
	if input.Cursor != "" {
		var cursor bodyCursor
		if len(input.Cursor) > 2048 {
			return nil, logBodyResult{}, errors.New("invalid body cursor")
		}
		decoded, err := base64.RawURLEncoding.DecodeString(input.Cursor)
		if err != nil || json.Unmarshal(decoded, &cursor) != nil || cursor.captureInput != capture ||
			cursor.Offset <= 0 || cursor.Offset == math.MaxInt {
			return nil, logBodyResult{}, errInvalidBodyCursor
		}
		offset = cursor.Offset
	}

	body, page, next, err := tools.readBodyPage(ctx, capture, offset)
	if err != nil {
		return nil, logBodyResult{}, err
	}
	result := logBodyResult{captureInput: capture, ContentType: body.ContentType, bodyPage: page}
	if capture.Side == db.ResponseSide && body.Status != 0 {
		result.HTTPStatus = &body.Status
	}
	if next > 0 {
		token, err := json.Marshal(bodyCursor{captureInput: capture, Offset: next})
		if err != nil {
			return nil, logBodyResult{}, err
		}
		result.NextCursor = base64.RawURLEncoding.EncodeToString(token)
	}
	return nil, result, nil
}

func (tools debuggingTools) readBodyPage(ctx context.Context, capture captureInput, offset int) (db.CapturedBody, bodyPage, int, error) {
	body, err := tools.store.ReadCaptureBody(ctx, capture.ID, capture.Side, offset, bodyChunkBytes+utf8.UTFMax)
	if err != nil {
		return db.CapturedBody{}, bodyPage{}, 0, tools.readError(err)
	}
	result := bodyMetadata(capture.Side, body)
	if offset > 0 && (offset >= body.StoredBytes || len(body.Text) == 0 || !utf8.RuneStart(body.Text[0]) ||
		(result.CaptureStatus != "complete" && result.CaptureStatus != "truncated")) {
		return db.CapturedBody{}, bodyPage{}, 0, errInvalidBodyCursor
	}
	if result.CaptureStatus == "binary" || result.CaptureStatus == "unavailable" {
		return body, result, 0, nil
	}

	// Look ahead so a chunk always ends before, or after, an entire character.
	end := min(len(body.Text), bodyChunkBytes)
	for end > 0 && end < len(body.Text) && !utf8.RuneStart(body.Text[end]) {
		end--
	}
	if end == 0 && len(body.Text) != 0 {
		result.CaptureStatus, result.Reason = "unavailable", "invalid_utf8"
		return body, result, 0, nil
	}
	page := body.Text[:end]
	if !utf8.Valid(page) {
		if body.Truncated && offset+end == body.StoredBytes {
			page = trimPartialRune(page)
		}
		if !utf8.Valid(page) {
			result.CaptureStatus, result.Reason = "unavailable", "invalid_utf8"
			return body, result, 0, nil
		}
		result.OmittedTailBytes = end - len(page)
	}
	text := string(page)
	result.Text = &text
	if offset+end < body.StoredBytes {
		return body, result, offset + end, nil
	}
	return body, result, 0, nil
}

func bodyMetadata(side db.CaptureSide, body db.CapturedBody) bodyPage {
	return bodyPage{
		OriginalBytes: body.OriginalBytes, StoredBytes: body.StoredBytes,
		CaptureStatus: captureStatus(side, body), HasStoredText: body.StoredBytes > 0,
	}
}

func trimPartialRune(text []byte) []byte {
	start := len(text) - 1
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	if !utf8.FullRune(text[start:]) {
		return text[:start]
	}
	return text
}

func captureStatus(side db.CaptureSide, body db.CapturedBody) string {
	switch {
	case side == db.ResponseSide && body.Status == 0:
		return "unavailable"
	case body.Binary:
		return "binary"
	case body.Truncated:
		return "truncated"
	case body.StoredBytes > 0:
		return "complete"
	case body.OriginalBytes == 0:
		return "empty"
	default:
		return "unavailable"
	}
}

type logHeadersInput struct {
	captureInput
	Names []string `json:"names,omitempty" jsonschema:"Optional header names matched case-insensitively."`
}

type logHeadersResult struct {
	captureInput
	Headers map[string][]string `json:"headers"`
}

func (tools debuggingTools) getLogHeaders(ctx context.Context, _ *mcp.CallToolRequest, input logHeadersInput) (*mcp.CallToolResult, logHeadersResult, error) {
	capture, err := input.captureInput.validate()
	if err != nil {
		return nil, logHeadersResult{}, err
	}
	headers, err := tools.store.CapturedHeaders(ctx, capture.ID, capture.Side)
	if err != nil {
		return nil, logHeadersResult{}, tools.readError(err)
	}
	if len(input.Names) != 0 {
		names := make(map[string]bool, len(input.Names))
		for _, name := range input.Names {
			names[strings.ToLower(strings.TrimSpace(name))] = true
		}
		for name := range headers {
			if !names[strings.ToLower(name)] {
				delete(headers, name)
			}
		}
	}
	return nil, logHeadersResult{captureInput: capture, Headers: headers}, nil
}

type logJSONValueInput struct {
	captureInput
	Pointer string `json:"pointer" jsonschema:"RFC 6901 JSON Pointer. An empty string selects the root."`
}

type logJSONValueResult struct {
	captureInput
	Pointer string `json:"pointer"`
	Outcome string `json:"outcome"`
	Value   *any   `json:"value,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (tools debuggingTools) getLogJSONValue(ctx context.Context, _ *mcp.CallToolRequest, input logJSONValueInput) (*mcp.CallToolResult, logJSONValueResult, error) {
	capture, err := input.captureInput.validate()
	if err != nil {
		return nil, logJSONValueResult{}, err
	}
	tokens, err := parseJSONPointer(input.Pointer)
	if err != nil {
		return nil, logJSONValueResult{}, err
	}
	_, value, state, err := tools.readJSONBody(ctx, capture)
	if err != nil {
		return nil, logJSONValueResult{}, err
	}
	result := logJSONValueResult{captureInput: capture, Pointer: input.Pointer, Outcome: state}
	if state != "complete" {
		if state != "invalid_json" && state != "analysis_limit" {
			result.Outcome, result.Reason = "capture_incomplete", state
		}
		return nil, result, nil
	}
	value, found := lookupJSONValue(value, tokens)
	if !found {
		result.Outcome = "missing"
		return nil, result, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, logJSONValueResult{}, err
	}
	if len(encoded) > bodyChunkBytes {
		result.Outcome, result.Reason = "value_too_large", "Use get_log_body for chunked retrieval."
		return nil, result, nil
	}
	result.Outcome, result.Value = "found", &value
	return nil, result, nil
}

func (tools debuggingTools) readJSONBody(ctx context.Context, input captureInput) (db.CapturedBody, any, string, error) {
	body, err := tools.store.ReadCaptureBody(ctx, input.ID, input.Side, 0, jsonAnalysisBytes)
	if err != nil {
		return db.CapturedBody{}, nil, "", tools.readError(err)
	}
	if status := captureStatus(input.Side, body); status != "complete" {
		return body, nil, status, nil
	}
	if body.StoredBytes > jsonAnalysisBytes {
		return body, nil, "analysis_limit", nil
	}
	if !utf8.Valid(body.Text) || !json.Valid(body.Text) {
		return body, nil, "invalid_json", nil
	}
	decoder := json.NewDecoder(bytes.NewReader(body.Text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return body, nil, "invalid_json", nil
	}
	return body, value, "complete", nil
}

func parseJSONPointer(pointer string) ([]string, error) {
	if pointer == "" {
		return nil, nil
	}
	if pointer[0] != '/' {
		return nil, errors.New("JSON Pointer must start with / or be empty for the root")
	}
	tokens := strings.Split(pointer[1:], "/")
	for i, token := range tokens {
		var unescaped strings.Builder
		for j := 0; j < len(token); j++ {
			if token[j] != '~' {
				unescaped.WriteByte(token[j])
				continue
			}
			j++
			if j == len(token) || (token[j] != '0' && token[j] != '1') {
				return nil, errors.New("invalid JSON Pointer escape")
			}
			if token[j] == '0' {
				unescaped.WriteByte('~')
			} else {
				unescaped.WriteByte('/')
			}
		}
		tokens[i] = unescaped.String()
	}
	return tokens, nil
}

func lookupJSONValue(value any, tokens []string) (any, bool) {
	for _, token := range tokens {
		switch current := value.(type) {
		case map[string]any:
			var found bool
			value, found = current[token]
			if !found {
				return nil, false
			}
		case []any:
			if token == "" || token[0] < '0' || token[0] > '9' || (len(token) > 1 && token[0] == '0') {
				return nil, false
			}
			index, err := strconv.Atoi(token)
			if err != nil || index >= len(current) {
				return nil, false
			}
			value = current[index]
		default:
			return nil, false
		}
	}
	return value, true
}

var escapeJSONPointer = strings.NewReplacer("~", "~0", "/", "~1")
