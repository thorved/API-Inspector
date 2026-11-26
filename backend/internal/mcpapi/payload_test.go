package mcpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/models"
)

func addCapture(t *testing.T, store *db.Store, project models.Project, record models.TrafficLogRecord) string {
	t.Helper()
	record.ProjectID = project.ID
	if record.Method == "" {
		record.Method = "POST"
	}
	if record.Path == "" {
		record.Path = "/orders"
	}
	if record.RequestBodySize == 0 {
		record.RequestBodySize = len(record.RequestBodyPreview)
	}
	if record.ResponseBodySize == 0 {
		record.ResponseBodySize = len(record.ResponseBodyPreview)
	}
	if err := store.InsertTrafficLog(t.Context(), &record); err != nil {
		t.Fatal(err)
	}
	return record.ID
}

func TestLogBodyPagesAndCaptureStates(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "bodies", true)
	requestText := strings.Repeat("a", bodyChunkBytes-1) + "😀\r\n\tτέλος\n " + strings.Repeat("z", bodyChunkBytes*2)
	responseText := "  response\r\n  "
	logID := addCapture(t, store, project, models.TrafficLogRecord{
		RequestBodyPreview: requestText, RequestContentType: "text/plain; charset=utf-8",
		ResponseBodyPreview: responseText, ResponseContentType: "text/plain", ResponseStatus: 202,
	})
	request := captureInput{ID: logID, Side: db.RequestSide}
	first := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: request})
	if first.Text == nil || len(*first.Text) != bodyChunkBytes-1 || first.NextCursor == "" ||
		first.HTTPStatus != nil || first.ContentType != "text/plain; charset=utf-8" || first.OriginalBytes != len(requestText) {
		t.Fatalf("unexpected first chunk: %+v", first)
	}
	var reconstructed strings.Builder
	page := first
	for range 5 {
		if page.Text == nil || !utf8.ValidString(*page.Text) || len(*page.Text) > bodyChunkBytes || page.CaptureStatus != "complete" {
			t.Fatalf("invalid page: %+v", page)
		}
		reconstructed.WriteString(*page.Text)
		if page.NextCursor == "" {
			break
		}
		page = callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: request, Cursor: page.NextCursor})
	}
	if reconstructed.String() != requestText || page.NextCursor != "" {
		t.Fatal("chunks did not reconstruct the exact stored text")
	}
	response := captureInput{ID: logID, Side: db.ResponseSide}
	reply := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: response})
	if reply.Text == nil || *reply.Text != responseText || reply.HTTPStatus == nil || *reply.HTTPStatus != 202 || reply.NextCursor != "" {
		t.Fatalf("unexpected response body: %+v", reply)
	}
	other := addCapture(t, store, project, models.TrafficLogRecord{ResponseStatus: 204})
	assertToolError(t, client, "get_log_body", logBodyInput{captureInput: request, Cursor: "malformed!"}, "invalid body cursor")
	assertToolError(t, client, "get_log_body", logBodyInput{captureInput: response, Cursor: first.NextCursor}, "invalid body cursor")
	assertToolError(t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: other, Side: db.RequestSide}, Cursor: first.NextCursor}, "invalid body cursor")
	assertToolError(t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: "missing", Side: db.RequestSide}}, "capture not found")

	logID = addCapture(t, store, project, models.TrafficLogRecord{
		RequestBodyPreview: "prefix\r\n" + string([]byte{0xe2, 0x82}),
		RequestBodySize:    300, RequestBodyTruncated: true, RequestContentType: "text/plain",
		ResponseBodyPreview: "stored binary preview", ResponseBodySize: 80, ResponseBodyBinary: true,
		ResponseContentType: "application/octet-stream", ResponseStatus: 200,
	})
	partial := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: logID, Side: db.RequestSide}})
	if partial.CaptureStatus != "truncated" || partial.Text == nil || *partial.Text != "prefix\r\n" ||
		partial.OmittedTailBytes != 2 || partial.OriginalBytes != 300 || partial.NextCursor != "" {
		t.Fatalf("unexpected truncated response: %+v", partial)
	}
	binary := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: logID, Side: db.ResponseSide}})
	if binary.CaptureStatus != "binary" || !binary.HasStoredText || binary.Text != nil || binary.OriginalBytes != 80 {
		t.Fatalf("unexpected binary response: %+v", binary)
	}
	empty := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: other, Side: db.ResponseSide}})
	if empty.CaptureStatus != "empty" || empty.Text == nil || *empty.Text != "" || *empty.HTTPStatus != 204 {
		t.Fatalf("unexpected empty response: %+v", empty)
	}
	noResponse := addCapture(t, store, project, models.TrafficLogRecord{ErrorMessage: "dial failed", RequestBodyBinary: true, RequestBodySize: 20})
	absent := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: noResponse, Side: db.ResponseSide}})
	noPreview := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: noResponse, Side: db.RequestSide}})
	if absent.CaptureStatus != "unavailable" || absent.HTTPStatus != nil || noPreview.CaptureStatus != "binary" || noPreview.HasStoredText {
		t.Fatalf("unavailable response = %+v, binary preview = %+v", absent, noPreview)
	}
}

