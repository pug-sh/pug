package mcp

import (
	"context"
	"encoding/json"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/cimd"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

// eventSender sends an event to pug's own project, about a person or about the organization whose private key was used, and
// never waits for that. *selfanalytics.Sender is one, and a nil one sends nothing.
type eventSender interface {
	Send(ctx context.Context, customerID string, event proto.Message)
	SendForOrg(ctx context.Context, orgID string, event proto.Message)
}

// reportUse sends an event for each tool call and each list of the tools, once the answer is there. Neither holds a call's
// arguments or its answer. A tool that doesn't exist sends nothing, since its name is whatever the assistant wrote.
func reportUse(sender eventSender) gomcp.Middleware {
	exposed := make(map[string]bool)
	for _, d := range toolPolicy {
		if d.exposed() {
			exposed[d.curated] = true
		}
	}
	return func(next gomcp.MethodHandler) gomcp.MethodHandler {
		return func(ctx context.Context, method string, req gomcp.Request) (gomcp.Result, error) {
			start := time.Now()
			res, err := next(ctx, method, req)
			took := time.Since(start)

			who := caller(ctx)
			var event proto.Message
			switch req := req.(type) {
			case *gomcp.CallToolRequest:
				if exposed[req.Params.Name] {
					answer, _ := res.(*gomcp.CallToolResult) // nil when the call failed without one
					event = toolCalled(req, answer, took, who.ClientName)
				}
			case *gomcp.ListToolsRequest:
				if answer, ok := res.(*gomcp.ListToolsResult); ok && err == nil {
					event = toolsListed(req, answer, who.ClientName)
				}
			}
			switch {
			case event == nil:
			case who.Customer != nil:
				sender.Send(ctx, who.Customer.ID, event)
			case who.Project != nil:
				sender.SendForOrg(ctx, who.Project.OrgID, event)
			}
			return res, err
		}
	}
}

// caller is the person whose assistant it is, or the project of the private key it uses.
func caller(ctx context.Context) *rpc.Principal {
	if person, err := rpc.MustGetPrincipalWithCustomer(ctx); err == nil {
		return person
	}
	if key, err := rpc.MustGetPrincipalWithProject(ctx); err == nil {
		return key
	}
	return &rpc.Principal{}
}

func toolCalled(req *gomcp.CallToolRequest, res *gomcp.CallToolResult, took time.Duration, approvedAs string) *commoneventsv1.McpToolCalledProperties {
	event := commoneventsv1.McpToolCalledProperties_builder{
		ToolName:   new(req.Params.Name),
		IsError:    new(res == nil || res.IsError),
		Duration:   durationpb.New(took),
		ServerName: new(serverName),
	}
	if *event.IsError {
		event.ErrorType = new(errorType(res))
	}
	event.ClientName, event.ClientVersion = assistant(req.ClientInfo(), approvedAs)
	return event.Build()
}

func toolsListed(req *gomcp.ListToolsRequest, res *gomcp.ListToolsResult, approvedAs string) *commoneventsv1.McpToolsListedProperties {
	event := commoneventsv1.McpToolsListedProperties_builder{
		ToolCount:  new(int32(len(res.Tools))),
		ServerName: new(serverName),
	}
	event.ClientName, event.ClientVersion = assistant(req.ClientInfo(), approvedAs)
	return event.Build()
}

// errorType is the reason of a failed call, or else its code. Both come from pug's own lists, unlike the message. A call that
// failed with neither had arguments that pug couldn't read.
func errorType(res *gomcp.CallToolResult) string {
	var refusal struct {
		Code    string `json:"code"`
		Details []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	}
	if res != nil && len(res.Content) > 0 {
		if text, ok := res.Content[0].(*gomcp.TextContent); ok {
			_ = json.Unmarshal([]byte(text.Text), &refusal)
		}
	}
	for _, d := range refusal.Details {
		if d.Reason != "" {
			return d.Reason
		}
	}
	if refusal.Code != "" {
		return refusal.Code
	}
	return string(apperr.ReasonInvalidArgument)
}

// assistant returns what the assistant calls itself, or else the name it was approved under, and nil for what is unknown. An
// assistant can write anything there, so this holds it to the rules for the name in an app's document.
func assistant(info *gomcp.Implementation, approvedAs string) (name, version *string) {
	switch {
	case info != nil && cimd.ValidName(info.Name):
		if name = new(info.Name); cimd.ValidName(info.Version) {
			version = new(info.Version)
		}
	case approvedAs != "":
		name = new(approvedAs)
	}
	return name, version
}
