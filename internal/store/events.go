package store

import (
	"context"
	"database/sql"
)

type liveIngestKey struct{}

// LiveIngest marks socket ingestion. History imports and sends use the default.
func LiveIngest(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveIngestKey{}, true)
}
func ingestKind(ctx context.Context) string {
	if ctx.Value(liveIngestKey{}) == true {
		return "live"
	}
	return "history"
}

// SetEventWake installs a nonblocking wakeup, not a delivery callback.
func (s *Store) SetEventWake(f func()) { s.eventMu.Lock(); s.eventWake = f; s.eventMu.Unlock() }
func (s *Store) NotifyEvents() {
	s.eventMu.RLock()
	f := s.eventWake
	s.eventMu.RUnlock()
	if f != nil {
		f()
	}
}

func installEvents(db *sql.DB) error {
	rows, err := db.Query("PRAGMA table_info(messages)")
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var id, nn, pk int
		var name, ty string
		var d any
		if err = rows.Scan(&id, &name, &ty, &nn, &d, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "ingest_kind" {
			found = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !found {
		if _, err = db.Exec("ALTER TABLE messages ADD COLUMN ingest_kind TEXT NOT NULL DEFAULT 'history'"); err != nil {
			return err
		}
	}
	_, err = db.Exec(`
 CREATE TABLE IF NOT EXISTS event_journal(seq INTEGER PRIMARY KEY AUTOINCREMENT,event_id TEXT NOT NULL UNIQUE DEFAULT ('evt_'||lower(hex(randomblob(16)))) ,name TEXT NOT NULL,chat_jid TEXT NOT NULL,message_id TEXT NOT NULL,media_id TEXT NOT NULL DEFAULT '',job_id TEXT NOT NULL DEFAULT '',occurred TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')));
 CREATE INDEX IF NOT EXISTS event_journal_chat ON event_journal(chat_jid,seq);
 CREATE TRIGGER IF NOT EXISTS event_message_new AFTER INSERT ON messages WHEN new.ingest_kind='live' AND new.is_from_me=0 BEGIN
 INSERT INTO event_journal(name,chat_jid,message_id,occurred) VALUES('message.created',new.chat_jid,new.id,COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ',new.timestamp),strftime('%Y-%m-%dT%H:%M:%fZ','now'))); END;
 CREATE TRIGGER IF NOT EXISTS event_message_changed AFTER UPDATE OF content,deleted ON messages WHEN new.ingest_kind IN ('edit','revoke') AND (old.content IS NOT new.content OR old.deleted IS NOT new.deleted) BEGIN
 INSERT INTO event_journal(name,chat_jid,message_id) VALUES(CASE WHEN new.deleted=1 THEN 'message.deleted' ELSE 'message.updated' END,new.chat_jid,new.id); END;
 CREATE TRIGGER IF NOT EXISTS event_transcript AFTER UPDATE OF status ON analysis_jobs WHEN new.task='transcribe' AND new.status='completed' AND old.status!='completed' AND COALESCE(new.source_chat_jid,'')!='' AND COALESCE(new.source_message_id,'')!='' BEGIN
 INSERT INTO event_journal(name,chat_jid,message_id,media_id,job_id) VALUES('transcription.completed',new.source_chat_jid,new.source_message_id,COALESCE(new.source_media_id,''),new.id); END;
 `)
	return err
}