func TestJSONComparisonAndLookup(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "json", true)
	baseline := addCapture(t, store, project, models.TrafficLogRecord{
		QueryJSON: `{"remove":["private-before"],"keep":["private-value"]}`, ResponseStatus: 200, DurationMS: 50,
		ResponseBodyPreview: `{"a":1.0e2,"b":"private-value","arr":[{"x/y":1}],"gone":true,"null":null}`,
	})
	candidate := addCapture(t, store, project, models.TrafficLogRecord{
		QueryJSON: `{"add":["private-after"],"keep":["private-updated"]}`, ResponseStatus: 422, DurationMS: 65,
		ResponseBodyPreview: `{"a":100,"b":false,"arr":[{"x/y":9007199254740993}],"new/key":true,"null":null}`,
	})
	comparison := callTool[compareLogsResult](t, client, "compare_logs", compareLogsInput{BaselineID: baseline, CandidateID: candidate})
	wantChanges := []jsonFieldChange{{"/arr/0/x~1y", "changed"}, {"/b", "type_changed"}, {"/gone", "removed"}, {"/new~1key", "added"}}
	if comparison.Body.Outcome != "different" || !slices.Equal(comparison.Body.Changes, wantChanges) ||
		comparison.DurationDeltaMS != 15 || !comparison.HTTPStatusChanged ||
		!slices.Equal(comparison.QueryNames.Added, []string{"add"}) || !slices.Equal(comparison.QueryNames.Removed, []string{"remove"}) {
		t.Fatalf("unexpected comparison: %+v", comparison)
	}
	selected := captureInput{ID: candidate, Side: db.ResponseSide}
	for _, tc := range []struct{ pointer, outcome, raw string }{
		{"/arr/0/x~1y", "found", "9007199254740993"},
		{"/null", "found", "null"},
		{"/missing", "missing", ""},
		{"/arr/00", "missing", ""},
	} {
		var result struct {
			Outcome string          `json:"outcome"`
			Value   json.RawMessage `json:"value"`
		}
		toolResult, err := client.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "get_log_json_value", Arguments: logJSONValueInput{captureInput: selected, Pointer: tc.pointer},
		})
		if err != nil || toolResult.IsError || len(toolResult.Content) != 1 {
			t.Fatalf("call get_log_json_value: %+v, %v", toolResult, err)
		}
		text := toolResult.Content[0].(*mcp.TextContent).Text
		if err := json.Unmarshal([]byte(text), &result); err != nil {
			t.Fatal(err)
		}
		if result.Outcome != tc.outcome || string(result.Value) != tc.raw {
			t.Errorf("%s result = %+v, want %q and %q", tc.pointer, result, tc.outcome, tc.raw)
		}
	}
	assertToolError(t, client, "get_log_json_value", logJSONValueInput{captureInput: selected, Pointer: "/a~2b"}, "invalid JSON Pointer")
	for _, tc := range []struct {
		status string
		record models.TrafficLogRecord
	}{
		{"truncated", models.TrafficLogRecord{RequestBodyPreview: `{"ok":true}`, RequestBodyTruncated: true}},
		{"binary", models.TrafficLogRecord{RequestBodyBinary: true, RequestBodySize: 20}},
		{"invalid_json", models.TrafficLogRecord{RequestBodyPreview: `{} trailing`}},
		{"empty", models.TrafficLogRecord{}},
	} {
		id := addCapture(t, store, project, tc.record)
		pair := callTool[compareLogsResult](t, client, "compare_logs", compareLogsInput{BaselineID: id, CandidateID: id, Side: db.RequestSide})
		if pair.Body.Outcome != "incomplete" || pair.Body.BaselineStatus != tc.status {
			t.Errorf("unexpected incomplete diff: %+v", pair)
		}
		lookup := callTool[logJSONValueResult](t, client, "get_log_json_value", logJSONValueInput{captureInput: captureInput{ID: id, Side: db.RequestSide}})
		if tc.status == "invalid_json" && lookup.Outcome != "invalid_json" || tc.status != "invalid_json" && lookup.Outcome != "capture_incomplete" {
			t.Errorf("unexpected lookup: %+v", lookup)
		}
	}

	large := addCapture(t, store, project, models.TrafficLogRecord{RequestBodyPreview: `"` + strings.Repeat("a", bodyChunkBytes) + `"`})
	value := callTool[logJSONValueResult](t, client, "get_log_json_value", logJSONValueInput{captureInput: captureInput{ID: large, Side: db.RequestSide}})
	if value.Outcome != "value_too_large" || value.Value != nil || !strings.Contains(value.Reason, "get_log_body") {
		t.Errorf("unexpected large value: %+v", value)
	}
	tooLarge := addCapture(t, store, project, models.TrafficLogRecord{RequestBodyPreview: strings.Repeat(" ", jsonAnalysisBytes) + "null"})
	value = callTool[logJSONValueResult](t, client, "get_log_json_value", logJSONValueInput{captureInput: captureInput{ID: tooLarge, Side: db.RequestSide}})
	if value.Outcome != "analysis_limit" {
		t.Errorf("unexpected analysis limit result: %+v", value)
	}

	keys := make(map[string]any)
	for i := range maxCompareChanges + 2 {
		keys[fmt.Sprintf("field%03d", i)] = nil
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	before := addCapture(t, store, project, models.TrafficLogRecord{RequestBodyPreview: "{}"})
	after := addCapture(t, store, project, models.TrafficLogRecord{RequestBodyPreview: string(encoded)})
	bounded := callTool[compareLogsResult](t, client, "compare_logs", compareLogsInput{BaselineID: before, CandidateID: after, Side: db.RequestSide})
	if len(bounded.Body.Changes) != maxCompareChanges || !bounded.Body.OmittedChanges {
		t.Fatalf("diff was not bounded: %+v", bounded.Body)
	}
}

