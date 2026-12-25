package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/qr"
	"github.com/gotd/td/tgerr"
)

type telegramClient interface {
	Run(context.Context, func(telegramEvent)) error
	Link(context.Context) (telegramLink, error)
	Password(context.Context, string) error
	Chats(context.Context) ([]map[string]any, error)
	History(context.Context, string, telegramCursor, int) ([]map[string]any, error)
	Send(context.Context, string, string, int, *telegramFile) (telegramSent, error)
	React(context.Context, string, int, string) error
	Read(context.Context, string, int) error
	ReadState(context.Context, string) (telegramReadState, error)
	Download(context.Context, string, int, io.Writer) (telegramFile, error)
	Avatar(context.Context, string) ([]byte, int64, bool, error)
}

type telegramProvider struct {
	client        telegramClient
	events        *eventHub
	chatsMu       sync.Mutex
	chatRows      []map[string]any
	chatsRetryAt  time.Time
	chatsNow      func() time.Time
	linkPageMu    sync.Mutex
	linkPages     []telegramLinkPage
	linkPagesPath string
	linkPageNow   func() time.Time
	avatarMu      sync.Mutex
	avatarIDs     map[string]int64
	avatars       map[telegramAvatarKey]telegramAvatar
}

type telegramAvatarKey struct {
	chat    string
	photoID int64
}

type telegramAvatar struct {
	data    []byte
	expires time.Time
}

type telegramLink struct {
	Status string `json:"status"`
	URI    string `json:"uri,omitempty"`
}

type telegramCursor struct {
	ID   int
	Date int
}

type telegramFile struct {
	Name string
	MIME string
	Size int64
	Data []byte
}

type telegramSent struct {
	ID int
	TS string
}

type telegramReadState struct {
	ReadOutboxMaxID int
	Members         int
}

func applyTelegramRead(rows []map[string]any, chat string, state telegramReadState) {
	group := !strings.HasPrefix(chat, "telegram:user:")
	for _, row := range rows {
		readers := 0
		fromMe, _ := row["FromMe"].(bool)
		if fromMe && state.ReadOutboxMaxID > 0 {
			if id, err := strconv.Atoi(fmt.Sprint(row["MsgID"])); err == nil && id > 0 && id <= state.ReadOutboxMaxID {
				if group {
					readers = max(state.Members-1, 0)
				} else {
					readers = 1
				}
			}
		}
		row["ReadBy"] = readers
	}
}

type telegramFailure struct {
	retry int
}

func (e *telegramFailure) Error() string { return "Telegram rate limited" }

var errTelegramPassword = errors.New("telegram password invalid")
var errTelegramMediaNotFound = errors.New("Telegram media not found")
var errTelegramUnavailable = errors.New("Telegram unavailable")

func telegramError(w http.ResponseWriter, err error) {
	var flood *telegramFailure
	if errors.As(err, &flood) {
		w.Header().Set("Retry-After", strconv.Itoa(flood.retry))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "telegram rate limited", "retry_after": flood.retry})
		return
	}
	if errors.Is(err, errTelegramPassword) {
		fail(w, http.StatusUnauthorized, "telegram password invalid")
		return
	}
	if errors.Is(err, errTelegramMediaNotFound) {
		fail(w, http.StatusNotFound, "Telegram media not found")
		return
	}
	fail(w, http.StatusBadGateway, "Telegram unavailable")
}

func telegramChat(kind string, id int64) string {
	return "telegram:" + kind + ":" + strconv.FormatInt(id, 10)
}

func splitTelegramChat(chat string) (string, int64, error) {
	parts := strings.Split(chat, ":")
	if len(parts) != 3 || parts[0] != "telegram" || (parts[1] != "user" && parts[1] != "chat" && parts[1] != "channel") {
		return "", 0, errors.New("invalid Telegram chat")
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != parts[2] {
		return "", 0, errors.New("invalid Telegram chat")
	}
	return parts[1], id, nil
}

func telegramMessageID(value string) (int, error) {
	id, err := strconv.ParseInt(value, 10, 32)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
		return 0, errors.New("invalid Telegram message")
	}
	return int(id), nil
}

func telegramBefore(value string) (telegramCursor, error) {
	if value == "" {
		return telegramCursor{}, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, value); err == nil {
		if ts.Unix() <= 0 || ts.Unix() > 1<<31-1 {
			return telegramCursor{}, errors.New("invalid Telegram cursor")
		}
		return telegramCursor{Date: int(ts.Unix())}, nil
	}
	id, timestamp, hasTimestamp := strings.Cut(value, ":")
	if hasTimestamp {
		if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil {
			return telegramCursor{}, errors.New("invalid Telegram cursor")
		}
	}
	n, err := telegramMessageID(id)
	return telegramCursor{ID: n}, err
}

