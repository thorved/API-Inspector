package mcpapi

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/models"
)

func TestGetLogQueryParamsPreservesDecodedValues(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "queries", true)
	id := addCapture(t, store, project, models.TrafficLogRecord{
		FullURL:   "http://example.test/orders?base=upstream-only&q=a%2Bb&q=&q=white+space",
		QueryJSON: `{"q":["a+b","","white space","é","a+b"],"token":["sample-token"],"Token":["other-token"],"":["no name"]}`,
	})
	all := callTool[logQueryParamsResult](t, client, "get_log_query_params", logQueryParamsInput{ID: id})
	want := map[string][]string{
		"q": {"a+b", "", "white space", "é", "a+b"}, "token": {"sample-token"}, "Token": {"other-token"}, "": {"no name"},
	}
	if all.ID != id || !reflect.DeepEqual(all.QueryParams, want) || len(all.MissingNames) != 0 {
		t.Fatalf("query values = %+v, want %+v", all, want)
	}
	selected := callTool[logQueryParamsResult](t, client, "get_log_query_params", logQueryParamsInput{
		ID: id, Names: []string{"token", "TOKEN", "q", "", "missing", "TOKEN"},
	})
	delete(want, "Token")
	if !reflect.DeepEqual(selected.QueryParams, want) || !slices.Equal(selected.MissingNames, []string{"TOKEN", "missing"}) {
		t.Fatalf("unexpected query name selection: %+v", selected)
	}
	emptySelection := callTool[logQueryParamsResult](t, client, "get_log_query_params", map[string]any{
		"id": id, "names": []string{},
	})
	if len(emptySelection.QueryParams) != 0 || len(emptySelection.MissingNames) != 0 {
		t.Fatalf("explicit empty selection returned parameters: %+v", emptySelection)
	}
	emptyID := addCapture(t, store, project, models.TrafficLogRecord{})
	empty := callTool[logQueryParamsResult](t, client, "get_log_query_params", logQueryParamsInput{ID: emptyID, Names: []string{"q"}})
	if empty.QueryParams == nil || len(empty.QueryParams) != 0 || !slices.Equal(empty.MissingNames, []string{"q"}) {
		t.Fatalf("unexpected empty query: %+v", empty)
	}
	assertToolError(t, client, "get_log_query_params", logQueryParamsInput{ID: "missing"}, "capture not found")
}

