package mcpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"api-inspector/backend/internal/config"
	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/models"
	"api-inspector/backend/internal/realtime"
)

func TestStreamableHTTPTrafficTools(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.InputSchema == nil || tool.OutputSchema == nil {
			t.Errorf("expected a typed, read-only tool: %+v", tool)
		}
	}
	slices.Sort(names)
	if want := []string{
		"analyze_traffic", "compare_logs", "get_log", "get_log_body", "get_log_exchange", "get_log_headers",
		"get_log_json_value", "get_log_query_params", "get_stats", "list_logs", "list_projects", "validate_log_contract", "wait_for_capture",
	}; !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}

	emptyProjects := callTool[projectsResult](t, client, "list_projects", struct{}{})
	emptyPage := callTool[db.TrafficLogMetadataPage](t, client, "list_logs", listLogsInput{})
	emptyStats := callTool[db.TrafficTotals](t, client, "get_stats", getStatsInput{})
	if emptyProjects.Items == nil || len(emptyProjects.Items) != 0 || emptyPage.Items == nil || len(emptyPage.Items) != 0 ||
		emptyPage.NextCursor != "" || emptyStats != (db.TrafficTotals{}) {
		t.Fatalf("unexpected empty results: %+v, %+v, %+v", emptyProjects, emptyPage, emptyStats)
	}

	billing := createProject(t, store, "billing", true)
	reports := createProject(t, store, "reports", false)
	const path = "/v1/pay_100%"
	created := []models.TrafficLogRecord{
		insertLog(t, store, billing, 1, "POST", path, 201),
		insertLog(t, store, billing, 2, "POST", path, 422),
		insertLog(t, store, billing, 3, "POST", "/v1/payX100Y", 500),
		insertLog(t, store, billing, 4, "GET", path, 200),
		insertLog(t, store, reports, 5, "POST", path, 0),
		insertLog(t, store, billing, 6, "POST", path, 0),
	}
	projects := callTool[projectsResult](t, client, "list_projects", nil)
	wantProjects := []db.ProjectMetadata{{Name: "billing", Slug: "billing", IsActive: true}, {Name: "reports", Slug: "reports"}}
	if !slices.Equal(projects.Items, wantProjects) {
		t.Fatalf("projects = %+v, want %+v", projects.Items, wantProjects)
	}

	for _, tc := range []struct {
		name  string
		input listLogsInput
		want  []string
	}{
		{"filters", listLogsInput{ProjectSlug: "billing", Method: "post", Status: "error", PathContains: "PAY_100%"}, []string{created[5].ID, created[1].ID}},
		{"exact status", listLogsInput{Status: "500"}, []string{created[2].ID}},
		{"success", listLogsInput{Status: "success"}, []string{created[3].ID, created[0].ID}},
		{"no match", listLogsInput{PathContains: "private-body"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := callTool[db.TrafficLogMetadataPage](t, client, "list_logs", tc.input)
			var ids []string
			for _, item := range page.Items {
				ids = append(ids, item.ID)
			}
			if !slices.Equal(ids, tc.want) || page.NextCursor != "" {
				t.Fatalf("IDs = %v, cursor = %q, want %v and no cursor", ids, page.NextCursor, tc.want)
			}
		})
	}

	var cursor string
	for start := len(created) - 1; start > 0; start -= 2 {
		page := callTool[db.TrafficLogMetadataPage](t, client, "list_logs", listLogsInput{Limit: 2, Cursor: cursor})
		if len(page.Items) != 2 || page.Items[0].ID != created[start].ID || page.Items[1].ID != created[start-1].ID {
			t.Fatalf("unexpected page after %q: %+v", cursor, page)
		}
		cursor = ""
		if start > 1 {
			cursor = created[start-1].ID
		}
		if page.NextCursor != cursor {
			t.Fatalf("cursor = %q, want %q", page.NextCursor, cursor)
		}
	}

	detail := callTool[db.TrafficLogMetadataDetail](t, client, "get_log", getLogInput{ID: created[5].ID})
	if detail.ID != created[5].ID || detail.ProjectSlug != "billing" || detail.Path != path || detail.Status != 0 || !detail.UpstreamError || detail.DurationMS != 60 || detail.CreatedAt.IsZero() {
		t.Errorf("unexpected detail: %+v", detail)
	}
	if want := (db.BodyMetadata{Size: 42, MediaType: "multipart/form-data", Truncated: true}); detail.RequestBody != want {
		t.Errorf("request body metadata = %+v, want %+v", detail.RequestBody, want)
	}
	if want := (db.BodyMetadata{Size: 49, MediaType: "application/octet-stream", Binary: true}); detail.ResponseBody != want {
		t.Errorf("response body metadata = %+v, want %+v", detail.ResponseBody, want)
	}
	assertToolError(t, client, "get_log", getLogInput{ID: "missing"}, "capture not found")
	assertToolError(t, client, "list_logs", listLogsInput{Status: "oops"}, "status must be")

	stats := callTool[db.TrafficTotals](t, client, "get_stats", getStatsInput{ProjectSlug: "billing"})
	if stats.TotalRequests != 5 || stats.SuccessCount != 2 || stats.ErrorCount != 3 || stats.AverageLatency != 32 || stats.LastTrafficAt == nil || !stats.LastTrafficAt.Equal(detail.CreatedAt) {
		t.Errorf("unexpected billing stats: %+v", stats)
	}
	globalStats := callTool[db.TrafficTotals](t, client, "get_stats", getStatsInput{})
	if globalStats.TotalRequests != 6 || globalStats.SuccessCount != 2 || globalStats.ErrorCount != 4 || globalStats.AverageLatency != 35 {
		t.Errorf("unexpected global stats: %+v", globalStats)
	}
}