func (t *telegramProvider) chats(ctx context.Context, query url.Values) []map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	t.chatsMu.Lock()
	defer t.chatsMu.Unlock()
	now := time.Now
	if t.chatsNow != nil {
		now = t.chatsNow
	}
	if !now().Before(t.chatsRetryAt) {
		rows, err := t.client.Chats(ctx)
		if err == nil || len(rows) > len(t.chatRows) {
			t.chatRows = rows
		}
		if err != nil {
			class := fmt.Sprintf("%T", err)
			retry := 0
			var flood *telegramFailure
			if errors.As(err, &flood) {
				class, retry = "FLOOD_WAIT", flood.retry
				t.chatsRetryAt = now().Add(time.Duration(retry) * time.Second)
			}
			if rpc, ok := tgerr.As(err); ok {
				class = rpc.Type
			}
			log.Printf("telegram chats err=%s retry_seconds=%d", class, retry)
		}
	}
	filtered := make([]map[string]any, 0, len(t.chatRows))
	for _, row := range t.chatRows {
		archived, _ := row["archived"].(bool)
		unread, _ := row["unread"].(bool)
		if matchesBool(query.Get("archived"), archived) && matchesBool(query.Get("unread"), unread) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

func (t *telegramProvider) linkRoute(w http.ResponseWriter, r *http.Request, path string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	t.linkResponse(w, r.WithContext(ctx), path)
}

func (t *telegramProvider) linkResponse(w http.ResponseWriter, r *http.Request, path string) {
	if path == "telegram/password" {
		if r.Method != http.MethodPost {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		var input struct {
			Password string `json:"password"`
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil || len(body) > 1<<20 || json.Unmarshal(body, &input) != nil || input.Password == "" {
			fail(w, http.StatusBadRequest, "invalid password request")
			return
		}
		if err := t.client.Password(r.Context(), input.Password); err != nil {
			telegramError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, telegramLink{Status: "linked"})
		return
	}
	if r.Method != http.MethodGet {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	link, err := t.client.Link(r.Context())
	if err != nil {
		telegramError(w, err)
		return
	}
	if path == "telegram/link" {
		writeJSON(w, http.StatusOK, link)
		return
	}
	if link.Status != "unlinked" || link.URI == "" {
		fail(w, http.StatusNotFound, "Telegram QR unavailable")
		return
	}
	code, err := qr.Encode(link.URI, qr.M, qr.Auto)
	if err != nil {
		telegramError(w, err)
		return
	}
	side := code.Bounds().Dx() * 6
	code, err = barcode.Scale(code, side, side)
	if err != nil {
		telegramError(w, err)
		return
	}
	img := image.NewRGBA(image.Rect(0, 0, side+48, side+48))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(24, 24, side+24, side+24), code, image.Point{}, draw.Src)
	var data bytes.Buffer
	if png.Encode(&data, img) != nil {
		fail(w, http.StatusBadGateway, "Telegram QR unavailable")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(data.Bytes())
}

func (t *telegramProvider) route(w http.ResponseWriter, r *http.Request, path, chat string, body []byte) {
	if _, _, err := splitTelegramChat(chat); err != nil {
		fail(w, http.StatusBadRequest, "invalid Telegram chat")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if path == "messages" && r.Method == http.MethodGet {
		before, err := telegramBefore(r.URL.Query().Get("before"))
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid Telegram cursor")
			return
		}
		rows, err := t.client.History(ctx, chat, before, queryLimit(r, 80))
		if err != nil {
			telegramError(w, err)
			return
		}
		if rows == nil {
			rows = []map[string]any{}
		}
		state := telegramReadState{}
		if got, err := t.client.ReadState(ctx, chat); err == nil {
			state = got
		} else {
			log.Printf("telegram read state err=%T", err)
		}
		applyTelegramRead(rows, chat, state)
		writeJSON(w, http.StatusOK, rows)
		return
	}
	if strings.HasPrefix(path, "media/") && r.Method == http.MethodGet {
		t.media(w, r, path, chat)
		return
	}
	if path == "avatar/"+chat && r.Method == http.MethodGet {
		t.avatar(w, r.WithContext(ctx), chat)
		return
	}
	if r.Method != http.MethodPost || (path != "send" && path != "react" && path != "mark-read") {
		fail(w, http.StatusBadGateway, "Telegram action unsupported")
		return
	}
	var input slackWrite
	var file *telegramFile
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if path != "send" || r.ParseMultipartForm(64<<20) != nil {
			fail(w, http.StatusBadRequest, "invalid multipart form")
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		input = slackWrite{Chat: chat, Text: r.FormValue("text"), ClientID: r.FormValue("client_id"), ReplyTo: r.FormValue("reply_to")}
		part, header, err := r.FormFile("file")
		if err != nil {
			fail(w, http.StatusBadRequest, "file required")
			return
		}
		defer part.Close()
		data, err := io.ReadAll(io.LimitReader(part, (64<<20)+1))
		if err != nil || len(data) > 64<<20 {
			fail(w, http.StatusBadRequest, "invalid file")
			return
		}
		contentType, _, err := mime.ParseMediaType(header.Header.Get("Content-Type"))
		if err != nil || contentType == "application/octet-stream" {
			contentType = http.DetectContentType(data)
		}
		file = &telegramFile{Name: filepath.Base(header.Filename), MIME: contentType, Size: int64(len(data)), Data: data}
	} else if json.Unmarshal(body, &input) != nil {
		fail(w, http.StatusBadRequest, "invalid json")
		return
	}
	if path == "mark-read" {
		id := 0
		var err error
		if input.MessageID != "" {
			id, err = telegramMessageID(input.MessageID)
		}
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid Telegram message")
			return
		}
		if err := t.client.Read(ctx, chat, id); err != nil {
			telegramError(w, err)
			return
		}
		t.events.emit(sseEvent{Chat: chat, Kind: "read", TS: time.Now().UTC().Format(time.RFC3339Nano)})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if len(input.ClientID) > 128 {
		fail(w, http.StatusBadRequest, "invalid client id")
		return
	}
	result := telegramSent{TS: time.Now().UTC().Format(time.RFC3339Nano)}
	kind := "message"
	if path == "react" {
		id, err := telegramMessageID(input.Msg)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid Telegram message")
			return
		}
		if err := t.client.React(ctx, chat, id, input.Emoji); err != nil {
			telegramError(w, err)
			return
		}
		result.ID, kind = id, "reaction"
	} else {
		if input.Text == "" && file == nil {
			fail(w, http.StatusBadRequest, "message required")
			return
		}
		reply := 0
		var err error
		if input.ReplyTo != "" {
			reply, err = telegramMessageID(input.ReplyTo)
		}
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid Telegram reply")
			return
		}
		result, err = t.client.Send(ctx, chat, input.Text, reply, file)
		if err != nil {
			telegramError(w, err)
			return
		}
		if result.ID <= 0 || result.TS == "" {
			fail(w, http.StatusBadGateway, "Telegram send failed")
			return
		}
	}
	t.events.emit(sseEvent{Chat: chat, TS: result.TS, Kind: kind})
	writeJSON(w, http.StatusOK, sendReply{ClientID: input.ClientID, MsgID: strconv.Itoa(result.ID), TS: result.TS, Status: "sent"})
}

func (t *telegramProvider) media(w http.ResponseWriter, r *http.Request, path, chat string) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 {
		fail(w, http.StatusNotFound, "Telegram media unavailable")
		return
	}
	id, err := telegramMessageID(parts[2])
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid Telegram message")
		return
	}
	f, err := os.CreateTemp("", "hub-telegram-media-*")
	if err != nil {
		telegramError(w, err)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	file, err := t.client.Download(ctx, chat, id, f)
	if err != nil {
		telegramError(w, err)
		return
	}
	contentType, _, err := mime.ParseMediaType(file.MIME)
	if err != nil {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(file.Name)}))
	http.ServeContent(w, r, file.Name, time.Time{}, f)
}

