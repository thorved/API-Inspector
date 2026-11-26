package mcpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/realtime"
)

type debuggingTools struct {
	store  *db.Store
	hub    *realtime.Hub
	logger *zap.Logger
}

func registerDebuggingTools(server *mcp.Server, readOnly *mcp.ToolAnnotations, tools debuggingTools) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_log_body", Description: "Read the selected captured payload when the user asks to see it or the debugging task needs exact text. Follow nextCursor for more text.", Annotations: readOnly,
	}, tools.getLogBody)
	valueSchema, err := jsonschema.For[logJSONValueResult](nil)
	if err != nil {
		panic(err)
	}
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_log_json_value", Description: "Read one exact value at a JSON Pointer when needed for debugging a captured request or response.", Annotations: readOnly,
		OutputSchema: valueSchema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, input logJSONValueInput) (*mcp.CallToolResult, any, error) {
		_, result, err := tools.getLogJSONValue(ctx, req, input)
		if err != nil {
			return nil, nil, err
		}
		// SDK v1.8.0's typed output path can round numbers while applying
		// defaults. Keep the typed result's original JSON on the wire.
		raw, err := json.Marshal(result)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{
			StructuredContent: json.RawMessage(raw),
			Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_log_headers", Description: "Read captured headers from one side. Select relevant names when possible. Stored values may include credentials.", Annotations: readOnly,
	}, tools.getLogHeaders)
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_log_query_params", Description: "Use when the user explicitly asks for captured query parameter values. Names are case-sensitive and values may contain tokens. Use get_log_exchange to see the full URL.", Annotations: readOnly,
	}, tools.getLogQueryParams)
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_log_exchange", Description: "Use when the user explicitly asks to see the full captured HTTP exchange. Includes stored headers and query values. Follow nextCursor for remaining body text, appending each chunk to its own side. Use get_log for metadata or get_log_body for a single payload.", Annotations: readOnly,
	}, tools.getLogExchange)
	mcp.AddTool(server, &mcp.Tool{
		Name: "compare_logs", Description: "Compare status, duration, query names, and JSON field paths of two captures. The first ID is the baseline.", Annotations: readOnly,
	}, tools.compareLogs)
	mcp.AddTool(server, &mcp.Tool{
		Name: "wait_for_capture", Description: "Find the first matching capture saved after a baseline capture or wait for a new one. Use afterId to catch a retry that already finished.", Annotations: readOnly,
	}, tools.waitForCapture)
	mcp.AddTool(server, &mcp.Tool{
		Name: "analyze_traffic", Description: "Summarize requests, errors, and latency per method and path in one or two RFC 3339 time windows.", Annotations: readOnly,
	}, tools.analyzeTraffic)
	mcp.AddTool(server, &mcp.Tool{
		Name: "validate_log_contract", Description: "Validate a captured JSON body against an operation in an inline OpenAPI 3.0 or 3.1 contract.", Annotations: readOnly,
	}, tools.validateLogContract)
}

func (tools debuggingTools) readError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("capture not found")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	tools.logger.Error("MCP could not read capture history", zap.Error(err))
	return errors.New("failed to read capture history")
}

func captureFilters(project, method, status, path string) (db.TrafficLogMetadataFilters, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "" && status != "success" && status != "error" {
		code, err := strconv.Atoi(status)
		if err != nil || (status != "0" && (len(status) != 3 || code < 100 || code > 999)) {
			return db.TrafficLogMetadataFilters{}, errors.New("status must be a three-digit HTTP code, 0 for no response, success, or error")
		}
	}
	return db.TrafficLogMetadataFilters{
		ProjectSlug: strings.TrimSpace(project), Method: strings.TrimSpace(method),
		Status: status, PathContains: strings.TrimSpace(path),
	}, nil
}

var rfc3339Timestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}[Tt][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?([Zz]|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func parseTimeWindow(from, to *string) (db.TrafficTimeWindow, error) {
	var window db.TrafficTimeWindow
	for _, bound := range []struct {
		name string
		raw  *string
		dest **time.Time
	}{{"from", from, &window.From}, {"to", to, &window.To}} {
		if bound.raw == nil {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, strings.ToUpper(*bound.raw))
		if err != nil || !rfc3339Timestamp.MatchString(*bound.raw) || parsed.UTC().Year() < 0 || parsed.UTC().Year() > 9999 {
			return db.TrafficTimeWindow{}, fmt.Errorf("%s must be an RFC 3339 timestamp with at most nine fractional digits", bound.name)
		}
		*bound.dest = &parsed
	}
	if window.From != nil && window.To != nil && window.From.After(*window.To) {
		return db.TrafficTimeWindow{}, errors.New("from must be on or before to")
	}
	return window, nil
}

type timeWindowInput struct {
	From string `json:"from" jsonschema:"Inclusive RFC 3339 timestamp."`
	To   string `json:"to" jsonschema:"Exclusive RFC 3339 timestamp."`
}

type analyzeTrafficInput struct {
	Window        timeWindowInput  `json:"window"`
	CompareWindow *timeWindowInput `json:"compareWindow,omitempty"`
	ProjectSlug   string           `json:"projectSlug,omitempty"`
}

func (tools debuggingTools) analyzeTraffic(ctx context.Context, _ *mcp.CallToolRequest, input analyzeTrafficInput) (*mcp.CallToolResult, db.TrafficAnalysis, error) {
	primary, err := parseTimeWindow(&input.Window.From, &input.Window.To)
	if err != nil {
		return nil, db.TrafficAnalysis{}, fmt.Errorf("window: %w", err)
	}
	var comparison *db.TrafficTimeWindow
	if input.CompareWindow != nil {
		parsed, err := parseTimeWindow(&input.CompareWindow.From, &input.CompareWindow.To)
		if err != nil {
			return nil, db.TrafficAnalysis{}, fmt.Errorf("compareWindow: %w", err)
		}
		comparison = &parsed
	}
	result, err := tools.store.AnalyzeTraffic(ctx, strings.TrimSpace(input.ProjectSlug), primary, comparison)
	if err != nil {
		return nil, db.TrafficAnalysis{}, tools.readError(err)
	}
	return nil, result, nil
}