func TestGetLogExchangeReconstructsBothBodies(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "exchanges", true)
	requestText := "  request\r\n" + strings.Repeat("r", 8260) + "\t終\r\n"
	responseText := strings.Repeat("a", 8191) + "😀"
	responseText += strings.Repeat("b", 16382-len(responseText)) + "終\r\n"
	responseText += strings.Repeat("z", 21201-len(responseText)-len(" τέλος\r\n")) + " τέλος\r\n"
	if len(responseText) != 21201 {
		t.Fatalf("bad fixture length: %d", len(responseText))
	}
	url := "http://example.test/orders?token=sample-token&q=a%2Bb&q="
	id := addCapture(t, store, project, models.TrafficLogRecord{
		FullURL: url, QueryJSON: `{"token":["sample-token"],"q":["a+b",""]}`, DurationMS: 123,
		RequestHeadersJSON:  `{"Authorization":["Bearer sample-access-token"],"X-Example":[" a ","","b"],"Cookie":["sample-cookie"]}`,
		ResponseHeadersJSON: `{"Set-Cookie":["session=sample-1; Path=/","session=sample-2; Path=/"]}`,
		RequestFilesJSON:    `[{"fieldName":"file","fileName":"sample.txt","contentType":"text/plain","size":7,"savedPath":"uploads/sample.txt"}]`,
		RequestContentType:  "text/plain; charset=utf-8", RequestBodyPreview: requestText,
		ResponseContentType: "text/plain", ResponseBodyPreview: responseText, ResponseStatus: 201,
	})

	page := callTool[logExchangeResult](t, client, "get_log_exchange", logExchangeInput{ID: id})
	if page.ID != id || page.Project.ID != project.ID || page.Project.Name != project.Name || page.Project.Slug != project.Slug ||
		page.CreatedAt.IsZero() || page.DurationMS != 123 ||
		page.Request.Method != "POST" || page.Request.URL != url || page.Request.Path != "/orders" ||
		!slices.Equal(page.Request.QueryParams["q"], []string{"a+b", ""}) ||
		!slices.Equal(page.Request.QueryParams["token"], []string{"sample-token"}) ||
		!slices.Equal(page.Request.Headers["Authorization"], []string{"Bearer sample-access-token"}) ||
		!slices.Equal(page.Request.Headers["Cookie"], []string{"sample-cookie"}) ||
		!slices.Equal(page.Request.Headers["X-Example"], []string{" a ", "", "b"}) ||
		!slices.Equal(page.Response.Headers["Set-Cookie"], []string{"session=sample-1; Path=/", "session=sample-2; Path=/"}) ||
		!page.Response.Captured || page.Response.HTTPStatus == nil || *page.Response.HTTPStatus != 201 ||
		page.Request.ContentType != "text/plain; charset=utf-8" || page.Response.ContentType != "text/plain" {
		t.Fatal("exchange metadata does not match the stored capture")
	}
	wantUploads := []models.UploadedFile{{FieldName: "file", FileName: "sample.txt", ContentType: "text/plain", Size: 7, SavedPath: "uploads/sample.txt"}}
	if !slices.Equal(page.Request.UploadedFiles, wantUploads) {
		t.Fatalf("unexpected upload metadata: %+v", page.Request.UploadedFiles)
	}
	firstCursor := page.NextCursor
	var request, response strings.Builder
	for index := 0; ; index++ {
		if index >= 3 {
			t.Fatal("exchange repeated a cursor or returned too many pages")
		}
		appendChunk := func(part exchangeBody, sink *strings.Builder, size int, side string) {
			t.Helper()
			if part.CaptureStatus != "complete" || part.OriginalBytes != size || part.StoredBytes != size {
				t.Fatalf("%s body metadata changed on page %d", side, index)
			}
			if part.Text == nil {
				if part.OffsetBytes != nil || sink.Len() != size {
					t.Fatalf("%s missing an expected chunk on page %d", side, index)
				}
				return
			}
			if part.OffsetBytes == nil || *part.OffsetBytes != sink.Len() || len(*part.Text) > bodyChunkBytes || !utf8.ValidString(*part.Text) {
				t.Fatalf("%s chunk has a gap, duplicate, or invalid UTF-8 on page %d", side, index)
			}
			sink.WriteString(*part.Text)
		}
		appendChunk(page.Request.Body, &request, len(requestText), "request")
		appendChunk(page.Response.Body, &response, len(responseText), "response")
		if index < 2 && response.Len() != []int{8191, 16382}[index] {
			t.Fatalf("page %d ended at response byte %d", index, response.Len())
		}
		if page.NextCursor == "" {
			break
		}
		page = callTool[logExchangeResult](t, client, "get_log_exchange", logExchangeInput{ID: id, Cursor: page.NextCursor})
	}
	if request.String() != requestText || response.String() != responseText {
		t.Fatal("exchange pages did not reconstruct the exact request and response")
	}

	other := addCapture(t, store, project, models.TrafficLogRecord{})
	assertToolError(t, client, "get_log_exchange", logExchangeInput{ID: "missing"}, "capture not found")
	assertToolError(t, client, "get_log_exchange", logExchangeInput{ID: id, Cursor: "malformed!"}, "invalid exchange cursor")
	assertToolError(t, client, "get_log_exchange", logExchangeInput{ID: other, Cursor: firstCursor}, "invalid exchange cursor")
	unbound := base64.RawURLEncoding.EncodeToString([]byte(`{"request":{"offset":-1},"response":{"offset":8191}}`))
	assertToolError(t, client, "get_log_exchange", logExchangeInput{ID: id, Cursor: unbound}, "invalid exchange cursor")
	body := callTool[logBodyResult](t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: id, Side: db.ResponseSide}})
	assertToolError(t, client, "get_log_exchange", logExchangeInput{ID: id, Cursor: body.NextCursor}, "invalid exchange cursor")
	assertToolError(t, client, "get_log_body", logBodyInput{captureInput: captureInput{ID: id, Side: db.ResponseSide}, Cursor: firstCursor}, "invalid body cursor")
	for _, offset := range []int{8192, 21201} {
		cursor, err := json.Marshal(exchangeCursor{ID: id, Request: exchangeBodyCursor{Offset: 32}, Response: exchangeBodyCursor{Offset: offset}})
		if err != nil {
			t.Fatal(err)
		}
		assertToolError(t, client, "get_log_exchange", logExchangeInput{ID: id, Cursor: base64.RawURLEncoding.EncodeToString(cursor)}, "invalid exchange cursor")
	}
}