func (t *telegramProvider) avatar(w http.ResponseWriter, r *http.Request, chat string) {
	t.avatarMu.Lock()
	key := telegramAvatarKey{chat: chat, photoID: t.avatarIDs[chat]}
	cached, found := t.avatars[key]
	t.avatarMu.Unlock()
	if !found || !time.Now().Before(cached.expires) {
		data, photoID, ok, err := t.client.Avatar(r.Context(), chat)
		if err != nil {
			telegramError(w, err)
			return
		}
		cached = telegramAvatar{expires: time.Now().Add(24 * time.Hour)}
		if ok {
			cached.data = data
		} else {
			photoID = 0
		}
		t.avatarMu.Lock()
		if t.avatars == nil {
			t.avatars = map[telegramAvatarKey]telegramAvatar{}
			t.avatarIDs = map[string]int64{}
		}
		delete(t.avatars, telegramAvatarKey{chat: chat, photoID: t.avatarIDs[chat]})
		key.photoID = photoID
		t.avatarIDs[chat] = photoID
		t.avatars[key] = cached
		t.avatarMu.Unlock()
	}
	if key.photoID == 0 {
		fail(w, http.StatusNotFound, "no avatar")
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", `"`+strconv.FormatInt(key.photoID, 10)+`"`)
	w.Write(cached.data)
}