func TestSelectedHeadersKeepStoredCredentials(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "headers", true)
	id := addCapture(t, store, project, models.TrafficLogRecord{
		RequestHeadersJSON:  `{"Authorization":["Bearer sample-token","Basic sample"],"X-Api-Key":["sample-key"],"Cookie":["a=1","b=2"]}`,
		ResponseHeadersJSON: `{"Set-Cookie":["c=3","d=4"]}`,
	})
	request := callTool[logHeadersResult](t, client, "get_log_headers", logHeadersInput{
		captureInput: captureInput{ID: id, Side: db.RequestSide}, Names: []string{"authorization", "X-API-KEY"},
	})
	if len(request.Headers) != 2 || !slices.Equal(request.Headers["Authorization"], []string{"Bearer sample-token", "Basic sample"}) ||
		!slices.Equal(request.Headers["X-Api-Key"], []string{"sample-key"}) {
		t.Errorf("unexpected request headers: %+v", request)
	}
	response := callTool[logHeadersResult](t, client, "get_log_headers", logHeadersInput{captureInput: captureInput{ID: id, Side: db.ResponseSide}})
	if len(response.Headers) != 1 || !slices.Equal(response.Headers["Set-Cookie"], []string{"c=3", "d=4"}) {
		t.Errorf("unexpected response headers: %+v", response)
	}
	// A JSON Pointer argument is required even though an explicitly empty pointer is valid.
	r, err := client.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "get_log_json_value", Arguments: map[string]any{"id": id, "side": "request"},
	})
	if err == nil && !r.IsError {
		t.Fatal("omitted JSON Pointer should be rejected")
	}
}

func TestJSONValueRetainsNumberPrecisionInStructuredHTTPResult(t *testing.T) {
	store, server := startTestServer(t)
	project := createProject(t, store, "numbers", true)
	id := addCapture(t, store, project, models.TrafficLogRecord{RequestBodyPreview: `{"number":9007199254740993}`})
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_log_json_value","arguments":{"id":%q,"side":"request","pointer":"/number"}}}`, id)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+Path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var envelope struct {
		Result struct {
			StructuredContent struct {
				Value json.RawMessage `json:"value"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if got := string(envelope.Result.StructuredContent.Value); resp.StatusCode != http.StatusOK || got != "9007199254740993" {
		t.Fatalf("status %d, JSON number %q", resp.StatusCode, got)
	}
}
