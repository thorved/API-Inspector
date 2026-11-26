package mcpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"api-inspector/backend/internal/db"
	"api-inspector/backend/internal/models"
)

type logQueryParamsInput struct {
	ID    string   `json:"id" jsonschema:"Capture ID from list_logs."`
	Names []string `json:"names,omitempty" jsonschema:"Optional exact, case-sensitive query parameter names."`
}

type logQueryParamsResult struct {
	ID           string              `json:"id"`
	QueryParams  map[string][]string `json:"queryParams"`
	MissingNames []string            `json:"missingNames"`
}

func (tools debuggingTools) getLogQueryParams(ctx context.Context, _ *mcp.CallToolRequest, input logQueryParamsInput) (*mcp.CallToolResult, logQueryParamsResult, error) {
	id := strings.TrimSpace(input.ID)
	if id == "" {
		return nil, logQueryParamsResult{}, errors.New("capture ID is required")
	}
	params, err := tools.store.CaptureQueryParams(ctx, id)
	if err != nil {
		return nil, logQueryParamsResult{}, tools.readError(err)
	}
	result := logQueryParamsResult{ID: id, QueryParams: params, MissingNames: make([]string, 0)}
	if input.Names != nil {
		result.QueryParams = make(map[string][]string)
		seen := make(map[string]bool, len(input.Names))
		for _, name := range input.Names {
			if seen[name] {
				continue
			}
			seen[name] = true
			if values, found := params[name]; found {
				result.QueryParams[name] = values
			} else {
				result.MissingNames = append(result.MissingNames, name)
			}
		}
	}
	return nil, result, nil
}

type logExchangeInput struct {
	ID     string `json:"id" jsonschema:"Capture ID from list_logs."`
	Cursor string `json:"cursor,omitempty" jsonschema:"The nextCursor returned from get_log_exchange for this capture."`
}

type logExchangeResult struct {
	ID            string                   `json:"id"`
	Project       models.TrafficProjectRef `json:"project"`
	CreatedAt     time.Time                `json:"createdAt"`
	DurationMS    int64                    `json:"durationMs"`
	UpstreamError string                   `json:"upstreamError,omitempty"`
	Request       exchangeRequest          `json:"request"`
	Response      exchangeResponse         `json:"response"`
	NextCursor    string                   `json:"nextCursor,omitempty"`
}

type exchangeRequest struct {
	Method        string                `json:"method"`
	URL           string                `json:"url"`
	Path          string                `json:"path"`
	QueryParams   map[string][]string   `json:"queryParams"`
	Headers       map[string][]string   `json:"headers"`
	UploadedFiles []models.UploadedFile `json:"uploadedFiles,omitempty"`
	ContentType   string                `json:"contentType"`
	Body          exchangeBody          `json:"body"`
}

type exchangeResponse struct {
	Captured    bool                `json:"captured"`
	HTTPStatus  *int                `json:"httpStatus,omitempty"`
	Headers     map[string][]string `json:"headers"`
	ContentType string              `json:"contentType"`
	Body        exchangeBody        `json:"body"`
}

type exchangeBody struct {
	bodyPage
	OffsetBytes *int `json:"offsetBytes,omitempty"`
}

const finishedBodyOffset = -1

type exchangeBodyCursor struct {
	Offset      int  `json:"offset"`
	InvalidUTF8 bool `json:"invalidUtf8,omitempty"`
	OmittedTail int  `json:"omittedTail,omitempty"`
}

func (cursor exchangeBodyCursor) validContinuation() bool {
	if cursor.Offset == finishedBodyOffset {
		return cursor.OmittedTail >= 0 && cursor.OmittedTail < utf8.UTFMax &&
			(!cursor.InvalidUTF8 || cursor.OmittedTail == 0)
	}
	return cursor.Offset > 0 && cursor.Offset < math.MaxInt && !cursor.InvalidUTF8 && cursor.OmittedTail == 0
}

type exchangeCursor struct {
	ID       string             `json:"id"`
	Request  exchangeBodyCursor `json:"request"`
	Response exchangeBodyCursor `json:"response"`
}

var errInvalidExchangeCursor = errors.New("invalid exchange cursor for this capture")

