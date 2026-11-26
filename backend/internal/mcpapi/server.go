package mcpapi

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/realtime"
)

const Path = "/mcp"

type projectsResult struct {
	Items []db.ProjectMetadata `json:"items"`
}

type listLogsInput struct {
	ProjectSlug  string  `json:"projectSlug,omitempty" jsonschema:"Project slug from list_projects. Omit for all projects."`
	Method       string  `json:"method,omitempty" jsonschema:"HTTP method such as GET or POST."`
	Status       string  `json:"status,omitempty" jsonschema:"Exact status as text (e.g. 404) or success or error. Error includes upstream failures."`
	PathContains string  `json:"pathContains,omitempty" jsonschema:"Case-insensitive literal text in the captured path."`
	Cursor       string  `json:"cursor,omitempty" jsonschema:"Next cursor returned by a prior call with the same filters."`
	Limit        int     `json:"limit,omitempty" jsonschema:"Page size. Defaults to 20 and is capped at 50."`
	From         *string `json:"from,omitempty" jsonschema:"Inclusive RFC 3339 capture time."`
	To           *string `json:"to,omitempty" jsonschema:"Exclusive RFC 3339 capture time."`
}

type getLogInput struct {
	ID string `json:"id" jsonschema:"Capture ID returned by list_logs."`
}

type getStatsInput struct {
	ProjectSlug string `json:"projectSlug,omitempty" jsonschema:"Project slug from list_projects. Omit for all projects."`
}

func NewHandler(port int, store *db.Store, hub *realtime.Hub, logger *zap.Logger) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "api-inspector", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "Debug captured API traffic. Use list_logs to find failures, compare_logs to compare a working capture, and wait_for_capture with the last known ID to verify a retry. Use get_log_query_params or get_log_exchange when the user explicitly asks for exact query values or the full exchange. Prefer metadata and field paths first. Use get_log_json_value for a field, get_log_body for a single payload, and get_log_headers for headers when needed. Raw values can include credentials.",
	})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(server, &mcp.Tool{
		Name: "list_projects", Description: "List captured traffic project names, slugs, and active status.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, projectsResult, error) {
		projects, err := store.ListProjectMetadata(ctx)
		if err != nil {
			logger.Error("MCP failed to list projects", zap.Error(err))
			return nil, projectsResult{}, errors.New("failed to list projects")
		}
		return nil, projectsResult{Items: projects}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "list_logs", Description: "Find captured exchanges using project, method, status, path, and capture time filters.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input listLogsInput) (*mcp.CallToolResult, db.TrafficLogMetadataPage, error) {
		filters, err := captureFilters(input.ProjectSlug, input.Method, input.Status, input.PathContains)
		if err != nil {
			return nil, db.TrafficLogMetadataPage{}, err
		}
		filters.Window, err = parseTimeWindow(input.From, input.To)
		if err != nil {
			return nil, db.TrafficLogMetadataPage{}, err
		}
		if input.Limit < 0 {
			return nil, db.TrafficLogMetadataPage{}, errors.New("limit must be zero or greater")
		}
		filters.Cursor = strings.TrimSpace(input.Cursor)
		filters.Limit = input.Limit
		page, err := store.ListTrafficLogMetadata(ctx, filters)
		if err != nil {
			logger.Error("MCP failed to list traffic logs", zap.Error(err))
			return nil, db.TrafficLogMetadataPage{}, errors.New("failed to list traffic logs")
		}
		return nil, page, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_log", Description: "Read one capture's timing, status, and request and response body metadata by ID.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input getLogInput) (*mcp.CallToolResult, db.TrafficLogMetadataDetail, error) {
		id := strings.TrimSpace(input.ID)
		if id == "" {
			return nil, db.TrafficLogMetadataDetail{}, errors.New("capture ID is required")
		}
		log, err := store.GetTrafficLogMetadata(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, db.TrafficLogMetadataDetail{}, errors.New("capture not found")
		}
		if err != nil {
			logger.Error("MCP failed to load traffic log", zap.Error(err))
			return nil, db.TrafficLogMetadataDetail{}, errors.New("failed to load capture")
		}
		return nil, log, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_stats", Description: "Read request counts, average latency, and latest capture time across all stored history or one project.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input getStatsInput) (*mcp.CallToolResult, db.TrafficTotals, error) {
		totals, err := store.GetTrafficTotals(ctx, strings.TrimSpace(input.ProjectSlug))
		if err != nil {
			logger.Error("MCP failed to load traffic stats", zap.Error(err))
			return nil, db.TrafficTotals{}, errors.New("failed to load traffic stats")
		}
		return nil, totals, nil
	})

	registerDebuggingTools(server, readOnly, debuggingTools{store: store, hub: hub, logger: logger})
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	allowedHosts := make(map[string]bool)
	for _, host := range []string{"127.0.0.1", "localhost", "::1"} {
		allowedHosts[net.JoinHostPort(host, strconv.Itoa(port))] = true
	}
	if port == 80 {
		allowedHosts["127.0.0.1"] = true
		allowedHosts["localhost"] = true
		allowedHosts["[::1]"] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !peer.Addr().Unmap().IsLoopback() || !allowedHosts[strings.ToLower(r.Host)] {
			http.Error(w, "MCP requires a local connection", http.StatusForbidden)
			return
		}
		// The traffic proxy supplies X-Forwarded headers even for local upstreams.
		for _, header := range []string{"Origin", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP"} {
			if len(r.Header.Values(header)) != 0 {
				http.Error(w, "MCP requires a direct client connection", http.StatusForbidden)
				return
			}
		}
		ctx := context.WithValue(r.Context(), httpRequestContextKey{}, r.Context())
		transport.ServeHTTP(w, r.WithContext(ctx))
	})
}