func TestGetLogExchangeReportsUnavailableEmptyBinaryAndTruncatedBodies(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "availability", true)
	noResponse := addCapture(t, store, project, models.TrafficLogRecord{ErrorMessage: "synthetic upstream timeout"})
	missing := callTool[logExchangeResult](t, client, "get_log_exchange", logExchangeInput{ID: noResponse})
	if missing.UpstreamError != "synthetic upstream timeout" || missing.Response.Captured ||
		missing.Response.HTTPStatus != nil || missing.Response.Body.CaptureStatus != "unavailable" ||
		missing.Response.Body.Text != nil || missing.Request.Body.CaptureStatus != "empty" ||
		missing.Request.Body.Text == nil || *missing.Request.Body.Text != "" || missing.NextCursor != "" {
		t.Fatalf("unexpected failed exchange: %+v", missing)
	}
	binary := addCapture(t, store, project, models.TrafficLogRecord{
		ResponseStatus: 204, RequestBodyBinary: true, RequestBodySize: 200, RequestContentType: "application/octet-stream",
	})
	binaryResult := callTool[logExchangeResult](t, client, "get_log_exchange", logExchangeInput{ID: binary})
	if binaryResult.Request.Body.CaptureStatus != "binary" || binaryResult.Request.Body.OriginalBytes != 200 ||
		binaryResult.Request.Body.StoredBytes != 0 || binaryResult.Request.Body.Text != nil ||
		!binaryResult.Response.Captured || binaryResult.Response.Body.CaptureStatus != "empty" {
		t.Fatalf("unexpected binary exchange: %+v", binaryResult)
	}
	response := strings.Repeat("z", bodyChunkBytes+10)
	truncated := addCapture(t, store, project, models.TrafficLogRecord{
		ResponseStatus: 200, ResponseBodyPreview: response, ResponseBodySize: len(response) + 100, ResponseBodyTruncated: true,
		RequestBodyPreview: "recorded\r\n" + string([]byte{0xe2, 0x82}), RequestBodySize: 40, RequestBodyTruncated: true,
	})
	first := callTool[logExchangeResult](t, client, "get_log_exchange", logExchangeInput{ID: truncated})
	if first.NextCursor == "" || first.Request.Body.CaptureStatus != "truncated" || first.Request.Body.OmittedTailBytes != 2 ||
		first.Request.Body.OriginalBytes != 40 || first.Request.Body.StoredBytes != 12 ||
		first.Request.Body.Text == nil || *first.Request.Body.Text != "recorded\r\n" {
		t.Fatal("truncated request should return its valid stored bytes and original size")
	}
	second := callTool[logExchangeResult](t, client, "get_log_exchange", logExchangeInput{ID: truncated, Cursor: first.NextCursor})
	if second.NextCursor != "" || second.Request.Body.Text != nil || second.Request.Body.OmittedTailBytes != 2 ||
		second.Response.Body.CaptureStatus != "truncated" || second.Response.Body.OriginalBytes != len(response)+100 ||
		second.Response.Body.StoredBytes != len(response) || first.Response.Body.Text == nil || second.Response.Body.Text == nil ||
		*first.Response.Body.Text+*second.Response.Body.Text != response {
		t.Fatal("truncated exchange did not return all available UTF-8 text exactly once")
	}
}
