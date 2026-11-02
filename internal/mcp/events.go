package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"

	"github.com/datahase/whatsapp-mcp/internal/diagnostics"
	"github.com/datahase/whatsapp-mcp/internal/mcpevents"
	"github.com/mark3labs/mcp-go/mcp"
)

// WithEvents adds the draft webhook methods without changing the existing SDK
// tool dispatcher. The pinned SDK does not yet model top-level events.
func (s *Server) WithEvents(e *mcpevents.Service) *Server {
	s.events = e
	t := mcp.NewTool("get_event_delivery_status", mcp.WithDescription("List up to 100 recent event delivery/review states owned by this connection. Webhook accepted is not proof of review or a local archive write."))
	readOnly(&t)
	s.mcp.AddTool(t, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		v, e := s.events.Status(ctx, mcpevents.Principal(ctx))
		if e != nil {
			return errResult(e)
		}
		return jsonResult(v)
	})
	t = mcp.NewTool("acknowledge_event_review", mcp.WithDescription("Record a review checkpoint, without sending WhatsApp messages or writing local files. Use pending_archive while the archive computer is offline."), mcp.WithString("subscription_id", mcp.Required()), mcp.WithString("event_id", mcp.Required()), mcp.WithString("status", mcp.Required(), mcp.Enum("reviewed", "superseded", "duplicate", "pending_archive")))
	mcp.WithIdempotentHintAnnotation(true)(&t)
	s.mcp.AddTool(t, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a struct {
		Subscription string `json:"subscription_id"`
		Event        string `json:"event_id"`
		Status       string `json:"status"`
	}) (*mcp.CallToolResult, error) {
		if e := s.events.Acknowledge(ctx, mcpevents.Principal(ctx), a.Subscription, a.Event, a.Status); e != nil {
			return errResult(e)
		}
		return jsonResult(map[string]string{"status": a.Status})
	}))
	return s
}

type capture struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func (c *capture) Header() http.Header  { return c.header }
func (c *capture) WriteHeader(code int) { c.code = code }
func (c *capture) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.code = 200
	}
	return c.body.Write(b)
}
func (s *Server) eventHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			next.ServeHTTP(w, r)
			return
		}
		body, e := io.ReadAll(io.LimitReader(r.Body, (4<<20)+1))
		if e != nil || len(body) > 4<<20 {
			http.Error(w, "Invalid MCP request body", 400)
			return
		}
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil {
			next.ServeHTTP(w, r)
			return
		}
		if req.Method == "events/list" || req.Method == "events/subscribe" || req.Method == "events/unsubscribe" {
			if mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type")); e != nil || mt != "application/json" {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
			if len(req.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			result, err := s.events.Call(r.Context(), req.Method, req.Params)
			if r.Header.Get("MCP-Protocol-Version") == "2026-07-28" {
				if m, ok := result.(map[string]any); ok {
					m["resultType"] = "complete"
				}
			}
			out := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if err != nil {
				rpc, ok := err.(*mcpevents.RPCError)
				if !ok {
					rpc = &mcpevents.RPCError{Code: -32000, Message: "Event storage unavailable; inspect delivery status and use X-Request-Id for diagnosis", Data: map[string]string{"reason": "event_storage_unavailable"}}
				}
				diagnostics.Log.Warn("mcp_event_request", "request_id", diagnostics.ID(r.Context()), "method", req.Method, "error_code", rpc.Code)
				out["error"] = rpc
			} else {
				diagnostics.Log.Info("mcp_event_request", "request_id", diagnostics.ID(r.Context()), "method", req.Method, "outcome", "ok")
				out["result"] = result
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		if req.Method == "initialize" || req.Method == "server/discover" {
			c := &capture{header: make(http.Header)}
			next.ServeHTTP(c, r)
			var out map[string]any
			if json.Unmarshal(c.body.Bytes(), &out) == nil {
				if result, ok := out["result"].(map[string]any); ok {
					if caps, ok := result["capabilities"].(map[string]any); ok {
						caps["events"] = map[string]any{}
						c.body.Reset()
						_ = json.NewEncoder(&c.body).Encode(out)
					}
				}
			}
			for k, v := range c.header {
				w.Header()[k] = v
			}
			w.Header().Del("Content-Length")
			if c.code != 0 {
				w.WriteHeader(c.code)
			}
			_, _ = w.Write(c.body.Bytes())
			return
		}
		next.ServeHTTP(w, r)
	})
}
