package mcpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/oasdiff/yaml"
	schema2020 "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"api-inspector/backend/internal/db"
)

const (
	contractResource = "https://api-inspector.invalid/openapi.json"
	openAPI31Dialect = "https://spec.openapis.org/oas/3.1/dialect/base"
	draft2020Dialect = "https://json-schema.org/draft/2020-12/schema"
)

var (
	errExternalReference = errors.New("external OpenAPI references are unsupported")
	errInvalidReference  = errors.New("invalid or unresolved OpenAPI reference")
)

type contractOperation struct {
	Method string `json:"method"`
	Path   string `json:"path" jsonschema:"Exact OpenAPI path template, such as /orders/{id}."`
}

type validateContractInput struct {
	captureInput
	Definition string            `json:"definition" jsonschema:"Inline OpenAPI 3.0.x or 3.1.x document in JSON or YAML."`
	Operation  contractOperation `json:"operation"`
}

type validationIssue struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type validateContractResult struct {
	captureInput
	Outcome       string            `json:"outcome"`
	Reason        string            `json:"reason,omitempty"`
	Issues        []validationIssue `json:"issues,omitempty"`
	OmittedIssues bool              `json:"omittedIssues"`
	issueBytes    int
}

func (tools debuggingTools) validateLogContract(ctx context.Context, _ *mcp.CallToolRequest, input validateContractInput) (*mcp.CallToolResult, validateContractResult, error) {
	capture, err := input.captureInput.validate()
	if err != nil {
		return nil, validateContractResult{}, err
	}
	method := strings.ToLower(strings.TrimSpace(input.Operation.Method))
	operationPath := input.Operation.Path
	if method == "" || !strings.HasPrefix(operationPath, "/") {
		return nil, validateContractResult{}, errors.New("operation requires a method and an OpenAPI path template")
	}

	result := validateContractResult{captureInput: capture}
	body, value, state, err := tools.readJSONBody(ctx, capture)
	if err != nil {
		return nil, result, err
	}
	switch state {
	case "complete":
	case "invalid_json", "analysis_limit":
		result.Outcome = state
		return nil, result, nil
	default:
		result.Outcome, result.Reason = "capture_unavailable", state
		return nil, result, nil
	}
	mediaType := contractMediaType(body.ContentType)
	if mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json") {
		result.Outcome, result.Reason = "schema_missing", "the capture has no supported JSON media type"
		return nil, result, nil
	}

	data := []byte(input.Definition)
	if !json.Valid(data) {
		data, err = yaml.YAMLToJSON(data)
		if err != nil {
			result.Outcome, result.Reason = "invalid_definition", "the definition must be JSON or YAML"
			return nil, result, nil
		}
	}
	document, err := schema2020.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		result.Outcome, result.Reason = "invalid_definition", "the definition must be a single OpenAPI document"
		return nil, result, nil
	}
	root := contractNode{value: document}
	version, _ := root.child("openapi").value.(string)
	minor, supported := openAPIMinorVersion(version)
	if !supported {
		result.Outcome, result.Reason = "unsupported_version", "use OpenAPI 3.0.x or 3.1.x"
		return nil, result, nil
	}

	selection, err := selectContractSchema(root, operationPath, method, capture.Side, body.Status, mediaType)
	if err != nil {
		result.definitionError(err)
		return nil, result, nil
	}
	if selection.reason != "" {
		result.Outcome, result.Reason = "schema_missing", selection.reason
		return nil, result, nil
	}
	if minor == "0" {
		result.validateOpenAPI30(ctx, data, operationPath, method, selection, value)
	} else {
		result.validateOpenAPI31(root, selection.schema, value)
	}
	return nil, result, nil
}

