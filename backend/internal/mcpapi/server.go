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
)

const Path = "/mcp"

type projectsResult struct {
	Items []db.ProjectMetadata `json:"items"`
}

type listLogsInput struct {
	ProjectSlug  string `json:"projectSlug,omitempty" jsonschema:"Project slug from list_projects. Omit for all projects."`
	Method       string `json:"method,omitempty" jsonschema:"HTTP method such as GET or POST."`
	Status       string `json:"status,omitempty" jsonschema:"Exact status as text (e.g. 404) or success or error. Error includes upstream failures."`
	PathContains string `json:"pathContains,omitempty" jsonschema:"Case-insensitive literal text in the captured path."`
	Cursor       string `json:"cursor,omitempty" jsonschema:"Next cursor returned by a prior call with the same filters."`
	Limit        int    `json:"limit,omitempty" jsonschema:"Page size. Defaults to 20 and is capped at 50."`
}

type getLogInput struct {
	ID string `json:"id" jsonschema:"Capture ID returned by list_logs."`
}

type getStatsInput struct {
	ProjectSlug string `json:"projectSlug,omitempty" jsonschema:"Project slug from list_projects. Omit for all projects."`
}

func NewHandler(port int, store *db.Store, logger *zap.Logger) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "api-inspector", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "Inspect API traffic already captured by API Inspector. Use list_projects to find project slugs, list_logs to find capture IDs, then get_log to inspect an exchange. Results contain capture metadata.",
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
		Name: "list_logs", Description: "Find recent captured exchanges using project, method, status, and path filters.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input listLogsInput) (*mcp.CallToolResult, db.TrafficLogMetadataPage, error) {
		status := strings.ToLower(strings.TrimSpace(input.Status))
		if status != "" && status != "success" && status != "error" {
			code, err := strconv.Atoi(status)
			if err != nil || (status != "0" && (len(status) != 3 || code < 100 || code > 999)) {
				return nil, db.TrafficLogMetadataPage{}, errors.New("status must be a three-digit HTTP code, 0 for no response, success, or error")
			}
		}
		if input.Limit < 0 {
			return nil, db.TrafficLogMetadataPage{}, errors.New("limit must be zero or greater")
		}
		page, err := store.ListTrafficLogMetadata(ctx, db.TrafficLogMetadataFilters{
			ProjectSlug:  strings.TrimSpace(input.ProjectSlug),
			Method:       strings.TrimSpace(input.Method),
			Status:       status,
			PathContains: strings.TrimSpace(input.PathContains),
			Cursor:       strings.TrimSpace(input.Cursor),
			Limit:        input.Limit,
		})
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
		transport.ServeHTTP(w, r)
	})
}
