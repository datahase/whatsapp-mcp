package mcp

import (
	"context"
	"errors"
	"time"

	"github.com/datahase/whatsapp-mcp/internal/diagnostics"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func traceTools(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
		start := time.Now()
		id := diagnostics.ID(ctx)
		// Bound cached reads; do not wrap sends in retry or timeout goroutines.
		switch req.Params.Name {
		case "list_accounts", "get_account_status", "list_messages", "list_chats", "search_contacts", "get_message_context":
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
		}
		defer func() {
			category := "ok"
			if recover() != nil {
				category = "panic"
				err = nil
				result = mcp.NewToolResultError("Server request failed. Request ID: " + id + ". For an uncertain send, check get_send_status using the original idempotency key; do not issue a new send.")
			}
			if err != nil {
				category = "handler_error"
				result = mcp.NewToolResultError("Server request failed. Request ID: " + id)
				err = nil
			}
			if ctx.Err() != nil {
				category = "cancelled"
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					category = "deadline"
				}
				result = mcp.NewToolResultError("Request exceeded its time limit or was cancelled. Request ID: " + id + ". Cached reads may be retried. For sends, check get_send_status with the original idempotency key.")
			}
			if result != nil && result.IsError && category == "ok" {
				category = "tool_error"
				if id != "" {
					result.Content = append(result.Content, mcp.NewTextContent("Request ID: "+id))
				}
			}
			diagnostics.Log.Info("mcp_tool", "request_id", id, "tool", req.Params.Name, "outcome", category, "duration_ms", time.Since(start).Milliseconds())
		}()
		return next(ctx, req)
	}
}
