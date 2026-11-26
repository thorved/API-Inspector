package mcpapi

import (
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"api-inspector/backend/internal/db"
)

const (
	maxCompareChanges = 100
	maxDiffTextBytes  = 16 << 10
)

type compareLogsInput struct {
	BaselineID  string         `json:"baselineId"`
	CandidateID string         `json:"candidateId"`
	Side        db.CaptureSide `json:"side,omitempty" jsonschema:"request or response. Defaults to response."`
}

type comparisonCapture struct {
	ID         string `json:"id"`
	HTTPStatus *int   `json:"httpStatus,omitempty"`
	DurationMS int64  `json:"durationMs"`
}

type queryNameDiff struct {
	Added          []string `json:"added"`
	Removed        []string `json:"removed"`
	OmittedAdded   int      `json:"omittedAdded"`
	OmittedRemoved int      `json:"omittedRemoved"`
}

type jsonFieldChange struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

type jsonBodyDiff struct {
	Outcome         string            `json:"outcome"`
	BaselineStatus  string            `json:"baselineStatus"`
	CandidateStatus string            `json:"candidateStatus"`
	Changes         []jsonFieldChange `json:"changes"`
	OmittedChanges  bool              `json:"omittedChanges"`
	textBytes       int
}

type compareLogsResult struct {
	Side              db.CaptureSide    `json:"side"`
	Baseline          comparisonCapture `json:"baseline"`
	Candidate         comparisonCapture `json:"candidate"`
	HTTPStatusChanged bool              `json:"httpStatusChanged"`
	DurationDeltaMS   int64             `json:"durationDeltaMs"`
	QueryNames        queryNameDiff     `json:"queryNames"`
	Body              jsonBodyDiff      `json:"body"`
}

func (tools debuggingTools) compareLogs(ctx context.Context, _ *mcp.CallToolRequest, input compareLogsInput) (*mcp.CallToolResult, compareLogsResult, error) {
	side := input.Side
	if side == "" {
		side = db.ResponseSide
	}
	baseline, err := (captureInput{ID: input.BaselineID, Side: side}).validate()
	if err != nil {
		return nil, compareLogsResult{}, err
	}
	candidate, err := (captureInput{ID: input.CandidateID, Side: side}).validate()
	if err != nil {
		return nil, compareLogsResult{}, err
	}
	before, a, beforeStatus, err := tools.loadComparison(ctx, baseline)
	if err != nil {
		return nil, compareLogsResult{}, err
	}
	after, b, afterStatus, err := tools.loadComparison(ctx, candidate)
	if err != nil {
		return nil, compareLogsResult{}, err
	}
	beforeNames, err := tools.store.CaptureQueryNames(ctx, baseline.ID)
	if err != nil {
		return nil, compareLogsResult{}, tools.readError(err)
	}
	afterNames, err := tools.store.CaptureQueryNames(ctx, candidate.ID)
	if err != nil {
		return nil, compareLogsResult{}, tools.readError(err)
	}

	added, omittedAdded := nameChanges(beforeNames, afterNames)
	removed, omittedRemoved := nameChanges(afterNames, beforeNames)
	diff := jsonBodyDiff{
		Outcome: "incomplete", BaselineStatus: beforeStatus, CandidateStatus: afterStatus,
		Changes: make([]jsonFieldChange, 0),
	}
	if beforeStatus == "complete" && afterStatus == "complete" {
		diff.compare(nil, a, b)
		diff.Outcome = "same"
		if len(diff.Changes) > 0 || diff.OmittedChanges {
			diff.Outcome = "different"
		}
	}
	return nil, compareLogsResult{
		Side: side, Baseline: comparisonCaptureFrom(before), Candidate: comparisonCaptureFrom(after),
		HTTPStatusChanged: before.Status != after.Status, DurationDeltaMS: after.DurationMS - before.DurationMS,
		QueryNames: queryNameDiff{Added: added, Removed: removed, OmittedAdded: omittedAdded, OmittedRemoved: omittedRemoved},
		Body:       diff,
	}, nil
}

func (tools debuggingTools) loadComparison(ctx context.Context, input captureInput) (db.TrafficLogMetadata, any, string, error) {
	metadata, err := tools.store.GetTrafficLogMetadata(ctx, input.ID)
	if err != nil {
		return db.TrafficLogMetadata{}, nil, "", tools.readError(err)
	}
	_, value, state, err := tools.readJSONBody(ctx, input)
	return metadata.TrafficLogMetadata, value, state, err
}

func comparisonCaptureFrom(metadata db.TrafficLogMetadata) comparisonCapture {
	capture := comparisonCapture{ID: metadata.ID, DurationMS: metadata.DurationMS}
	if metadata.Status != 0 {
		capture.HTTPStatus = &metadata.Status
	}
	return capture
}

