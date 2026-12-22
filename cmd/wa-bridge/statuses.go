package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
	_ "modernc.org/sqlite"
)

type statusRow struct {
	MsgID           string `json:"msg_id"`
	TS              string `json:"ts"`
	FromMe          bool   `json:"from_me"`
	SenderJID       string `json:"sender_jid"`
	SenderName      string `json:"sender_name"`
	Text            string `json:"text"`
	MediaType       string `json:"media_type"`
	MediaCaption    string `json:"media_caption"`
	MimeType        string `json:"mime_type"`
	BackgroundColor string `json:"background_color"`
	Font            int32  `json:"font"`
}

func (b *Bridge) statusDB(ctx context.Context, account string) (*sql.DB, error) {
	store, err := whatsapp.StorePath(b.storeRoot, account)
	if err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(store, "wacli.db"))
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func (b *Bridge) handleStatuses(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), b.timeout)
	defer cancel()
	limit := atoiDefault(r.URL.Query().Get("limit"), 200, 500)
	now := time.Now().Unix()
	rows := make([]statusRow, 0)
	for _, account := range b.requestAccounts(r.URL.Query().Get("account")) {
		db, err := b.statusDB(ctx, account)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "status store unavailable"})
			return
		}
		got, err := listStatuses(ctx, db, account, now-24*60*60, now, limit)
		db.Close()
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "statuses unavailable"})
			return
		}
		rows = append(rows, got...)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].TS == rows[j].TS {
			return rows[i].MsgID > rows[j].MsgID
		}
		return rows[i].TS > rows[j].TS
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	writeJSON(w, http.StatusOK, rows)
}

func listStatuses(ctx context.Context, db *sql.DB, account string, since, until int64, limit int) ([]statusRow, error) {
	rows, err := db.QueryContext(ctx, `SELECT msg_id, ts, from_me,
		COALESCE(sender_jid,''), COALESCE(sender_name,''), COALESCE(text,''),
		COALESCE(media_type,''), COALESCE(media_caption,''), COALESCE(mime_type,''),
		COALESCE(background_color,''), COALESCE(font,0)
		FROM status_messages WHERE ts >= ? AND ts <= ? ORDER BY ts DESC, msg_id DESC LIMIT ?`, since, until, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]statusRow, 0)
	for rows.Next() {
		var row statusRow
		var ts int64
		if err := rows.Scan(&row.MsgID, &ts, &row.FromMe, &row.SenderJID, &row.SenderName, &row.Text,
			&row.MediaType, &row.MediaCaption, &row.MimeType, &row.BackgroundColor, &row.Font); err != nil {
			return nil, err
		}
		row.TS = time.Unix(ts, 0).UTC().Format(time.RFC3339)
		if row.SenderJID != "" {
			row.SenderJID = account + ":" + row.SenderJID
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
