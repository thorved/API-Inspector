package mcpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/models"
)

const contract30 = `
openapi: 3.0.3
info:
  title: Orders
  version: '1'
paths:
  /orders/{id}:
    post:
      requestBody:
        $ref: '#/components/requestBodies/Order'
      responses:
        '422':
          description: Exact response
          content:
            application/problem+json:
              schema:
                $ref: '#/components/schemas/Order'
            '*/*':
              schema:
                type: string
        '4XX':
          description: Other client error
          content:
            'application/*':
              schema:
                type: string
        default:
          description: Default response
          content:
            application/json:
              schema:
                type: boolean
components:
  requestBodies:
    Order:
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/Order'
  schemas:
    Order:
      type: object
      required: [id]
      properties:
        id:
          type: integer
`

const contract31 = `
{
 "openapi":"3.1.0",
 "info":{"title":"Orders","version":"1"},
 "paths":{"/orders/{id}":{"post":{
   "requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Choice"}}}},
   "responses":{"201":{"$ref":"#/components/responses/Accepted"}}
 }}},
 "components":{
   "responses":{"Accepted":{"description":"created","content":{"application/json":{"schema":{"$ref":"#/components/schemas/Choice"}}}}},
   "schemas":{
      "Choice":{"type":"object","required":["item"],"properties":{"item":{"$ref":"#/components/schemas/Item"}}},
      "Item":{"type":["null","array"],"prefixItems":[{"type":"integer"},{"const":"ok"}],"items":false}
   }
 }
}
`

func TestValidateCapturedContracts(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "contracts", true)
	add := func(status int, request, response, responseType string) string {
		return addCapture(t, store, project, models.TrafficLogRecord{
			RequestBodyPreview: request, RequestContentType: "application/json; charset=utf-8",
			ResponseBodyPreview: response, ResponseContentType: responseType, ResponseStatus: status,
		})
	}
	exact := add(422, `{"id":7}`, `{"id":"private-invalid-value"}`, "application/problem+json; charset=utf-8")
	missing := add(422, `{}`, `{"id":3}`, "text/plain")
	statusRange := add(404, "", `"not found"`, "application/problem+json")
	defaultResponse := add(503, "", `true`, "application/json")
	valid31 := add(201, `{"item":null}`, `{"item":[5,"ok"]}`, "application/json")
	invalid31 := add(201, `{"item":[5,"private-invalid-value"]}`, `{}`, "application/json")
	brokenJSON := add(201, `{bad`, "", "")
	truncated := addCapture(t, store, project, models.TrafficLogRecord{
		RequestBodyPreview: `{"id":7}`, RequestContentType: "application/json", RequestBodyTruncated: true,
	})

	for _, tc := range []struct {
		name, id, definition, outcome, pointer string
		side                                   db.CaptureSide
	}{
		{"3.0 request ref", exact, contract30, "valid", "", db.RequestSide},
		{"3.0 exact response and MIME", exact, contract30, "schema_mismatch", "/id", db.ResponseSide},
		{"3.0 missing field", missing, contract30, "schema_mismatch", "/id", db.RequestSide},
		{"3.0 status range and MIME wildcard", statusRange, contract30, "valid", "", db.ResponseSide},
		{"3.0 default status", defaultResponse, contract30, "valid", "", db.ResponseSide},
		{"3.1 null", valid31, contract31, "valid", "", db.RequestSide},
		{"3.1 transitive response refs", valid31, contract31, "valid", "", db.ResponseSide},
		{"3.1 mismatched array item", invalid31, contract31, "schema_mismatch", "/item/1", db.RequestSide},
		{"3.1 missing field", invalid31, contract31, "schema_mismatch", "/item", db.ResponseSide},
		{"non JSON MIME", missing, contract30, "schema_missing", "", db.ResponseSide},
		{"invalid JSON", brokenJSON, contract30, "invalid_json", "", db.RequestSide},
		{"truncated JSON", truncated, contract30, "capture_unavailable", "", db.RequestSide},
		{"unsupported OpenAPI", exact, strings.Replace(contract30, "3.0.3", "3.2.0", 1), "unsupported_version", "", db.RequestSide},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := callTool[validateContractResult](t, client, "validate_log_contract", validateContractInput{
				captureInput: captureInput{ID: tc.id, Side: tc.side},
				Definition:   tc.definition, Operation: contractOperation{Method: "POST", Path: "/orders/{id}"},
			})
			if result.Outcome != tc.outcome {
				t.Fatalf("outcome = %+v, want %q", result, tc.outcome)
			}
			if tc.pointer != "" && (len(result.Issues) == 0 || result.Issues[0].Path != tc.pointer || result.Issues[0].Reason == "") {
				t.Fatalf("issues = %+v, want a reason at %q", result.Issues, tc.pointer)
			}
		})
	}
}

func TestContractReferencesStayInSuppliedDocument(t *testing.T) {
	store, server := startTestServer(t)
	client := connectTestClient(t, server)
	project := createProject(t, store, "references", true)
	id := addCapture(t, store, project, models.TrafficLogRecord{RequestBodyPreview: `{}`, RequestContentType: "application/json"})

	var hits atomic.Int32
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"type":"object"}`))
	}))
	defer probe.Close()
	fixture := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(fixture, []byte(`{"type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"3.0.3", "3.1.0"} {
		for _, ref := range []string{probe.URL + "/schema.json", "file:///" + filepath.ToSlash(fixture), "external-schema.json"} {
			definition := fmt.Sprintf(`{"openapi":%q,"info":{"title":"T","version":"1"},"paths":{"/orders":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":%q}}}},"responses":{"200":{"description":"ok"}}}}}}`, version, ref)
			result := callTool[validateContractResult](t, client, "validate_log_contract", validateContractInput{
				captureInput: captureInput{ID: id, Side: db.RequestSide}, Definition: definition,
				Operation: contractOperation{Method: "POST", Path: "/orders"},
			})
			if result.Outcome != "unsupported_reference" {
				t.Errorf("OpenAPI %s reference %q = %+v", version, ref, result)
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatal("schema validator made an external HTTP request")
	}
}