func nameChanges(before, after []string) ([]string, int) {
	slices.Sort(before)
	after = slices.Clone(after)
	slices.Sort(after)
	names := make([]string, 0, min(len(after), maxCompareChanges))
	omitted := 0
	size := 0
	for _, name := range slices.Compact(after) {
		if _, exists := slices.BinarySearch(before, name); exists {
			continue
		}
		if len(names) == maxCompareChanges || size+len(name) > maxDiffTextBytes {
			omitted++
			continue
		}
		names = append(names, name)
		size += len(name)
	}
	return names, omitted
}

func (diff *jsonBodyDiff) add(path []string, change string) {
	pointer := jsonPointer(path)
	if len(diff.Changes) == maxCompareChanges || diff.textBytes+len(pointer) > maxDiffTextBytes {
		diff.OmittedChanges = true
		return
	}
	diff.Changes = append(diff.Changes, jsonFieldChange{Path: pointer, Type: change})
	diff.textBytes += len(pointer)
}

func jsonPointer(path []string) string {
	var pointer strings.Builder
	for _, token := range path {
		pointer.WriteByte('/')
		pointer.WriteString(escapeJSONPointer.Replace(token))
	}
	return pointer.String()
}

func (diff *jsonBodyDiff) compare(path []string, before, after any) {
	switch value := before.(type) {
	case map[string]any:
		other, ok := after.(map[string]any)
		if !ok {
			diff.add(path, "type_changed")
			return
		}
		keys := make([]string, 0, len(value)+len(other))
		for key := range value {
			keys = append(keys, key)
		}
		for key := range other {
			if _, exists := value[key]; !exists {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			if diff.OmittedChanges {
				break
			}
			a, existsBefore := value[key]
			b, existsAfter := other[key]
			child := append(path, key)
			switch {
			case !existsBefore:
				diff.add(child, "added")
			case !existsAfter:
				diff.add(child, "removed")
			default:
				diff.compare(child, a, b)
			}
		}
	case []any:
		other, ok := after.([]any)
		if !ok {
			diff.add(path, "type_changed")
			return
		}
		for index := 0; index < max(len(value), len(other)) && !diff.OmittedChanges; index++ {
			child := append(path, strconv.Itoa(index))
			switch {
			case index >= len(value):
				diff.add(child, "added")
			case index >= len(other):
				diff.add(child, "removed")
			default:
				diff.compare(child, value[index], other[index])
			}
		}
	case json.Number:
		compareScalar(diff, path, value, after, equalJSONNumbers)
	case string:
		compareScalar(diff, path, value, after, func(a, b string) bool { return a == b })
	case bool:
		compareScalar(diff, path, value, after, func(a, b bool) bool { return a == b })
	case nil:
		if after != nil {
			diff.add(path, "type_changed")
		}
	}
}

func compareScalar[T any](diff *jsonBodyDiff, path []string, before T, after any, equal func(T, T) bool) {
	if other, ok := after.(T); !ok {
		diff.add(path, "type_changed")
	} else if !equal(before, other) {
		diff.add(path, "changed")
	}
}

func equalJSONNumbers(a, b json.Number) bool {
	if a == b {
		return true
	}
	aDigits, aExponent, aAdjust := decimalParts(string(a))
	bDigits, bExponent, bAdjust := decimalParts(string(b))
	if aDigits != bDigits {
		return false
	}
	if aExponent == bExponent {
		return aAdjust == bAdjust
	}
	// Only the exponents need arithmetic. Expanding 1e1000000 would
	// allocate a million digits just to compare two small tokens.
	aPower, _ := new(big.Int).SetString(aExponent, 10)
	bPower, _ := new(big.Int).SetString(bExponent, 10)
	aPower.Sub(aPower, bPower)
	return aPower.IsInt64() && aPower.Int64() == int64(bAdjust-aAdjust)
}

func decimalParts(number string) (digits, exponent string, adjustment int) {
	exponent = "0"
	if index := strings.IndexAny(number, "eE"); index >= 0 {
		exponent, number = number[index+1:], number[:index]
	}
	negative := number[0] == '-'
	number = strings.TrimPrefix(number, "-")
	if dot := strings.IndexByte(number, '.'); dot >= 0 {
		adjustment = dot + 1 - len(number)
		number = number[:dot] + number[dot+1:]
	}
	number = strings.TrimLeft(number, "0")
	if number == "" {
		return "0", "0", 0
	}
	digits = strings.TrimRight(number, "0")
	adjustment += len(number) - len(digits)
	if negative {
		digits = "-" + digits
	}
	return digits, exponent, adjustment
}
