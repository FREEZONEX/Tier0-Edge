package mcpserver

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Generated from backend/http/contracts/stream-requests.api and its shared
// OpenAPI generator; never maintain a second hand-written Request DTO.
//
//go:embed stream_request_contract.json
var streamRequestContractJSON []byte

var streamRequestCatalog = func() contractCatalog {
	var value contractCatalog
	if err := json.Unmarshal(streamRequestContractJSON, &value); err != nil {
		panic(err)
	}
	return value
}()

func isStreamRequestOperation(name string) bool {
	return name == "streamRequestDiscover" || name == "streamRequestDescribe" || name == "streamRequestInvoke"
}

func streamRequestToolName(name string) string {
	return "stream_request_" + strings.ToLower(strings.TrimPrefix(name, "streamRequest"))
}

func streamRequestAllowed(ctx context.Context, name string) bool {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasIdentity(subject) || subject.FleetTask != nil || !isStreamRequestOperation(name) {
		return false
	}
	key := "stream.requests.read"
	if name == "streamRequestInvoke" {
		key = "stream.requests.invoke"
	}
	allowed := permission.AllowsResource(subject, key)
	if name != "streamRequestInvoke" && permission.AllowsResource(subject, "stream.requests.manage") {
		allowed = true
	}
	return allowed && (!subject.MCPRestricted || mcpaccess.Has(subject, key))
}

func (s *Service) addStreamRequestTools(server *mcp.Server, subject contextx.Subject) {
	ctx := contextx.WithSubject(context.Background(), subject)
	if s.fleet == nil || s.fleet.SourceStream == nil {
		return
	}
	for _, op := range streamRequestCatalog.Operations {
		if !streamRequestAllowed(ctx, op.Name) {
			continue
		}
		tool := readOnlyTool(streamRequestToolName(op.Name), op.Summary)
		if op.Name == "streamRequestInvoke" {
			tool = operationTool(tool.Name, op.Summary, true)
			tool.Annotations.IdempotentHint = false
		}
		root := inlineCodeSchema(streamRequestCatalog.Schemas[op.Request], streamRequestCatalog.Schemas, map[string]bool{}, 0).(map[string]any)
		if len(op.PathParams) > 0 {
			properties := object(root["properties"])
			properties["requestCode"] = object(streamRequestCatalog.Schemas["PublicStreamRequest"])["properties"].(map[string]any)["code"]
			root["properties"] = properties
			required, _ := root["required"].([]any)
			root["required"] = append(required, "requestCode")
		}
		tool.InputSchema = root
		server.AddTool(tool, func(callCtx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			callCtx = contextx.WithSubject(callCtx, subject)
			if !streamRequestAllowed(callCtx, op.Name) {
				return result(nil, &unsv2.Fault{Code: "STREAM_REQUEST_FORBIDDEN", Message: "Stream Request operation is not authorized"})
			}
			var value any
			var err error
			switch op.Name {
			case "streamRequestDiscover":
				var input struct {
					Search string `json:"search,omitempty"`
					Page   int64  `json:"page,omitempty"`
					Size   int64  `json:"size,omitempty"`
				}
				if err = unsv2.Decode(request.Params.Arguments, &input); err == nil {
					value, err = s.fleet.SourceStream.DiscoverStreamRequests(callCtx, input.Search, input.Page, input.Size)
				}
			case "streamRequestDescribe":
				var input struct {
					Code string `json:"requestCode"`
				}
				if err = unsv2.Decode(request.Params.Arguments, &input); err == nil {
					value, err = s.fleet.SourceStream.DescribeStreamRequest(callCtx, input.Code)
				}
			case "streamRequestInvoke":
				var input struct {
					Code           string          `json:"requestCode"`
					Input          json.RawMessage `json:"input"`
					IdempotencyKey string          `json:"idempotencyKey,omitempty"`
				}
				if err = unsv2.Decode(request.Params.Arguments, &input); err == nil {
					if len(input.Input) == 0 {
						err = repo.ErrInvalidArgument
					} else {
						var payload any
						if err = unsv2.Decode(input.Input, &payload); err == nil {
							value, err = s.fleet.SourceStream.InvokeStreamRequest(callCtx, input.Code, input.IdempotencyKey, payload)
						}
					}
				}
			}
			return result(value, streamRequestFailure(err))
		})
	}
}

func streamRequestFailure(err error) error {
	if err == nil {
		return nil
	}
	var fault *unsv2.Fault
	if errors.As(err, &fault) {
		return fault
	}
	code := "STREAM_REQUEST_INTERNAL_ERROR"
	switch {
	case errors.Is(err, sourcestream.ErrForbidden), errors.Is(err, repo.ErrControlGrant):
		code = "STREAM_REQUEST_FORBIDDEN"
	case errors.Is(err, repo.ErrNotFound):
		code = "STREAM_REQUEST_NOT_FOUND"
	case errors.Is(err, sourcestream.ErrControlInactive):
		code = "STREAM_REQUEST_INACTIVE"
	case errors.Is(err, sourcestream.ErrIdempotencyConflict):
		code = "IDEMPOTENCY_CONFLICT"
	case errors.Is(err, sourcestream.ErrControlInvalidInput), errors.Is(err, repo.ErrInvalidArgument):
		code = "STREAM_REQUEST_INVALID_INPUT"
	case errors.Is(err, sourcestream.ErrControlOutputInvalid):
		code = "STREAM_REQUEST_OUTPUT_INVALID"
	case errors.Is(err, repo.ErrControlRate):
		code = "STREAM_REQUEST_RATE_LIMITED"
	case errors.Is(err, sourcestream.ErrUnknownResult), errors.Is(err, streamexec.ErrTimeout), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		code = "STREAM_REQUEST_RESULT_UNKNOWN"
	case errors.Is(err, sourcestream.ErrUnavailable), errors.Is(err, sourcestream.ErrCredentialKey):
		code = "STREAM_REQUEST_UNAVAILABLE"
	case errors.Is(err, sourcestream.ErrExecutionFailed):
		code = "SOURCE_PROTOCOL_ERROR"
	}
	return &unsv2.Fault{Code: code, Message: "The published Stream Request could not be completed", Repair: "Inspect the current Request contract and retained receipt. Reconcile unknown outcomes before retrying the unchanged input with the same idempotencyKey"}
}
