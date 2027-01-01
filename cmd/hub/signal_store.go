package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type signalStore struct{ db *sql.DB }

type signalAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	Path        string `json:"-"`
}

type signalMessage struct {
	Chat        string
	ID          string
	Author      string
	Name        string
	TS          int64
	Text        string
	FromMe      bool
	Unread      bool
	Quote       string
	ReactionTo  string
	Emoji       string
	Attachments []signalAttachment
}

func signalColumn(db *sql.DB, table, column string) bool {
	rows, err := db.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			return false
		}
		if name == column {
			return true
		}
	}
	return false
}

func openSignalStore(path string) (*signalStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Chmod(0600); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := &url.URL{Scheme: "file", Path: path}
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		u.Path = abs
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS signal_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS signal_link_pages (id INTEGER PRIMARY KEY, token TEXT NOT NULL, expires TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS signal_chats (chat TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'direct', members INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS signal_messages (
chat TEXT NOT NULL, id TEXT NOT NULL, author TEXT NOT NULL, ts INTEGER NOT NULL,
from_me INTEGER NOT NULL, unread INTEGER NOT NULL, reaction_to TEXT NOT NULL,
body TEXT NOT NULL, media_path TEXT NOT NULL DEFAULT '', PRIMARY KEY(chat,id));
CREATE TABLE IF NOT EXISTS signal_reaction_state (chat TEXT NOT NULL, author TEXT NOT NULL, target TEXT NOT NULL, ts INTEGER NOT NULL, PRIMARY KEY(chat,author,target));
CREATE TABLE IF NOT EXISTS signal_reads (chat TEXT NOT NULL, ts INTEGER NOT NULL, reader TEXT NOT NULL, PRIMARY KEY(chat,ts,reader));
CREATE INDEX IF NOT EXISTS signal_history ON signal_messages(chat,ts DESC,id DESC);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	if !signalColumn(db, "signal_chats", "members") {
		if _, err := db.Exec("ALTER TABLE signal_chats ADD COLUMN members INTEGER NOT NULL DEFAULT 0"); err != nil {
			db.Close()
			return nil, err
		}
	}
	if _, err := db.Exec(`UPDATE signal_messages SET unread=0
WHERE unread=1 AND EXISTS (
SELECT 1 FROM signal_messages o
WHERE o.chat=signal_messages.chat AND o.from_me=1 AND o.ts>=signal_messages.ts)`); err != nil {
		db.Close()
		return nil, err
	}
	return &signalStore{db: db}, nil
}

func (s *signalStore) linkPages() ([]signalLinkPage, error) {
	rows, err := s.db.Query("SELECT token,expires FROM signal_link_pages ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pages []signalLinkPage
	for rows.Next() {
		var page signalLinkPage
		var expires string
		if err := rows.Scan(&page.Token, &expires); err != nil {
			return nil, err
		}
		page.Expires, err = time.Parse(time.RFC3339Nano, expires)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page)
	}
	return pages, rows.Err()
}

func (s *signalStore) saveLinkPages(pages []signalLinkPage) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM signal_link_pages"); err != nil {
		return err
	}
	for _, page := range pages {
		if _, err := tx.Exec("INSERT INTO signal_link_pages(token,expires) VALUES(?,?)", page.Token, page.Expires.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *signalStore) bind(account string) error {
	if _, err := s.db.Exec("INSERT OR IGNORE INTO signal_meta(key,value) VALUES('account',?)", account); err != nil {
		return err
	}
	var existing string
	if err := s.db.QueryRow("SELECT value FROM signal_meta WHERE key='account'").Scan(&existing); err != nil {
		return err
	}
	if existing != account {
		return errors.New("Signal database belongs to another account")
	}
	return nil
}

func (s *signalStore) name(chat, name, kind string) error {
	_, err := s.db.Exec(`INSERT INTO signal_chats(chat,name,kind) VALUES(?,?,?)
ON CONFLICT(chat) DO UPDATE SET name=CASE WHEN excluded.name='' THEN signal_chats.name ELSE excluded.name END,kind=excluded.kind`, chat, name, kind)
	return err
}

func (s *signalStore) members(chat string, count int) error {
	_, err := s.db.Exec("UPDATE signal_chats SET members=? WHERE chat=?", count, chat)
	return err
}

func (s *signalStore) receipt(ts int64, reader string) (string, bool, error) {
	var chat string
	err := s.db.QueryRow("SELECT chat FROM signal_messages WHERE ts=? AND from_me=1 ORDER BY chat LIMIT 1", ts).Scan(&chat)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	_, err = s.db.Exec("INSERT OR IGNORE INTO signal_reads(chat,ts,reader) VALUES(?,?,?)", chat, ts, reader)
	return chat, err == nil, err
}

func (s *signalStore) readers(chat string) (map[string]int64, error) {
	rows, err := s.db.Query("SELECT reader,MAX(ts) FROM signal_reads WHERE chat=? GROUP BY reader", chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	readers := map[string]int64{}
	for rows.Next() {
		var reader string
		var ts int64
		if err := rows.Scan(&reader, &ts); err != nil {
			return nil, err
		}
		readers[reader] = ts
	}
	return readers, rows.Err()
}

func signalReadBy(readers map[string]int64, ts int64) int {
	count := 0
	for _, at := range readers {
		if at >= ts {
			count++
		}
	}
	return count
}

func (s *signalStore) put(m signalMessage) error {
	kind := "direct"
	if strings.HasPrefix(m.Chat, "signal:group:") {
		kind = "group"
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	mediaPath := ""
	if len(m.Attachments) > 0 {
		mediaPath = m.Attachments[0].Path
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT OR IGNORE INTO signal_chats(chat,kind) VALUES(?,?)", m.Chat, kind); err != nil {
		return err
	}
	if m.FromMe {
		if _, err = tx.Exec("UPDATE signal_messages SET unread=0 WHERE chat=? AND ts<=? AND unread=1", m.Chat, m.TS); err != nil {
			return err
		}
	}
	if m.ReactionTo != "" {
		var latest int64
		err := tx.QueryRow("SELECT ts FROM signal_reaction_state WHERE chat=? AND author=? AND target=?", m.Chat, m.Author, m.ReactionTo).Scan(&latest)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if m.TS < latest {
			return nil
		}
		if _, err = tx.Exec(`INSERT INTO signal_reaction_state(chat,author,target,ts) VALUES(?,?,?,?)
ON CONFLICT(chat,author,target) DO UPDATE SET ts=excluded.ts`, m.Chat, m.Author, m.ReactionTo, m.TS); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM signal_messages WHERE chat=? AND author=? AND reaction_to=?", m.Chat, m.Author, m.ReactionTo); err != nil {
			return err
		}
		if m.Emoji == "" {
			return tx.Commit()
		}
	}
	_, err = tx.Exec(`INSERT INTO signal_messages(chat,id,author,ts,from_me,unread,reaction_to,body,media_path) VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(chat,id) DO UPDATE SET body=excluded.body,media_path=CASE WHEN excluded.media_path='' THEN signal_messages.media_path ELSE excluded.media_path END`, m.Chat, m.ID, m.Author, m.TS, m.FromMe, m.Unread, m.ReactionTo, string(body), mediaPath)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *signalStore) chats(query url.Values) ([]map[string]any, error) {
	rows, err := s.db.Query(`SELECT c.chat,c.name,c.kind,c.members,MAX(m.ts),SUM(CASE WHEN m.unread=1 THEN 1 ELSE 0 END)
FROM signal_chats c JOIN signal_messages m ON m.chat=c.chat GROUP BY c.chat ORDER BY MAX(m.ts) DESC,c.chat`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var chat, name, kind string
		var members, unread int
		var ts int64
		if err := rows.Scan(&chat, &name, &kind, &members, &ts, &unread); err != nil {
			return nil, err
		}
		if !matchesBool(query.Get("archived"), false) || !matchesBool(query.Get("unread"), unread > 0) {
			continue
		}
		if name == "" {
			name = strings.TrimPrefix(chat, "signal:")
		}
		row := map[string]any{"provider": "signal", "jid": chat, "name": name, "kind": kind, "last_message_ts": signalTime(ts), "unread_count": unread, "unread": unread > 0, "archived": false}
		if kind == "group" {
			row["member_count"] = members
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *signalStore) messages(chat, before string, limit int) ([]map[string]any, error) {
	boundary := int64(1<<63 - 1)
	boundaryID := ""
	if before != "" {
		if ts, err := time.Parse(time.RFC3339Nano, before); err == nil {
			boundary = ts.UnixMilli()
		} else {
			id := before
			for cut := range before {
				if before[cut] == ':' {
					if ts, err := time.Parse(time.RFC3339Nano, before[cut+1:]); err == nil {
						boundary = ts.UnixMilli()
						id = before[:cut]
						break
					}
				}
			}
			_, ts, err := splitSignalID(id)
			if err != nil {
				return nil, err
			}
			boundary, boundaryID = ts, id
		}
	}
	readers, err := s.readers(chat)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT m.body,COALESCE(c.name,'') FROM signal_messages m
LEFT JOIN signal_chats c ON c.chat='signal:'||m.author
WHERE m.chat=? AND (m.ts<? OR (m.ts=? AND m.id<?)) ORDER BY m.ts DESC,m.id DESC LIMIT ?`, chat, boundary, boundary, boundaryID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var raw, name string
		if err := rows.Scan(&raw, &name); err != nil {
			return nil, err
		}
		var m signalMessage
		if json.Unmarshal([]byte(raw), &m) != nil {
			return nil, errors.New("Signal history unavailable")
		}
		if name == "" {
			name = m.Name
		}
		if name == "" {
			name = m.Author
		}
		row := map[string]any{"MsgID": m.ID, "ChatJID": chat, "SenderJID": m.Author, "SenderName": name, "Text": m.Text, "DisplayText": m.Text, "Timestamp": signalTime(m.TS), "FromMe": m.FromMe, "ReadBy": 0}
		if m.FromMe {
			row["ReadBy"] = signalReadBy(readers, m.TS)
		}
		if m.Quote != "" {
			row["quoted_msg_id"] = m.Quote
		}
		if m.ReactionTo != "" {
			row["ReactionToID"], row["ReactionEmoji"] = m.ReactionTo, m.Emoji
		}
		if len(m.Attachments) > 0 {
			a := m.Attachments[0]
			mediaType, _, _ := strings.Cut(a.ContentType, "/")
			row["MediaType"], row["MimeType"], row["Filename"], row["MediaSize"] = mediaType, a.ContentType, a.Filename, a.Size
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func signalBoundary(id string) (int64, error) {
	if at, err := time.Parse(time.RFC3339Nano, id); err == nil {
		if ts := at.UnixMilli(); ts > 0 {
			return ts, nil
		}
		return 0, errors.New("invalid Signal message")
	}
	_, ts, err := splitSignalID(strings.TrimPrefix(id, "signal:"))
	return ts, err
}

func (s *signalStore) unread(chat, id string) ([]signalMessage, error) {
	boundary := int64(1<<63 - 1)
	if id != "" {
		err := s.db.QueryRow("SELECT ts FROM signal_messages WHERE chat=? AND id=?", chat, id).Scan(&boundary)
		if errors.Is(err, sql.ErrNoRows) {
			boundary, err = signalBoundary(id)
		}
		if err != nil {
			return nil, err
		}
	}
	rows, err := s.db.Query("SELECT body FROM signal_messages WHERE chat=? AND unread=1 AND ts<=? ORDER BY ts,id", chat, boundary)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []signalMessage
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var m signalMessage
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

func (s *signalStore) read(chat string, ts int64) error {
	_, err := s.db.Exec("UPDATE signal_messages SET unread=0 WHERE chat=? AND ts<=?", chat, ts)
	return err
}

func (s *signalStore) readSyncChat(candidates []string, ts int64) (string, error) {
	seen := map[string]bool{"": true}
	addresses := make([]string, 0, len(candidates))
	for _, address := range candidates {
		if !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
	}
	var chat string
	for _, address := range addresses {
		err := s.db.QueryRow("SELECT chat FROM signal_messages WHERE author=? AND ts=? AND from_me=0 LIMIT 1", address, ts).Scan(&chat)
		if !errors.Is(err, sql.ErrNoRows) {
			return chat, err
		}
	}
	for _, address := range addresses {
		err := s.db.QueryRow("SELECT chat FROM signal_chats WHERE chat=? AND kind='direct' LIMIT 1", signalChat(address)).Scan(&chat)
		if !errors.Is(err, sql.ErrNoRows) {
			return chat, err
		}
	}
	return "", nil
}

func (s *signalProvider) media(w http.ResponseWriter, r *http.Request, path, chat string) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	var raw, local string
	if s.store.db.QueryRow("SELECT body,media_path FROM signal_messages WHERE chat=? AND id=?", chat, parts[2]).Scan(&raw, &local) != nil || local == "" {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	var m signalMessage
	if json.Unmarshal([]byte(raw), &m) != nil || len(m.Attachments) == 0 {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	base := s.attachments
	if strings.HasPrefix(local, s.uploads+string(filepath.Separator)) {
		base = s.uploads
	}
	relative, err := filepath.Rel(base, local)
	if err != nil {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	defer root.Close()
	f, err := root.Open(relative)
	if err != nil {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		fail(w, http.StatusNotFound, "Signal media unavailable")
		return
	}
	contentType, _, err := mime.ParseMediaType(m.Attachments[0].ContentType)
	if err != nil {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(m.Attachments[0].Filename)}))
	http.ServeContent(w, r, m.Attachments[0].Filename, stat.ModTime(), f)
}
