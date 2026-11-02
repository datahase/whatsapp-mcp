package store

import (
	"context"
	"testing"
	"time"
)

func TestEventJournalAtomicOriginsAndTranscriptReuse(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if e := s.StoreChat("fixture@g.us", "Synthetic", time.Now().UTC()); e != nil {
		t.Fatal(e)
	}
	count := func(name string) int {
		t.Helper()
		var n int
		if e := s.db.QueryRow("SELECT COUNT(*) FROM event_journal WHERE name=?", name).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	m := Message{ID: "event-source", ChatJID: "fixture@g.us", Sender: "fixture", Content: "synthetic", Timestamp: time.Now().UTC()}
	if e := s.StoreMessage(ctx, m, nil, nil, nil, 0); e != nil {
		t.Fatal(e)
	}
	if count("message.created") != 0 {
		t.Fatal("history import emitted new message")
	}
	m.Content = "historical update"
	if e := s.StoreMessage(ctx, m, nil, nil, nil, 0); e != nil {
		t.Fatal(e)
	}
	if count("message.updated") != 0 {
		t.Fatal("history update triggered review")
	}
	m.ID = "live"
	if e := s.StoreMessage(LiveIngest(ctx), m, nil, nil, nil, 0); e != nil {
		t.Fatal(e)
	}
	s.StoreMessage(LiveIngest(ctx), m, nil, nil, nil, 0)
	if count("message.created") != 1 {
		t.Fatal("duplicate created event")
	}
	m.ID = "sent"
	m.IsFromMe = true
	s.StoreMessage(LiveIngest(ctx), m, nil, nil, nil, 0)
	if count("message.created") != 1 {
		t.Fatal("outbound feedback loop")
	}
	if _, e := s.EditMessage("fixture@g.us", "live", "updated", "fixture", false); e != nil {
		t.Fatal(e)
	}
	if count("message.updated") != 1 {
		t.Fatal("edit missing")
	}
	if _, e := s.RevokeMessage("fixture@g.us", "live", "fixture", false); e != nil {
		t.Fatal(e)
	}
	if count("message.deleted") != 1 {
		t.Fatal("revoke missing")
	}
	now := time.Now().UTC()
	j := &Job{ID: "transcript-event", Task: "transcribe", CacheKey: "cache-fixture", Status: JobQueued, Model: "synthetic", Tier: "paid", SourceChatJID: "fixture@g.us", SourceMessageID: "event-source", SourceMediaID: "media-fixture", RequestJSON: "{}", CreatedAt: now, UpdatedAt: now}
	if e := s.InsertJob(j); e != nil {
		t.Fatal(e)
	}
	if e := s.UpdateJob(j.ID, JobCompleted, `{"transcript":"synthetic"}`, "", true); e != nil {
		t.Fatal(e)
	}
	s.UpdateJob(j.ID, JobCompleted, `{"transcript":"synthetic"}`, "", true)
	if count("transcription.completed") != 1 {
		t.Fatal("completion replay emitted duplicate")
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	_, e = tx.Exec("INSERT INTO messages(id,chat_jid,sender,content,timestamp,is_from_me,ingest_kind) VALUES('rolledback','fixture@g.us','fixture','synthetic',?,0,'live')", now)
	if e != nil {
		t.Fatal(e)
	}
	tx.Rollback()
	if count("message.created") != 1 {
		t.Fatal("rolled-back source emitted event")
	}
}
