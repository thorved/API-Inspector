package mcpapi

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/models"
	"api-inspector/backend/internal/realtime"
)

func TestTimeFilteredPaginationAndTrafficAnalysis(t *testing.T) {
	store, server, dbPath := startDebuggingServer(t, realtime.NewHub())
	client := connectTestClient(t, server)
	project := createProject(t, store, "windows", true)
	other := createProject(t, store, "other", true)
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	add := func(project models.Project, id, path, stamp string, status int, latency int64, upstreamErr string) {
		t.Helper()
		addCapture(t, store, project, models.TrafficLogRecord{ID: id, Path: path, ResponseStatus: status, DurationMS: latency, ErrorMessage: upstreamErr})
		if _, err := conn.ExecContext(t.Context(), "UPDATE traffic_logs SET created_at = ? WHERE id = ?", stamp, id); err != nil {
			t.Fatal(err)
		}
	}
	add(project, "a", "/orders", "2026-11-25T18:30:00Z", 201, 10, "")
	add(project, "b", "/orders", "2026-11-25T18:30:00.000000001Z", 0, 30, "upstream timeout")
	add(project, "c", "/orders", "2026-11-25T18:30:00.000000002Z", 422, 60, "")
	add(project, "d", "/comparison-only", "2026-11-25T18:30:00.1Z", 201, 80, "")
	add(other, "e", "/orders", "2026-11-25T18:30:00.000000001Z", 500, 99, "")

	from, to := "2026-11-26T00:00:00+05:30", "2026-11-25T18:30:00.000000002Z"
	input := listLogsInput{ProjectSlug: project.Slug, From: &from, To: &to, Limit: 1}
	for index, id := range []string{"b", "a"} {
		page := callTool[db.TrafficLogMetadataPage](t, client, "list_logs", input)
		if len(page.Items) != 1 || page.Items[0].ID != id || (index == 0 && page.NextCursor != id) || (index == 1 && page.NextCursor != "") {
			t.Fatalf("unexpected time-filtered page: %+v", page)
		}
		input.Cursor = page.NextCursor
	}
	bad := "2026-11-26T00:00:00+05:60"
	assertToolError(t, client, "list_logs", listLogsInput{From: &bad}, "RFC 3339")
	assertToolError(t, client, "list_logs", listLogsInput{From: &to, To: &from}, "on or before")

	window := timeWindowInput{From: from, To: to}
	comparisonWindow := timeWindowInput{From: to, To: "2026-11-25T18:30:01Z"}
	request := analyzeTrafficInput{ProjectSlug: project.Slug, Window: window, CompareWindow: &comparisonWindow}
	result := callTool[db.TrafficAnalysis](t, client, "analyze_traffic", request)
	if len(result.Routes) != 2 || result.OmittedRoutes != 0 {
		t.Fatalf("unexpected traffic analysis: %+v", result)
	}
	orders, previousOnly := result.Routes[0], result.Routes[1]
	if orders.Path != "/orders" || orders.Method != "POST" || orders.Primary.RequestCount != 2 ||
		orders.Primary.ErrorCount != 1 || *orders.Primary.MedianLatencyMS != 20 || *orders.Primary.P95LatencyMS != 30 ||
		*orders.Primary.ErrorRate != 0.5 || !slices.Equal(orders.Primary.FailureIDs, []string{"b"}) {
		t.Fatalf("unexpected primary metrics: %+v", orders)
	}
	if orders.Comparison.RequestCount != 1 || *orders.Comparison.MedianLatencyMS != 60 ||
		*orders.Comparison.ErrorRate != 1 || !slices.Equal(orders.Comparison.FailureIDs, []string{"c"}) {
		t.Fatalf("unexpected comparison metrics: %+v", orders.Comparison)
	}
	if previousOnly.Path != "/comparison-only" || previousOnly.Primary.RequestCount != 0 ||
		previousOnly.Primary.MedianLatencyMS != nil || previousOnly.Primary.P95LatencyMS != nil ||
		previousOnly.Primary.ErrorRate != nil || previousOnly.Comparison.RequestCount != 1 {
		t.Fatalf("unexpected comparison-only route: %+v", previousOnly)
	}
	for index := range 53 {
		id := fmt.Sprintf("extra-%02d", index)
		add(project, id, "/"+id, "2026-11-25T18:30:00Z", 200, 10, "")
	}
	request.CompareWindow = nil
	result = callTool[db.TrafficAnalysis](t, client, "analyze_traffic", request)
	if len(result.Routes) != 50 || result.OmittedRoutes != 4 || result.Routes[0].Path != "/orders" ||
		result.Routes[1].Path != "/extra-00" || result.Routes[1].Comparison != nil {
		t.Fatalf("unexpected route cap or ordering: got %d routes and %d omitted", len(result.Routes), result.OmittedRoutes)
	}
}