func TestLogPageSize(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "billing", true)
	for number := 1; number <= 53; number++ {
		insertLog(t, store, project, number, "GET", "/billing", http.StatusOK)
	}
	for _, lengths := range [][2]int{{0, 20}, {51, 50}} {
		page := callTool[db.TrafficLogMetadataPage](t, client, "list_logs", listLogsInput{Limit: lengths[0]})
		if len(page.Items) != lengths[1] || page.NextCursor == "" {
			t.Errorf("limit %d returned %d items and cursor %q", lengths[0], len(page.Items), page.NextCursor)
		}
	}
}

func TestMCPRequiresDirectLoopback(t *testing.T) {
	_, server := startTestServer(t)
	for _, tc := range []struct{ name, host, remoteAddr, header, value string }{
		{name: "remote peer", remoteAddr: "192.0.2.1:1234"},
		{name: "unexpected host", host: "external.example"},
		{name: "browser origin", header: "Origin", value: server.URL},
		{name: "opaque origin", header: "Origin", value: "null"},
		{name: "forwarded through proxy", header: "X-Forwarded-For", value: "127.0.0.1:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+Path, nil)
			request.RemoteAddr = "127.0.0.1:1234"
			if tc.remoteAddr != "" {
				request.RemoteAddr = tc.remoteAddr
			}
			if tc.host != "" {
				request.Host = tc.host
			}
			if tc.header != "" {
				request.Header.Set(tc.header, tc.value)
			}
			recorder := httptest.NewRecorder()
			server.Config.Handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusForbidden {
				t.Errorf("status = %d, want 403", recorder.Code)
			}
		})
	}
}

func startTestServer(t *testing.T) (*db.Store, *httptest.Server) {
	t.Helper()
	store, server, _ := startDebuggingServer(t, realtime.NewHub())
	return store, server
}

func startDebuggingServer(t *testing.T, hub *realtime.Hub) (*db.Store, *httptest.Server, string) {
	t.Helper()
	cfg := config.Default()
	cfg.DatabasePath = filepath.Join(t.TempDir(), "traffic.db")
	logger := zap.NewNop()
	store, err := db.NewStore(t.Context(), cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := httptest.NewUnstartedServer(nil)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	server.Config.Handler = NewHandler(port, store, hub, logger)
	server.Start()
	t.Cleanup(server.Close)
	return store, server, cfg.DatabasePath
}

func connectTestClient(t *testing.T, server *httptest.Server) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "api-inspector-test", Version: "1.0.0"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + Path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool[T any](t *testing.T, client *mcp.ClientSession, name string, input any) T {
	t.Helper()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: input})
	if err != nil || result.IsError {
		t.Fatalf("%s: %v (%+v)", name, err, result)
	}
	serialized, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "private-") {
		t.Fatalf("%s returned a raw capture value: %s", name, serialized)
	}
	var envelope struct {
		Content T `json:"structuredContent"`
	}
	if err := json.Unmarshal(serialized, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Content
}

func assertToolError(t *testing.T, client *mcp.ClientSession, name string, input any, message string) {
	t.Helper()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: input})
	if err != nil || !result.IsError || len(result.Content) != 1 {
		t.Fatalf("expected a tool error for %s, got %+v (%v)", name, result, err)
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(content.Text, message) {
		t.Fatalf("expected an error containing %q, got %+v", message, result.Content[0])
	}
}

func createProject(t *testing.T, store *db.Store, slug string, active bool) models.Project {
	t.Helper()
	project, err := store.CreateProject(t.Context(), models.CreateProjectInput{
		Name: slug, Slug: slug, BaseURL: "https://example.test/?value=private-base", IsActive: &active,
	})
	if err != nil {
		t.Fatal(err)
	}
	return project
}

func insertLog(t *testing.T, store *db.Store, project models.Project, number int, method, path string, status int) models.TrafficLogRecord {
	t.Helper()
	record := models.TrafficLogRecord{
		ID:                   fmt.Sprintf("%026d", number),
		ProjectID:            project.ID,
		Method:               method,
		Path:                 path,
		FullURL:              "https://example.test/" + path + "?token=private-url",
		QueryJSON:            `{"token":["private-query"]}`,
		RequestHeadersJSON:   `{"Authorization":["private-auth"]}`,
		RequestFilesJSON:     `[{"fileName":"private-file","savedPath":"private-file-path"}]`,
		RequestBodyPreview:   "private-body",
		RequestBodySize:      42,
		RequestContentType:   "multipart/form-data; boundary=private-boundary",
		RequestBodyTruncated: true,
		ResponseStatus:       status,
		ResponseHeadersJSON:  `{"Set-Cookie":["private-cookie"]}`,
		ResponseBodyPreview:  "private-response",
		ResponseBodySize:     49,
		ResponseContentType:  "application/octet-stream",
		ResponseBodyBinary:   true,
		DurationMS:           int64(number * 10),
		ClientIP:             "private-ip",
		UserAgent:            "private-user-agent",
	}
	if status == 0 {
		record.ErrorMessage = "private-upstream-error"
	}
	if err := store.InsertTrafficLog(t.Context(), &record); err != nil {
		t.Fatal(err)
	}
	return record
}
