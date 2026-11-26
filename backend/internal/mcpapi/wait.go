package mcpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"api-inspector/backend/internal/db"
)

type httpRequestContextKey struct{}

type waitForCaptureInput struct {
	ProjectSlug    string `json:"projectSlug,omitempty"`
	Method         string `json:"method,omitempty"`
	Status         string `json:"status,omitempty"`
	PathContains   string `json:"pathContains,omitempty"`
	AfterID        string `json:"afterId,omitempty" jsonschema:"Capture ID to use as the exclusive save-order baseline."`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty" jsonschema:"Default 10 seconds, maximum 30 seconds."`
}

type waitForCaptureResult struct {
	Outcome string                 `json:"outcome"`
	Capture *db.TrafficLogMetadata `json:"capture,omitempty"`
}

func (tools debuggingTools) waitForCapture(ctx context.Context, _ *mcp.CallToolRequest, input waitForCaptureInput) (*mcp.CallToolResult, waitForCaptureResult, error) {
	filters, err := captureFilters(input.ProjectSlug, input.Method, input.Status, input.PathContains)
	if err != nil {
		return nil, waitForCaptureResult{}, err
	}
	seconds := input.TimeoutSeconds
	if seconds < 0 || seconds > 30 {
		return nil, waitForCaptureResult{}, errors.New("timeoutSeconds must be between 1 and 30 seconds")
	}
	if seconds == 0 {
		seconds = 10
	}
	// Older stateless MCP versions detach the HTTP cancellation from the tool.
	// Tie this wait to both contexts so disconnects also release the subscription.
	if httpCtx, ok := ctx.Value(httpRequestContextKey{}).(context.Context); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stopHTTP := context.AfterFunc(httpCtx, cancel)
		defer stopHTTP()
		if httpCtx.Err() != nil {
			cancel()
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	sequence, err := tools.store.CaptureSequence(waitCtx, strings.TrimSpace(input.AfterID))
	if err != nil {
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, waitForCaptureResult{Outcome: "timeout"}, nil
		}
		return nil, waitForCaptureResult{}, tools.readError(err)
	}
	result, err := tools.waitAfterSequence(ctx, waitCtx, sequence, filters)
	return nil, result, err
}

func (tools debuggingTools) waitAfterSequence(ctx, waitCtx context.Context, sequence int64, filters db.TrafficLogMetadataFilters) (waitForCaptureResult, error) {
	events := tools.hub.Register()
	defer tools.hub.Unregister(events)
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()

	for waitCtx.Err() == nil {
		capture, err := tools.store.FirstCaptureAfter(waitCtx, sequence, filters)
		if err == nil {
			return waitForCaptureResult{Outcome: "matched", Capture: &capture}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) && waitCtx.Err() == nil {
			return waitForCaptureResult{}, tools.readError(err)
		}
	waitForEvent:
		for {
			select {
			case <-waitCtx.Done():
				break waitForEvent
			case <-poll.C:
				break waitForEvent
			case message := <-events:
				var event struct{ Type string }
				if json.Unmarshal(message, &event) == nil && event.Type == "traffic.created" {
					break waitForEvent
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return waitForCaptureResult{}, err
	}
	// Give commits since the last wake-up one final SQLite snapshot.
	finalCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	capture, err := tools.store.FirstCaptureAfter(finalCtx, sequence, filters)
	if err == nil {
		return waitForCaptureResult{Outcome: "matched", Capture: &capture}, nil
	}
	if errors.Is(err, sql.ErrNoRows) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		return waitForCaptureResult{Outcome: "timeout"}, nil
	}
	return waitForCaptureResult{}, tools.readError(err)
}