func TestWaitForCaptureOrderingAndEvents(t *testing.T) {
	hub := realtime.NewHub()
	store, server, _ := startDebuggingServer(t, hub)
	client := connectTestClient(t, server)
	project := createProject(t, store, "retries", true)
	anchor := addCapture(t, store, project, models.TrafficLogRecord{ID: "z-anchor", ResponseStatus: 500})
	addCapture(t, store, project, models.TrafficLogRecord{ID: "z-ignored", ResponseStatus: 422})
	first := addCapture(t, store, project, models.TrafficLogRecord{ID: "a-first", ResponseStatus: 201})
	addCapture(t, store, project, models.TrafficLogRecord{ID: "b-second", ResponseStatus: 200})
	input := waitForCaptureInput{ProjectSlug: project.Slug, Method: "post", PathContains: "/ORDERS", Status: "success", AfterID: anchor, TimeoutSeconds: 1}
	r := callTool[waitForCaptureResult](t, client, "wait_for_capture", input)
	if r.Outcome != "matched" || r.Capture == nil || r.Capture.ID != first {
		t.Fatalf("expected the first saved matching capture, got %+v", r)
	}
	assertToolError(t, client, "wait_for_capture", waitForCaptureInput{AfterID: "missing"}, "capture not found")
	r = callTool[waitForCaptureResult](t, client, "wait_for_capture", waitForCaptureInput{ProjectSlug: project.Slug, TimeoutSeconds: 1})
	if r.Outcome != "timeout" || r.Capture != nil {
		t.Fatalf("a wait without an anchor considered existing history: %+v", r)
	}

	tools := debuggingTools{store: store, hub: hub, logger: zap.NewNop()}
	sequence, err := store.CaptureSequence(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	// This capture arrives after the watermark, before event subscription.
	between := addCapture(t, store, project, models.TrafficLogRecord{ResponseStatus: 204})
	waitCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	r, err = tools.waitAfterSequence(t.Context(), waitCtx, sequence, db.TrafficLogMetadataFilters{Status: "204"})
	if err != nil || r.Capture == nil || r.Capture.ID != between {
		t.Fatalf("capture between history and subscription was lost: %+v, %v", r, err)
	}

	// Save a new request while the wait is active without delivering its event.
	results := make(chan waitForCaptureResult, 1)
	waitCtx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	go func() {
		result, _ := tools.waitAfterSequence(t.Context(), waitCtx, sequence, db.TrafficLogMetadataFilters{Status: "202"})
		results <- result
	}()
	hub.Publish(map[string]string{"type": "other.changed"})
	select {
	case result := <-results:
		t.Fatalf("wait returned before the matching capture was saved: %+v", result)
	case <-time.After(50 * time.Millisecond):
	}
	lostEvent := addCapture(t, store, project, models.TrafficLogRecord{ResponseStatus: 202})
	select {
	case r = <-results:
		if r.Capture == nil || r.Capture.ID != lostEvent {
			t.Fatalf("wait missed a saved capture without its event: %+v", r)
		}
	case <-waitCtx.Done():
		t.Fatal("wait did not recheck saved traffic")
	}
}

func TestTrafficAnalysisPercentilesAndFailureSamples(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "latency", true)
	now := time.Now()
	var failures []string
	for i := 1; i <= 20; i++ {
		status := 200
		if i > 15 {
			status = 500
		}
		id := addCapture(t, store, project, models.TrafficLogRecord{ResponseStatus: status, DurationMS: int64(i)})
		if status == 500 {
			failures = append(failures, id)
		}
	}
	result := callTool[db.TrafficAnalysis](t, client, "analyze_traffic", analyzeTrafficInput{
		ProjectSlug: project.Slug,
		Window:      timeWindowInput{From: now.Add(-time.Minute).Format(time.RFC3339Nano), To: now.Add(time.Minute).Format(time.RFC3339Nano)},
	})
	if len(result.Routes) != 1 {
		t.Fatalf("expected one route, got %+v", result)
	}
	metrics := result.Routes[0].Primary
	want := []string{failures[4], failures[3], failures[2]}
	if metrics.RequestCount != 20 || metrics.ErrorCount != 5 || *metrics.MedianLatencyMS != 10.5 ||
		*metrics.P95LatencyMS != 19 || !slices.Equal(metrics.FailureIDs, want) {
		t.Fatalf("unexpected sample counts, percentiles, or failure IDs: %+v", metrics)
	}
}

func TestWaitStopsOnHTTPDisconnect(t *testing.T) {
	hub := realtime.NewHub()
	store, _, _ := startDebuggingServer(t, hub)
	for _, version := range []string{"2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			server := httptest.NewUnstartedServer(nil)
			port := server.Listener.Addr().(*net.TCPAddr).Port
			handler := NewHandler(port, store, hub, zap.NewNop())
			entered, finished := make(chan struct{}), make(chan struct{})
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				defer close(finished)
				handler.ServeHTTP(w, r)
			})
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_for_capture","arguments":{"timeoutSeconds":10}}}`
			if version == "2026-07-28" {
				body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_for_capture","arguments":{"timeoutSeconds":10},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"}}}}`
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+Path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("MCP-Protocol-Version", version)
			req.Header.Set("MCP-Method", "tools/call")
			req.Header.Set("MCP-Name", "wait_for_capture")
			go func() {
				if response, err := server.Client().Do(req); err == nil {
					_ = response.Body.Close()
				}
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("HTTP request did not reach the server")
			}
			select {
			case <-finished:
				t.Fatal("wait returned before the client disconnected")
			case <-time.After(100 * time.Millisecond):
			}
			cancel()
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("MCP handler remained active after the client disconnected")
			}
		})
	}
}
