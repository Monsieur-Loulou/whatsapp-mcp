package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

const oldMessageStoreSchema = `
	CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
	CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
		is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB,
		file_enc_sha256 BLOB, file_length INTEGER, PRIMARY KEY (id, chat_jid),
		FOREIGN KEY (chat_jid) REFERENCES chats(jid));
	INSERT INTO chats VALUES ('1@s.whatsapp.net', 'chat', '2026-01-01 00:00:00+00:00');
	INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		VALUES ('OLD', '1@s.whatsapp.net', '1', 'before the upgrade', '2026-01-01 00:00:00+00:00', 0);
`

func liveFlag(t *testing.T, db *sql.DB, id string) int {
	t.Helper()
	var live int
	if err := db.QueryRow("SELECT live FROM messages WHERE id = ?", id).Scan(&live); err != nil {
		t.Fatal(err)
	}
	return live
}

func TestMigrationAddsLiveToAnOlderStoreAndIsIdempotent(t *testing.T) {
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "messages.db")+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(oldMessageStoreSchema); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := db.Exec(messageStoreSchema); err != nil {
			t.Fatal(err)
		}
		if err := migrateMessageStore(db); err != nil {
			t.Fatal(err)
		}
	}
	if got := liveFlag(t, db, "OLD"); got != 0 {
		t.Fatalf("a message stored before the upgrade must not count as live, got %d", got)
	}
}

func TestStoreMessageRecordsWhetherTheMessageIsLive(t *testing.T) {
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "messages.db")+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(messageStoreSchema); err != nil {
		t.Fatal(err)
	}
	store := &MessageStore{db: db}
	defer store.Close()
	if err := store.StoreChat("1@s.whatsapp.net", "chat", time.Now()); err != nil {
		t.Fatal(err)
	}
	for id, live := range map[string]bool{"LIVE": true, "SYNCED": false} {
		if err := store.StoreMessage(id, "1@s.whatsapp.net", "1", "text", time.Now(), false, "", "", "", nil, nil, nil, 0, live); err != nil {
			t.Fatal(err)
		}
	}
	if liveFlag(t, db, "LIVE") != 1 || liveFlag(t, db, "SYNCED") != 0 {
		t.Fatal("live flag not recorded")
	}
}

func TestHistorySyncKeepsAStoredLiveMessage(t *testing.T) {
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "messages.db")+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(messageStoreSchema); err != nil {
		t.Fatal(err)
	}
	store := &MessageStore{db: db}
	defer store.Close()
	if err := store.StoreChat("1@s.whatsapp.net", "chat", time.Now()); err != nil {
		t.Fatal(err)
	}
	var before, after int64
	if err := store.StoreMessage("M", "1@s.whatsapp.net", "1", "live text", time.Now(), false, "", "", "", nil, nil, nil, 0, true); err != nil {
		t.Fatal(err)
	}
	db.QueryRow("SELECT rowid FROM messages WHERE id = 'M'").Scan(&before)
	if err := store.StoreMessage("M", "1@s.whatsapp.net", "1", "history text", time.Now(), false, "", "", "", nil, nil, nil, 0, false); err != nil {
		t.Fatal(err)
	}
	db.QueryRow("SELECT rowid FROM messages WHERE id = 'M'").Scan(&after)
	if liveFlag(t, db, "M") != 1 || before != after {
		t.Fatalf("history sync replaced a live message (rowid %d -> %d)", before, after)
	}
}