func openAPIMinorVersion(version string) (string, bool) {
	parts := strings.Split(version, ".")
	if len(parts) != 3 || parts[0] != "3" || (parts[1] != "0" && parts[1] != "1") || parts[2] == "" {
		return "", false
	}
	for _, c := range parts[2] {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return parts[1], true
}

func contractMediaType(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return mediaType
}

type contractNode struct {
	value any
	path  []string
}

func (node contractNode) child(key string) contractNode {
	fields, _ := node.value.(map[string]any)
	return contractNode{value: fields[key], path: append(slices.Clone(node.path), key)}
}

func (node contractNode) resolve(root contractNode) (contractNode, error) {
	seen := make(map[string]bool)
	for {
		refNode := node.child("$ref")
		if refNode.value == nil {
			return node, nil
		}
		ref, ok := refNode.value.(string)
		if !ok || ref == "" {
			return contractNode{}, errInvalidReference
		}
		if !strings.HasPrefix(ref, "#") {
			return contractNode{}, errExternalReference
		}
		pointer, err := url.PathUnescape(ref[1:])
		if err != nil || seen[pointer] {
			return contractNode{}, errInvalidReference
		}
		seen[pointer] = true
		tokens, err := parseJSONPointer(pointer)
		if err != nil {
			return contractNode{}, errInvalidReference
		}
		value, ok := lookupJSONValue(root.value, tokens)
		if !ok {
			return contractNode{}, errInvalidReference
		}
		node = contractNode{value: value, path: tokens}
	}
}

type contractSelection struct {
	schema      contractNode
	responseKey string
	mediaKey    string
	reason      string
}

func selectContractSchema(root contractNode, path, method string, side db.CaptureSide, status int, mediaType string) (contractSelection, error) {
	var found contractSelection
	pathItem, err := root.child("paths").child(path).resolve(root)
	if err != nil {
		return found, err
	}
	operation := pathItem.child(method)
	if operation.value == nil {
		return contractSelection{reason: "operation not found in the supplied definition"}, nil
	}
	body := operation.child("requestBody")
	if side == db.ResponseSide {
		responses := operation.child("responses")
		for _, key := range []string{strconv.Itoa(status), strconv.Itoa(status/100) + "XX", "default"} {
			if response := responses.child(key); response.value != nil {
				body, found.responseKey = response, key
				break
			}
		}
		if found.responseKey == "" {
			return contractSelection{reason: "no response definition for the captured HTTP status"}, nil
		}
	}
	body, err = body.resolve(root)
	if err != nil {
		return found, err
	}
	content := body.child("content")
	media, _ := content.value.(map[string]any)
	mediaKeys := make([]string, 0, len(media))
	for key := range media {
		mediaKeys = append(mediaKeys, key)
	}
	slices.Sort(mediaKeys)
	kind, _, _ := strings.Cut(mediaType, "/")
	for _, wanted := range []string{mediaType, kind + "/*", "*/*"} {
		for _, key := range mediaKeys {
			if contractMediaType(key) == wanted {
				found.mediaKey = key
				found.schema = content.child(key).child("schema")
				if found.schema.value == nil {
					found.reason = "the selected media type has no schema"
				}
				return found, nil
			}
		}
	}
	found.reason = "no schema for the captured media type"
	return found, nil
}

func (result *validateContractResult) validateOpenAPI30(ctx context.Context, data []byte, path, method string, selection contractSelection, value any) {
	loader := openapi3.NewLoader()
	loader.Context = ctx
	loader.ReadFromURIFunc = func(*openapi3.Loader, *url.URL) ([]byte, error) {
		return nil, errExternalReference
	}
	doc, err := loader.LoadFromData(data)
	if err != nil {
		result.definitionError(err)
		return
	}
	pathItem := doc.Paths.Value(path)
	if pathItem == nil {
		result.definitionError(errInvalidReference)
		return
	}
	operation := pathItem.GetOperation(strings.ToUpper(method))
	if operation == nil {
		result.definitionError(errInvalidReference)
		return
	}
	var content openapi3.Content
	direction := openapi3.VisitAsRequest()
	if result.Side == db.ResponseSide {
		if response := operation.Responses.Value(selection.responseKey); response != nil && response.Value != nil {
			content = response.Value.Content
		}
		direction = openapi3.VisitAsResponse()
	} else if operation.RequestBody != nil && operation.RequestBody.Value != nil {
		content = operation.RequestBody.Value.Content
	}
	media := content[selection.mediaKey]
	if media == nil || media.Schema == nil || media.Schema.Value == nil {
		result.definitionError(errInvalidReference)
		return
	}
	if err := media.Schema.Value.Validate(ctx); err != nil {
		result.definitionError(err)
		return
	}
	err = media.Schema.Value.VisitJSON(value, direction, openapi3.MultiErrors(), openapi3.DisableSchemaErrorDetails())
	if err == nil {
		result.Outcome = "valid"
	} else {
		result.Outcome = "schema_mismatch"
		result.addOpenAPI30Errors(err)
	}
}

type localSchemaLoader struct{}

func (localSchemaLoader) Load(string) (any, error) {
	return nil, errExternalReference
}

func (result *validateContractResult) validateOpenAPI31(root, schema contractNode, value any) {
	if dialect := root.child("jsonSchemaDialect").value; dialect != nil && dialect != openAPI31Dialect && dialect != draft2020Dialect {
		result.Outcome, result.Reason = "unsupported_reference", "unsupported JSON Schema dialect"
		return
	}
	compiler := schema2020.NewCompiler()
	compiler.DefaultDraft(schema2020.Draft2020)
	compiler.UseLoader(localSchemaLoader{})
	// The OpenAPI base dialect adds annotation vocabulary to Draft 2020-12.
	if err := compiler.AddResource(openAPI31Dialect, map[string]any{
		"$id": openAPI31Dialect, "$schema": draft2020Dialect, "$ref": draft2020Dialect,
	}); err != nil {
		result.definitionError(err)
		return
	}
	if err := compiler.AddResource(contractResource, root.value); err != nil {
		result.definitionError(err)
		return
	}
	location := contractResource + (&url.URL{Fragment: jsonPointer(schema.path)}).String()
	compiled, err := compiler.Compile(location)
	if err != nil {
		result.definitionError(err)
		return
	}
	if err := compiled.Validate(value); err != nil {
		var validation *schema2020.ValidationError
		if errors.As(err, &validation) {
			result.Outcome = "schema_mismatch"
			result.addOpenAPI31Errors(validation)
			return
		}
		result.definitionError(err)
		return
	}
	result.Outcome = "valid"
}

func (result *validateContractResult) definitionError(err error) {
	if errors.Is(err, errExternalReference) || strings.Contains(err.Error(), errExternalReference.Error()) {
		result.Outcome, result.Reason = "unsupported_reference", errExternalReference.Error()
		return
	}
	result.Outcome, result.Reason = "invalid_definition", "invalid schema or unresolved reference in the supplied definition"
}

func (result *validateContractResult) addIssue(tokens []string, keyword string) {
	path := jsonPointer(tokens)
	reason := validationReason(keyword)
	if len(result.Issues) >= 50 || result.issueBytes+len(path)+len(reason) > bodyChunkBytes {
		result.OmittedIssues = true
		return
	}
	result.issueBytes += len(path) + len(reason)
	result.Issues = append(result.Issues, validationIssue{Path: path, Reason: reason})
}

func validationReason(keyword string) string {
	switch keyword {
	case "required":
		return "required property is missing"
	case "type":
		return "value has the wrong type"
	case "enum", "const":
		return "value is not allowed by the schema"
	case "additionalProperties", "unevaluatedProperties":
		return "property is not allowed by the schema"
	case "pattern":
		return "value does not match the required pattern"
	case "":
		return "value does not satisfy the schema"
	default:
		return "value does not satisfy " + keyword
	}
}

func (result *validateContractResult) addOpenAPI30Errors(err error) {
	switch problem := err.(type) {
	case openapi3.MultiError:
		for _, cause := range problem {
			result.addOpenAPI30Errors(cause)
		}
	case *openapi3.SchemaError:
		result.addIssue(problem.JSONPointer(), problem.SchemaField)
	default:
		result.addIssue(nil, "")
	}
}

func (result *validateContractResult) addOpenAPI31Errors(err *schema2020.ValidationError) {
	if len(err.Causes) != 0 {
		for _, cause := range err.Causes {
			result.addOpenAPI31Errors(cause)
		}
		return
	}
	if required, ok := err.ErrorKind.(*kind.Required); ok {
		for _, missing := range required.Missing {
			result.addIssue(append(slices.Clone(err.InstanceLocation), missing), "required")
		}
		return
	}
	keyword := ""
	if path := err.ErrorKind.KeywordPath(); len(path) != 0 {
		keyword = path[0]
	}
	result.addIssue(err.InstanceLocation, keyword)
}
