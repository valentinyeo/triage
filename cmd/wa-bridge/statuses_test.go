package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func statusTestDB(t *testing.T, b *Bridge, account string) *sql.DB {
	t.Helper()
	store := "wacli"
	if account != "personal" {
		store += "-" + account
	}
	db, err := sql.Open("sqlite", filepath.Join(b.storeRoot, store, "wacli.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("testdata/status_messages.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func insertTestStatus(t *testing.T, db *sql.DB, id string, ts int64, fromMe bool, sender string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO status_messages (msg_id, ts, from_me, sender_jid, sender_name, text,
		media_type, media_caption, mime_type, background_color, font, media_key, file_sha256, file_enc_sha256,
		direct_path, filename, file_length) VALUES (?, ?, ?, ?, 'Alice', 'status text', 'image', 'caption',
		'image/jpeg', '#123456', 3, ?, ?, ?, '/private-path', 'private-name.jpg', 42)`,
		id, ts, fromMe, sender, []byte("secret-key"), []byte("plain-hash"), []byte("encrypted-hash"))
	if err != nil {
		t.Fatal(err)
	}
}

func TestStatusesRows(t *testing.T) {
	b, fakes, srv, _ := testBridge(t, nil)
	db := statusTestDB(t, b, "business")
	now := time.Now().Unix()
	insertTestStatus(t, db, "NEW", now-60, true, "alice@s.whatsapp.net")
	insertTestStatus(t, db, "OLD", now-25*60*60, false, "old@s.whatsapp.net")
	insertTestStatus(t, db, "RECENT", now-23*60*60, false, "bob@s.whatsapp.net")
	insertTestStatus(t, db, "FUTURE", now+60*60, false, "future@s.whatsapp.net")
	if _, err := db.Exec(`INSERT INTO status_messages(msg_id, ts, from_me) VALUES ('NULLS', ?, 0)`, now-120); err != nil {
		t.Fatal(err)
	}
	status, body := getJSON(t, srv, readToken, "/v1/statuses?account=business")
	if status != http.StatusOK {
		t.Fatalf("GET = %d %s", status, body)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) != 3 {
		t.Fatalf("rows = %s, error %v", body, err)
	}
	want := map[string]any{
		"msg_id": "NEW", "ts": time.Unix(now-60, 0).UTC().Format(time.RFC3339), "from_me": true,
		"sender_jid": "business:alice@s.whatsapp.net", "sender_name": "Alice", "text": "status text",
		"media_type": "image", "media_caption": "caption", "mime_type": "image/jpeg",
		"background_color": "#123456", "font": float64(3),
	}
	if !reflect.DeepEqual(rows[0], want) {
		t.Fatalf("first row = %#v, want %#v", rows[0], want)
	}
	if rows[1]["msg_id"] != "NULLS" || rows[1]["sender_jid"] != "" || rows[1]["from_me"] != false || rows[2]["msg_id"] != "RECENT" {
		t.Fatalf("ordering/nulls/from_me = %s", body)
	}
	var keys []string
	for key := range want {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, row := range rows {
		var got []string
		for key := range row {
			got = append(got, key)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, keys) {
			t.Fatalf("unexpected row columns: %v", got)
		}
	}
	for _, secret := range []string{"secret-key", "plain-hash", "encrypted-hash", "media_key", "sha256", "private-path", "private-name"} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("response leaked %q", secret)
		}
	}
	if fakes["business"].countCalls("list") != 0 {
		t.Fatal("status list invoked wacli")
	}
}

func TestStatusesLimitsAccountsAndAuth(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	now := time.Now().Unix()
	personal := statusTestDB(t, b, "personal")
	business := statusTestDB(t, b, "business")
	for i := 0; i < 205; i++ {
		insertTestStatus(t, personal, fmt.Sprintf("P%03d", i), now-int64(i)-60, i%2 == 0, "p@s.whatsapp.net")
	}
	insertTestStatus(t, business, "B", now-30, false, "b@s.whatsapp.net")
	for _, tc := range []struct {
		query, first string
		count        int
	}{
		{"?account=personal", "P000", 200},
		{"?account=personal&limit=2", "P000", 2},
		{"?account=personal&limit=999999", "P000", 205},
		{"?account=personal&limit=-1", "P000", 200},
		{"?account=personal&limit=invalid", "P000", 200},
		{"?account=business", "B", 1},
		{"?limit=2", "B", 2},
	} {
		status, body := getJSON(t, srv, readToken, "/v1/statuses"+tc.query)
		var rows []map[string]any
		if status != 200 || json.Unmarshal(body, &rows) != nil || len(rows) != tc.count || rows[0]["msg_id"] != tc.first {
			t.Fatalf("%s = %d %s", tc.query, status, body)
		}
	}
	for _, tc := range []struct {
		token, path string
		status      int
	}{
		{"bad-token", "/v1/statuses?account=personal", 401},
		{readToken, "/v1/statuses?account=missing", 404},
		{readToken, "/v1/statuses?account=..%2Fpersonal", 404},
	} {
		status, body := getJSON(t, srv, tc.token, tc.path)
		if status != tc.status {
			t.Fatalf("%s = %d %s, want %d", tc.path, status, body, tc.status)
		}
	}
	if _, err := os.Stat(filepath.Join(b.storeRoot, "wacli-missing", "wacli.db")); !os.IsNotExist(err) {
		t.Fatalf("missing store created: %v", err)
	}
}

func TestStatusesEmptyAndReadOnly(t *testing.T) {
	b, fakes, srv, _ := testBridge(t, nil)
	db := statusTestDB(t, b, "personal")
	store := filepath.Join(b.storeRoot, "wacli")
	lockPath := filepath.Join(store, "LOCK")
	if err := os.WriteFile(lockPath, []byte("sync owns this lock"), 0o400); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(store, "wacli.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(store, "wacli.db"), 0o400); err != nil {
		t.Fatal(err)
	}
	observed := make(chan error, 1)
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if !strings.Contains(dsn, filepath.ToSlash(store)) {
			return nil
		}
		u, err := url.Parse(dsn)
		if err != nil || u.Query().Get("mode") != "ro" {
			observed <- fmt.Errorf("database not opened with mode=ro: %s", dsn)
			return nil
		}
		_, err = conn.ExecContext(context.Background(), "CREATE TABLE bridge_write_control(id INTEGER)", nil)
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 8 {
			observed <- fmt.Errorf("write did not fail with SQLITE_READONLY: %v", err)
		} else {
			observed <- nil
		}
		return nil
	})
	status, body := getJSON(t, srv, readToken, "/v1/statuses?account=personal")
	if status != 200 || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("empty GET = %d %s", status, body)
	}
	select {
	case err := <-observed:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("status endpoint did not open a read-only SQLite connection")
	}
	after, _ := os.ReadFile(filepath.Join(store, "wacli.db"))
	lock, _ := os.ReadFile(lockPath)
	entries, _ := os.ReadDir(store)
	if !bytes.Equal(before, after) || string(lock) != "sync owns this lock" || len(entries) != 2 {
		t.Fatal("read mutated store bytes, lock, or created sidecars")
	}
	if len(fakes["personal"].calls) != 0 {
		t.Fatal("read invoked wacli")
	}
	if _, err := db.Exec(`INSERT INTO status_messages(msg_id, ts, from_me) VALUES ('CONTROL', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	changed, _ := os.ReadFile(filepath.Join(store, "wacli.db"))
	if bytes.Equal(before, changed) {
		t.Fatal("store mutation negative control did not detect a write")
	}
}

func TestStatusesWALLiveSync(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	db := statusTestDB(t, b, "personal")
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	insertTestStatus(t, db, "COMMITTED", time.Now().Unix()-60, false, "sender@s.whatsapp.net")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO status_messages(msg_id,ts,from_me) VALUES ('UNCOMMITTED', ?, 0)`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	status, body := getJSON(t, srv, readToken, "/v1/statuses?account=personal")
	if status != 200 || !strings.Contains(string(body), "COMMITTED") || strings.Contains(string(body), "UNCOMMITTED") {
		t.Fatalf("live WAL snapshot = %d %s", status, body)
	}
}
