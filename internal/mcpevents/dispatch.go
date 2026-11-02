package mcpevents

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/datahase/whatsapp-mcp/internal/diagnostics"
	"time"
)

func (s *Service) run() {
	defer close(s.done)
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-timer.C:
		}
		next := s.dispatch(s.ctx)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if next > 0 {
			timer.Reset(time.Until(time.Unix(next, 0)))
		}
	}
}
func (s *Service) dispatch(ctx context.Context) int64 {
	rows, e := s.db.QueryContext(ctx, "SELECT "+subColumns+" FROM subscriptions WHERE active=1")
	if e != nil {
		return time.Now().Add(5 * time.Second).Unix()
	}
	var subs []subscription
	for rows.Next() {
		v, e := scanSub(rows)
		if e != nil {
			rows.Close()
			return time.Now().Add(5 * time.Second).Unix()
		}
		subs = append(subs, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return time.Now().Add(5 * time.Second).Unix()
	}
	var next int64
	schedule := func(t int64) {
		if next == 0 || t < next {
			next = t
		}
	}
	for _, candidate := range subs {
		if ctx.Err() != nil {
			return 0
		}
		s.mu.Lock()
		sub, e := scanSub(s.db.QueryRowContext(ctx, "SELECT "+subColumns+" FROM subscriptions WHERE id=? AND active=1", candidate.ID))
		if e != nil {
			s.mu.Unlock()
			continue
		}
		if sub.Expires <= time.Now().Unix() {
			_, _ = s.db.ExecContext(ctx, "UPDATE subscriptions SET active=0,secret='',old_secret='' WHERE id=?", sub.ID)
			s.mu.Unlock()
			continue
		}
		schedule(sub.Expires)
		if sub.OldSecret != "" {
			if sub.RotateUntil <= time.Now().Unix() {
				_, _ = s.db.ExecContext(ctx, "UPDATE subscriptions SET old_secret='',rotate_until=0 WHERE id=?", sub.ID)
				sub.OldSecret = ""
			} else {
				schedule(sub.RotateUntil)
			}
		}
		if !s.authorized(ctx, sub.Owner, sub.Account) {
			// Fail closed without destroying a durable subscription during temporary
			// authorization-store trouble. Pending work can resume after recovery.
			var pending int
			if e = s.db.QueryRowContext(ctx, "SELECT count(*) FROM deliveries WHERE subscription=? AND status='pending'", sub.ID).Scan(&pending); e != nil || pending > 0 {
				schedule(time.Now().Add(30 * time.Second).Unix())
			}
			s.mu.Unlock()
			continue
		}
		if e = s.enqueue(ctx, sub); e != nil {
			schedule(time.Now().Add(5 * time.Second).Unix())
			s.mu.Unlock()
			continue
		}
		var id string
		var body []byte
		var attempts int
		var due int64
		e = s.db.QueryRowContext(ctx, "SELECT event_id,body,attempts,next_at FROM deliveries WHERE subscription=? AND status='pending' ORDER BY seq LIMIT 1", sub.ID).Scan(&id, &body, &attempts, &due)
		if e == sql.ErrNoRows {
			s.mu.Unlock()
			continue
		}
		if e != nil {
			schedule(time.Now().Add(5 * time.Second).Unix())
			s.mu.Unlock()
			continue
		}
		if due > time.Now().Unix() {
			schedule(due)
			s.mu.Unlock()
			continue
		}
		if sub.Expires <= time.Now().Unix() || !s.authorized(ctx, sub.Owner, sub.Account) {
			s.Wake()
			s.mu.Unlock()
			continue
		}
		code, _, _ := s.post(ctx, sub, id, body)
		status, reason := "pending", "callback_transient"
		if code >= 200 && code < 300 {
			status, reason = "accepted", "receipt_only"
		} else if code == 410 || code == 413 || code >= 400 && code < 500 && code != 408 && code != 429 {
			status, reason = "failed", "callback_rejected"
		} else if attempts+1 >= 8 {
			status, reason = "failed", "attempts_exhausted"
		}
		delay := min(int64(3600), int64(2)<<min(attempts, 10))
		due = time.Now().Unix() + delay
		_, e = s.db.ExecContext(ctx, "UPDATE deliveries SET status=?,attempts=attempts+1,next_at=?,http_status=?,reason=? WHERE subscription=? AND event_id=?", status, due, code, reason, sub.ID, id)
		diagnostics.Log.Info("event_delivery", "subscription_id", sub.ID, "event_id", id, "outcome", status, "attempt", attempts+1, "http_status", code, "reason", reason)
		if e != nil {
			schedule(time.Now().Add(5 * time.Second).Unix())
		} else if code == 410 {
			_, _ = s.db.ExecContext(ctx, "UPDATE subscriptions SET active=0,secret='',old_secret='' WHERE id=?", sub.ID)
		} else if status == "pending" {
			schedule(due)
		} else {
			s.Wake()
		}
		s.mu.Unlock()
	}
	return next
}
func (s *Service) enqueue(ctx context.Context, sub subscription) error {
	a, e := s.mgr.Get(sub.Account)
	if e != nil {
		return e
	}
	st, e := a.Store()
	if e != nil {
		return e
	}
	rows, e := st.DB().QueryContext(ctx, "SELECT seq,event_id,name,chat_jid,message_id,media_id,job_id,occurred FROM event_journal WHERE seq>? ORDER BY seq LIMIT 100", sub.Scan)
	if e != nil {
		return e
	}
	type record struct {
		seq                                 int64
		id, name, chat, msg, media, job, ts string
	}
	var records []record
	for rows.Next() {
		var r record
		if e = rows.Scan(&r.seq, &r.id, &r.name, &r.chat, &r.msg, &r.media, &r.job, &r.ts); e != nil {
			rows.Close()
			return e
		}
		records = append(records, r)
	}
	e = rows.Err()
	rows.Close()
	if e != nil || len(records) == 0 {
		return e
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	last := sub.Scan
	for _, r := range records {
		last = r.seq
		if r.name != sub.Name || sub.Chat != "" && sub.Chat != r.chat {
			continue
		}
		// A cursor may advance only past events already accepted by the receiver.
		// At enqueue time the conservative checkpoint is the previous scan floor;
		// refresh repeats can duplicate deliveries but cannot skip pending evidence.
		var floor int64
		if e = tx.QueryRowContext(ctx, "SELECT COALESCE(MIN(seq)-1,?) FROM deliveries WHERE subscription=? AND status IN ('pending','failed')", r.seq-1, sub.ID).Scan(&floor); e != nil {
			return e
		}
		body, _ := json.Marshal(map[string]any{"eventId": r.id, "name": r.name, "timestamp": r.ts, "cursor": fmt.Sprintf("%s:%d", sub.ID, min(floor, r.seq-1)), "data": map[string]string{"account_id": sub.Account, "chat_jid": r.chat, "message_id": r.msg, "media_id": r.media, "job_id": r.job}})
		if _, e = tx.ExecContext(ctx, "INSERT OR IGNORE INTO deliveries(subscription,event_id,seq,body) VALUES(?,?,?,?)", sub.ID, r.id, r.seq, body); e != nil {
			return e
		}
	}
	if _, e = tx.ExecContext(ctx, "UPDATE subscriptions SET scan=? WHERE id=?", last, sub.ID); e != nil {
		return e
	}
	if e = tx.Commit(); e == nil && len(records) == 100 {
		s.Wake()
	}
	return e
}

// Status never returns callback URLs or secrets. Accepted means webhook receipt,
// not review completion or a successful write on a user's offline computer.
func (s *Service) Status(ctx context.Context, owner string) (any, error) {
	if owner == "" || !s.active(ctx, owner) {
		return nil, rpcError(-32024, "Subscription access unavailable", "forbidden")
	}
	rows, e := s.db.QueryContext(ctx, `SELECT s.id,s.account,s.name,s.active,s.expires,d.event_id,d.status,d.attempts,d.http_status,d.reason,d.review_status FROM subscriptions s LEFT JOIN deliveries d ON d.subscription=s.id WHERE s.owner=? ORDER BY d.seq DESC LIMIT 100`, owner)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, account, name string
		var active bool
		var exp int64
		var event, status, reason, review sql.NullString
		var attempts, code sql.NullInt64
		if e = rows.Scan(&id, &account, &name, &active, &exp, &event, &status, &attempts, &code, &reason, &review); e != nil {
			return nil, e
		}
		if !s.authorized(ctx, owner, account) {
			continue
		}
		out = append(out, map[string]any{"subscription_id": id, "account_id": account, "name": name, "active": active, "refresh_before": time.Unix(exp, 0).UTC(), "event_id": event.String, "delivery_status": status.String, "attempts": attempts.Int64, "http_status": code.Int64, "reason": reason.String, "review_status": review.String})
	}
	return map[string]any{"items": out, "limit": 100, "note": "Webhook acceptance is separate from review completion. Pending archive means no local file write has been confirmed."}, rows.Err()
}
func (s *Service) Acknowledge(ctx context.Context, owner, id, event, status string) error {
	switch status {
	case "reviewed", "superseded", "duplicate", "pending_archive":
	default:
		return rpcError(-32602, "Invalid review status", "invalid_status")
	}
	var account string
	if e := s.db.QueryRowContext(ctx, "SELECT account FROM subscriptions WHERE id=? AND owner=?", id, owner).Scan(&account); e != nil || !s.authorized(ctx, owner, account) {
		return rpcError(-32024, "Subscription access unavailable", "forbidden")
	}
	r, e := s.db.ExecContext(ctx, "UPDATE deliveries SET review_status=? WHERE subscription=? AND event_id=?", status, id, event)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return rpcError(-32602, "Unknown event", "not_found")
	}
	return nil
}
