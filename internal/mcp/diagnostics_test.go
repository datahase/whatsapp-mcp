package mcp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/datahase/whatsapp-mcp/internal/diagnostics"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestToolDiagnosticsRedactFailuresAndContent(t *testing.T) {
	old := diagnostics.Log
	defer func() { diagnostics.Log = old }()
	var log bytes.Buffer
	diagnostics.Log = slog.New(slog.NewJSONHandler(&log, nil))
	req := mcp.CallToolRequest{}
	req.Params.Name = "list_messages"
	req.Params.Arguments = map[string]any{"query": "private-fixture-text"}
	for _, mode := range []string{"panic", "error", "cancelled"} {
		ctx := context.Background()
		if mode == "cancelled" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
		fn := traceTools(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if mode == "panic" {
				panic("secret-fixture")
			}
			return nil, errors.New("secret-fixture")
		})
		result, e := fn(ctx, req)
		if e != nil || result == nil || !result.IsError {
			t.Fatal(mode, result, e)
		}
		for _, c := range result.Content {
			if text, ok := c.(mcp.TextContent); ok && strings.Contains(text.Text, "secret-fixture") {
				t.Fatal("raw exception returned")
			}
		}
	}
	if strings.Contains(log.String(), "secret-fixture") || strings.Contains(log.String(), "private-fixture-text") {
		t.Fatal("sensitive log")
	}
	if !strings.Contains(log.String(), "duration_ms") || !strings.Contains(log.String(), "request_id") {
		t.Fatal("missing trace fields")
	}
}
