package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	wamcp "github.com/datahase/whatsapp-mcp/internal/mcp"
	"github.com/datahase/whatsapp-mcp/internal/mcpevents"
)

func TestEventsAdvertisedOnAuthenticatedEndpoint(t *testing.T) {
	_, mgr, dir := newTestServerDir(t)
	events, e := mcpevents.Open(filepath.Join(dir, "service"), mgr, func(_ context.Context, p string) bool { return p == StaticPrincipal(token) })
	if e != nil {
		t.Fatal(e)
	}
	defer events.Close()
	m := wamcp.NewServer(mgr, nil, 1024).WithEvents(events)
	srv := httptest.NewServer(New(Config{Token: token, Manager: mgr, MCP: m.Handler(), DataDir: dir}))
	defer srv.Close()
	init := rpc(t, srv, "initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "synthetic", "version": "1"}})
	result, ok := init["result"].(map[string]any)
	if !ok {
		t.Fatal(init)
	}
	caps := result["capabilities"].(map[string]any)
	if _, ok = caps["events"]; !ok {
		t.Fatal("missing events capability", init)
	}
	list := rpc(t, srv, "events/list", map[string]any{})
	if len(list["result"].(map[string]any)["events"].([]any)) != 4 {
		t.Fatal(list)
	}
	unknown := rpc(t, srv, "events/subscribe", map[string]any{"name": "message.created", "arguments": map[string]string{"account_id": "no-such-account"}, "delivery": map[string]string{"mode": "webhook", "url": "https://callback.example/x"}})
	if unknown["error"].(map[string]any)["code"] != float64(-32024) {
		t.Fatal(unknown)
	}
	response := do(t, "POST", srv.URL+"/mcp", nil, nil)
	if response.StatusCode != 401 || response.Header.Get("X-Request-Id") == "" {
		t.Fatal("missing auth/request ID", response.StatusCode)
	}
	// Cached reads remain usable with an unpaired account and a broken/offline socket.
	for _, name := range []string{"list_accounts", "search_contacts", "list_messages"} {
		args := map[string]any{"account_id": "alpha", "query": "synthetic"}
		v := rpc(t, srv, "tools/call", map[string]any{"name": name, "arguments": args})
		if v["error"] != nil {
			t.Fatal(name, v)
		}
		if v["result"].(map[string]any)["isError"] == true {
			t.Fatal(name, v)
		}
	}
	status := mgr.Statuses()[0]
	if !status.CacheReadable || status.SendsEnabled || status.WhatsAppConnected || status.CacheCoverage != "partial" {
		t.Fatal(status)
	}
}

func TestModernEventDiscovery(t *testing.T) {
	_, mgr, dir := newTestServerDir(t)
	events, e := mcpevents.Open(filepath.Join(dir, "service"), mgr, func(_ context.Context, p string) bool { return p == StaticPrincipal(token) })
	if e != nil {
		t.Fatal(e)
	}
	defer events.Close()
	srv := httptest.NewServer(New(Config{Token: token, Manager: mgr, MCP: wamcp.NewServer(mgr, nil, 1024).WithEvents(events).Handler(), DataDir: dir}))
	defer srv.Close()
	for _, method := range []string{"server/discover", "events/list"} {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}}}})
		h := auth()
		h["Content-Type"] = "application/json"
		h["Accept"] = "application/json, text/event-stream"
		h["Mcp-Protocol-Version"] = "2026-07-28"
		h["Mcp-Method"] = method
		resp := do(t, "POST", srv.URL+"/mcp", bytes.NewReader(raw), h)
		var out map[string]any
		if e = json.NewDecoder(resp.Body).Decode(&out); e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
		result, ok := out["result"].(map[string]any)
		if !ok || result["resultType"] != "complete" {
			t.Fatal(out)
		}
		if method == "server/discover" {
			if _, ok = result["capabilities"].(map[string]any)["events"]; !ok {
				t.Fatal("missing modern capability")
			}
		}
	}
}
