package mcpevents

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/datahase/whatsapp-mcp/internal/accounts"
)

type principalKey struct{}

func WithPrincipal(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, principalKey{}, owner)
}
func Principal(ctx context.Context) string { v, _ := ctx.Value(principalKey{}).(string); return v }
func hash(s string) string                 { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func newID(prefix string) string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

type RPCError struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Data    map[string]string `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return e.Message }
func rpcError(code int, msg, reason string) *RPCError {
	return &RPCError{code, msg, map[string]string{"reason": reason}}
}

type arguments struct {
	Account string `json:"account_id"`
	Chat    string `json:"chat_jid,omitempty"`
}
type request struct {
	Name      string    `json:"name"`
	Arguments arguments `json:"arguments"`
	Delivery  struct {
		Mode   string `json:"mode"`
		URL    string `json:"url"`
		Secret string `json:"secret,omitempty"`
	} `json:"delivery"`
	Cursor *string         `json:"cursor,omitempty"`
	TTL    *int64          `json:"ttlMs,omitempty"`
	MaxAge *int64          `json:"maxAgeMs,omitempty"`
	Meta   json.RawMessage `json:"_meta,omitempty"`
}
type subscription struct {
	ID, Owner, Name, Account, Chat, URL, Secret, OldSecret string
	Expires, RotateUntil, Scan                             int64
	Active                                                 bool
}

// Service owns one dispatcher. Journal reads happen only on commit wakeups,
// startup, subscription changes or pending-delivery retry timers, never inbox polling.
type Service struct {
	db       *sql.DB
	mgr      *accounts.Manager
	active   func(context.Context, string) bool
	client   *http.Client
	mu       sync.Mutex
	verified map[string]int64
	wake     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
}

func Open(dir string, mgr *accounts.Manager, active func(context.Context, string) bool) (*Service, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "events.db")
	// Precreate with owner-only permissions before SQLite opens it.
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	f.Close()
	if e = os.Chmod(path, 0600); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlite3", "file:"+path+"?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on")
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	_, e = db.Exec(`CREATE TABLE IF NOT EXISTS subscriptions(id TEXT PRIMARY KEY,owner TEXT NOT NULL,name TEXT NOT NULL,account TEXT NOT NULL,chat TEXT NOT NULL,url TEXT NOT NULL,secret TEXT NOT NULL,old_secret TEXT NOT NULL DEFAULT '',expires INTEGER NOT NULL,rotate_until INTEGER NOT NULL DEFAULT 0,scan INTEGER NOT NULL,active INTEGER NOT NULL DEFAULT 1);
 CREATE TABLE IF NOT EXISTS deliveries(subscription TEXT NOT NULL,event_id TEXT NOT NULL,seq INTEGER NOT NULL,body BLOB NOT NULL,status TEXT NOT NULL DEFAULT 'pending',attempts INTEGER NOT NULL DEFAULT 0,next_at INTEGER NOT NULL DEFAULT 0,http_status INTEGER NOT NULL DEFAULT 0,reason TEXT NOT NULL DEFAULT '',review_status TEXT NOT NULL DEFAULT 'pending',PRIMARY KEY(subscription,event_id));
 CREATE INDEX IF NOT EXISTS delivery_queue ON deliveries(subscription,seq,status);`)
	if e != nil {
		db.Close()
		return nil, e
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{db: db, mgr: mgr, active: active, client: webhookClient(), verified: map[string]int64{}, wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	mgr.SetEventWake(s.Wake)
	go s.run()
	s.Wake()
	return s, nil
}
func (s *Service) Close() { s.mgr.SetEventWake(nil); s.cancel(); <-s.done; s.db.Close() }
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *Service) authorized(ctx context.Context, owner, account string) bool {
	if owner == "" || !s.active(ctx, owner) {
		return false
	}
	a, e := s.mgr.Get(account)
	if e != nil || a.State() == accounts.StateDisabled {
		return false
	}
	_, e = a.Store()
	return e == nil
}

const subColumns = "id,owner,name,account,chat,url,secret,old_secret,expires,rotate_until,scan,active"

func scanSub(row interface{ Scan(...any) error }) (subscription, error) {
	var v subscription
	e := row.Scan(&v.ID, &v.Owner, &v.Name, &v.Account, &v.Chat, &v.URL, &v.Secret, &v.OldSecret, &v.Expires, &v.RotateUntil, &v.Scan, &v.Active)
	return v, e
}
func (s *Service) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if Principal(ctx) == "" {
		return nil, rpcError(-32024, "Authentication required", "forbidden")
	}
	if method == "events/list" {
		return catalog(), nil
	}
	var p request
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil {
		return nil, rpcError(-32602, "Invalid event parameters", "invalid_arguments")
	}
	if !known(p.Name) || p.Delivery.Mode != "webhook" || p.Arguments.Account == "" {
		return nil, rpcError(-32602, "Expected event name, account_id and webhook delivery", "invalid_arguments")
	}
	owner := Principal(ctx)
	if method != "events/unsubscribe" && !s.authorized(ctx, owner, p.Arguments.Account) {
		return nil, rpcError(-32024, "Account access unavailable", "forbidden")
	}
	if method != "events/unsubscribe" && p.Arguments.Chat != "" {
		a, _ := s.mgr.Get(p.Arguments.Account)
		st, _ := a.Store()
		c, e := st.GetChat(ctx, p.Arguments.Chat, false)
		if e != nil || c == nil {
			return nil, rpcError(-32024, "Chat access unavailable", "forbidden")
		}
	}
	args, _ := json.Marshal(p.Arguments)
	id := "sub_" + hash(owner+"\x00"+p.Delivery.URL+"\x00"+p.Name+"\x00"+string(args))
	s.mu.Lock()
	defer s.mu.Unlock()
	if method == "events/unsubscribe" {
		_, e := s.db.ExecContext(ctx, "UPDATE subscriptions SET active=0,secret='',old_secret='' WHERE id=? AND owner=?", id, owner)
		return map[string]any{}, e
	}
	if method != "events/subscribe" {
		return nil, rpcError(-32601, "Method not found", "unsupported")
	}
	if e := callbackURL(p.Delivery.URL); e != nil {
		return nil, rpcError(-32602, "Public HTTPS callback required", "unsafe_callback")
	}
	if _, e := signingKey(p.Delivery.Secret); e != nil {
		return nil, rpcError(-32602, "Invalid webhook signing secret", "invalid_secret")
	}
	ttl := int64(24 * time.Hour / time.Millisecond)
	if p.TTL != nil {
		if *p.TTL <= 0 {
			return nil, rpcError(-32602, "ttlMs must be positive or null", "invalid_ttl")
		}
		ttl = min(ttl, *p.TTL)
	}
	ttl = max(ttl, 1000)
	if p.MaxAge != nil {
		return nil, rpcError(-32026, "Time-bounded replay is not supported; use the last safe cursor without maxAgeMs", "maxAgeMs_unsupported")
	}
	sub := subscription{ID: id, Owner: owner, Name: p.Name, Account: p.Arguments.Account, Chat: p.Arguments.Chat, URL: p.Delivery.URL, Secret: p.Delivery.Secret, Expires: time.Now().Add(time.Duration(ttl) * time.Millisecond).Unix(), Active: true}
	old, e := scanSub(s.db.QueryRowContext(ctx, "SELECT "+subColumns+" FROM subscriptions WHERE id=?", id))
	exists := e == nil
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	a, _ := s.mgr.Get(sub.Account)
	st, _ := a.Store()
	var latest int64
	if e = st.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM event_journal").Scan(&latest); e != nil {
		return nil, e
	}
	truncated := false
	replay := !exists || !old.Active || old.Expires <= time.Now().Unix()
	if !exists {
		var n int
		if e = s.db.QueryRowContext(ctx, "SELECT count(*) FROM subscriptions WHERE owner=? AND active=1", owner).Scan(&n); e != nil {
			return nil, e
		}
		if n >= 128 {
			return nil, rpcError(-32025, "Subscription limit reached", "subscription_limit")
		}
	}
	sub.Scan = latest
	if exists && !replay {
		sub.Scan = old.Scan
		sub.OldSecret = old.OldSecret
		sub.RotateUntil = old.RotateUntil
		if old.Secret != sub.Secret && old.Secret != "" {
			sub.OldSecret = old.Secret
			sub.RotateUntil = time.Now().Add(5 * time.Minute).Unix()
		}
	}
	if p.Cursor != nil {
		prefix := id + ":"
		v, ok := strings.CutPrefix(*p.Cursor, prefix)
		n, err := strconv.ParseInt(v, 10, 64)
		if !ok || err != nil || n < 0 {
			return nil, rpcError(-32602, "Cursor does not belong to this subscription", "invalid_cursor")
		}
		if replay {
			if n > latest {
				sub.Scan = latest
				truncated = true
			} else {
				sub.Scan = n
			}

		}
	}
	if e = s.verify(ctx, sub); e != nil {
		return nil, e
	}
	if !s.authorized(ctx, owner, sub.Account) {
		return nil, rpcError(-32024, "Account access unavailable", "forbidden")
	}
	sub.Expires = time.Now().Add(time.Duration(ttl) * time.Millisecond).Unix()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(ctx, `INSERT INTO subscriptions(`+subColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,1) ON CONFLICT(id) DO UPDATE SET secret=excluded.secret,old_secret=excluded.old_secret,expires=excluded.expires,rotate_until=excluded.rotate_until,scan=excluded.scan,active=1`, sub.ID, sub.Owner, sub.Name, sub.Account, sub.Chat, sub.URL, sub.Secret, sub.OldSecret, sub.Expires, sub.RotateUntil, sub.Scan)
	if e != nil {
		return nil, e
	}
	if replay {
		// A null cursor starts now; explicit time floors abandon only delivery work,
		// never the underlying source, transcript, media or export.
		if _, e = tx.ExecContext(ctx, "UPDATE deliveries SET status='abandoned',reason='explicit_replay_floor' WHERE subscription=? AND seq<=? AND status='pending'", id, sub.Scan); e != nil {
			return nil, e
		}
		if p.Cursor != nil {
			if _, e = tx.ExecContext(ctx, "UPDATE deliveries SET status='pending',attempts=0,next_at=0 WHERE subscription=? AND seq>? AND status IN ('accepted','abandoned')", id, sub.Scan); e != nil {
				return nil, e
			}
		}
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	var floor int64
	if e = s.db.QueryRowContext(ctx, "SELECT COALESCE(MIN(seq)-1,?) FROM deliveries WHERE subscription=? AND status IN ('pending','failed')", sub.Scan, id).Scan(&floor); e != nil {
		return nil, e
	}
	s.Wake()
	return map[string]any{"id": id, "refreshBefore": time.Unix(sub.Expires, 0).UTC().Format(time.RFC3339), "cursor": fmt.Sprintf("%s:%d", id, min(floor, sub.Scan)), "truncated": truncated}, nil
}
func known(name string) bool {
	return name == "message.created" || name == "message.updated" || name == "message.deleted" || name == "transcription.completed"
}
func catalog() map[string]any {
	events := []any{}
	for _, name := range []string{"message.created", "message.updated", "message.deleted", "transcription.completed"} {
		props := map[string]any{}
		for _, field := range []string{"account_id", "chat_jid", "message_id", "media_id", "job_id"} {
			props[field] = map[string]any{"type": "string"}
		}
		events = append(events, map[string]any{"name": name, "description": map[string]string{"message.created": "A newly persisted incoming message. Excludes history imports, sent messages and receipts.", "message.updated": "A supported explicit message edit changed cached content. Reconcile any earlier review.", "message.deleted": "A supported revoke removed cached content. Reconcile any earlier review.", "transcription.completed": "An explicitly requested transcription is durably complete. Does not trigger transcription."}[name], "delivery": []string{"webhook"}, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"account_id": map[string]string{"type": "string"}, "chat_jid": map[string]string{"type": "string"}}, "required": []string{"account_id"}, "additionalProperties": false}, "payloadSchema": map[string]any{"type": "object", "properties": props, "required": []string{"account_id", "chat_jid", "message_id", "media_id", "job_id"}, "additionalProperties": false}})
	}
	return map[string]any{"events": events}
}