func (tools debuggingTools) getLogExchange(ctx context.Context, _ *mcp.CallToolRequest, input logExchangeInput) (*mcp.CallToolResult, logExchangeResult, error) {
	id := strings.TrimSpace(input.ID)
	if id == "" {
		return nil, logExchangeResult{}, errors.New("capture ID is required")
	}
	var cursor exchangeCursor
	if input.Cursor != "" {
		if len(input.Cursor) > 2048 {
			return nil, logExchangeResult{}, errInvalidExchangeCursor
		}
		data, err := base64.RawURLEncoding.DecodeString(input.Cursor)
		if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.ID != id ||
			!cursor.Request.validContinuation() || !cursor.Response.validContinuation() ||
			(cursor.Request.Offset == finishedBodyOffset && cursor.Response.Offset == finishedBodyOffset) {
			return nil, logExchangeResult{}, errInvalidExchangeCursor
		}
	}
	record, err := tools.store.GetCaptureExchange(ctx, id)
	if err != nil {
		return nil, logExchangeResult{}, tools.readError(err)
	}
	request, requestPage, requestNext, err := tools.readExchangeBody(ctx, captureInput{ID: id, Side: db.RequestSide}, cursor.Request)
	if err != nil {
		return nil, logExchangeResult{}, err
	}
	response, responsePage, responseNext, err := tools.readExchangeBody(ctx, captureInput{ID: id, Side: db.ResponseSide}, cursor.Response)
	if err != nil {
		return nil, logExchangeResult{}, err
	}
	result := logExchangeResult{
		ID: record.ID, Project: record.Project, CreatedAt: record.CreatedAt, DurationMS: record.DurationMS, UpstreamError: record.UpstreamError,
		Request: exchangeRequest{
			Method: record.Method, URL: record.URL, Path: record.Path, QueryParams: record.QueryParams,
			Headers: record.RequestHeaders, UploadedFiles: record.UploadedFiles, ContentType: request.ContentType, Body: requestPage,
		},
		Response: exchangeResponse{
			Captured: response.Status != 0, Headers: record.ResponseHeaders, ContentType: response.ContentType, Body: responsePage,
		},
	}
	if result.Response.Captured {
		result.Response.HTTPStatus = &response.Status
	}
	if requestNext.Offset > 0 || responseNext.Offset > 0 {
		data, err := json.Marshal(exchangeCursor{ID: id, Request: requestNext, Response: responseNext})
		if err != nil {
			return nil, logExchangeResult{}, err
		}
		result.NextCursor = base64.RawURLEncoding.EncodeToString(data)
	}
	return nil, result, nil
}

func (tools debuggingTools) readExchangeBody(ctx context.Context, capture captureInput, cursor exchangeBodyCursor) (db.CapturedBody, exchangeBody, exchangeBodyCursor, error) {
	if cursor.Offset == finishedBodyOffset {
		body, err := tools.store.ReadCaptureBody(ctx, capture.ID, capture.Side, 0, 0)
		if err != nil {
			return db.CapturedBody{}, exchangeBody{}, exchangeBodyCursor{}, tools.readError(err)
		}
		page := bodyMetadata(capture.Side, body)
		if cursor.InvalidUTF8 {
			page.CaptureStatus, page.Reason = "unavailable", "invalid_utf8"
		}
		page.OmittedTailBytes = cursor.OmittedTail
		return body, exchangeBody{bodyPage: page}, cursor, nil
	}
	body, page, offset, err := tools.readBodyPage(ctx, capture, cursor.Offset)
	if errors.Is(err, errInvalidBodyCursor) {
		err = errInvalidExchangeCursor
	}
	if err != nil {
		return db.CapturedBody{}, exchangeBody{}, exchangeBodyCursor{}, err
	}
	chunk := exchangeBody{bodyPage: page}
	if page.Text != nil {
		chunk.OffsetBytes = &cursor.Offset
	}
	if offset > 0 {
		return body, chunk, exchangeBodyCursor{Offset: offset}, nil
	}
	next := exchangeBodyCursor{
		Offset: finishedBodyOffset, InvalidUTF8: page.Reason == "invalid_utf8", OmittedTail: page.OmittedTailBytes,
	}
	return body, chunk, next, nil
}
