package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestIGSH751AuthenticationRecovers(t *testing.T) {
	for _, stage := range []string{"status", "qr"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
					telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
						return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
							calls++
							switch input.(type) {
							case *tg.UsersGetUsersRequest:
								if calls == 1 {
									if stage == "qr" {
										return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
									}
									return tgerr.New(500, "INTERNAL")
								}
								result.(*tg.UserClassVector).Elems = []tg.UserClass{&tg.User{ID: 1, Self: true}}
								return nil
							case *tg.AuthExportLoginTokenRequest:
								return tgerr.New(500, "INTERNAL")
							default:
								t.Errorf("unexpected authentication RPC %T", input)
								return errors.New("unexpected RPC")
							}
						}
					}),
				}})
				c := &gotdTelegramClient{client: client, changed: make(chan struct{}), peers: map[string]tg.InputPeerClass{}, names: map[string]string{}}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := c.authenticate(ctx); err != nil || c.link.Status != "linked" || calls < 2 {
					t.Fatalf("transient %s error stopped authentication: err=%v status=%q calls=%d", stage, err, c.link.Status, calls)
				}
				before := calls
				cancel()
				if err := c.authenticate(ctx); !errors.Is(err, context.Canceled) || calls != before {
					t.Fatal("canceled authentication retried an RPC")
				}
			})
		})
	}
}

func TestIGSH751PeerFloodSharesChatCooldown(t *testing.T) {
	var calls atomic.Int32
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				if _, ok := input.(*tg.MessagesGetDialogsRequest); !ok {
					t.Errorf("unexpected peer RPC %T", input)
				}
				calls.Add(1)
				return tgerr.New(420, "FLOOD_WAIT_17")
			}
		}),
	}})
	h, _ := newTelegramFixtureHub(t)
	h.telegram.client = &gotdTelegramClient{client: client, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{}, names: map[string]string{}}
	if rows := decodeRows(t, request(h, "GET", "chats", "")); len(rows) != 0 {
		t.Fatal("flooded cold-start chat list is not empty")
	}
	var workers sync.WaitGroup
	for range 8 {
		for _, method := range []string{"history", "send"} {
			workers.Add(1)
			go func() {
				defer workers.Done()
				var w *httptest.ResponseRecorder
				if method == "history" {
					w = request(h, "GET", "messages?chat="+telegramFixtureChat, "")
				} else {
					w = request(h, "POST", "send", `{"chat":"telegram:user:2","text":"fixture"}`)
				}
				if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
					t.Errorf("%s did not share the dialog flood wait: %d", method, w.Code)
				}
			}()
		}
	}
	workers.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("uncached peers bypassed dialog single flight/cooldown: RPCs=%d, want 1", got)
	}
}

func TestIGSH751ChatWaiterKeepsRequestBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
			telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
				return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
					if _, ok := input.(*tg.MessagesGetDialogsRequest); !ok {
						t.Errorf("unexpected dialog RPC %T", input)
						return errors.New("unexpected RPC")
					}
					if calls.Add(1) == 1 {
						close(entered)
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-release:
						result.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{}
						return nil
					}
				}
			}),
		}})
		h, _ := newTelegramFixtureHub(t)
		c := &gotdTelegramClient{client: client, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{}, names: map[string]string{}}
		h.telegram.client = c
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := c.Chats(ctx)
			done <- err
		}()
		<-entered
		start := time.Now()
		h.telegram.chats(context.Background(), nil)
		if elapsed := time.Since(start); elapsed != 5*time.Second || calls.Load() != 1 {
			t.Errorf("chat waiter lost its budget or duplicated the scan: elapsed=%s RPCs=%d", elapsed, calls.Load())
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("chat waiter canceled the shared scan: %v", err)
		}
	})
}

func TestIGSH751ColdStartRetainsPagination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := &tg.MessagesDialogsSlice{Count: 101}
		for id := 1; id <= 100; id++ {
			first.Dialogs = append(first.Dialogs, &tg.Dialog{Peer: &tg.PeerUser{UserID: int64(id + 1)}, TopMessage: id})
			first.Messages = append(first.Messages, &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: int64(id + 1)}, Date: 1704067200})
			first.Users = append(first.Users, &tg.User{ID: int64(id + 1), AccessHash: int64(id)})
		}
		firstPages, resumedOffset := 0, 0
		timedOut := false
		client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
			telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
				return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
					req, ok := input.(*tg.MessagesGetDialogsRequest)
					if !ok {
						t.Errorf("unexpected pagination RPC %T", input)
						return errors.New("unexpected RPC")
					}
					box := result.(*tg.MessagesDialogsBox)
					if req.FolderID == 1 {
						box.Dialogs = &tg.MessagesDialogs{}
						return nil
					}
					if req.OffsetID == 0 {
						firstPages++
						box.Dialogs = first
						return nil
					}
					if !timedOut {
						timedOut = true
						<-ctx.Done()
						return ctx.Err()
					}
					resumedOffset = req.OffsetID
					box.Dialogs = &tg.MessagesDialogs{
						Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 102}, TopMessage: 101}},
						Messages: []tg.MessageClass{&tg.Message{ID: 101, PeerID: &tg.PeerUser{UserID: 102}, Date: 1704067200}},
						Users:    []tg.UserClass{&tg.User{ID: 102}},
					}
					return nil
				}
			}),
		}})
		h, _ := newTelegramFixtureHub(t)
		h.telegram.client = &gotdTelegramClient{client: client, self: 999, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{}, names: map[string]string{}}
		start := time.Now()
		rows := decodeRows(t, request(h, "GET", "chats", ""))
		if len(rows) != 100 || time.Since(start) != 5*time.Second {
			t.Errorf("five-second cold-start request discarded completed pages: rows=%d elapsed=%s", len(rows), time.Since(start))
		}
		rows = decodeRows(t, request(h, "GET", "chats", ""))
		if len(rows) != 101 || firstPages != 1 || resumedOffset != 100 {
			t.Fatalf("chat refresh restarted pagination: rows=%d first_pages=%d offset=%d", len(rows), firstPages, resumedOffset)
		}
	})
}

func TestIGSH751LinkPageDeadline(t *testing.T) {
	for _, route := range []string{"status", "qr.png", "password"} {
		t.Run(route, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
					telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
						return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
							<-ctx.Done()
							return ctx.Err()
						}
					}),
				}})
				h, _ := newTelegramFixtureHub(t)
				c := &gotdTelegramClient{client: client, changed: make(chan struct{})}
				h.telegram.client = c
				path, _ := mintTelegramLinkPage(t, h)
				method, body := "GET", ""
				if route == "password" {
					c.link.Status = "password"
					method, body = "POST", `{"password":"fixture-password"}`
				}
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()
				r := httptest.NewRequest(method, path+"/"+route, strings.NewReader(body)).WithContext(ctx)
				w := httptest.NewRecorder()
				start := time.Now()
				h.ServeHTTP(w, r)
				if elapsed := time.Since(start); elapsed != 20*time.Second || ctx.Err() != nil {
					t.Fatalf("tokenized %s bypassed the link timeout: elapsed=%s parent=%v", route, elapsed, ctx.Err())
				}
				if w.Code != http.StatusBadGateway {
					t.Fatalf("timed-out %s returned %d", route, w.Code)
				}
			})
		})
	}
}

func TestIGSH751AvatarDoesNotBlockOtherChats(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				req, ok := input.(*tg.UsersGetUsersRequest)
				if !ok {
					t.Errorf("unexpected avatar RPC %T", input)
					return errors.New("unexpected RPC")
				}
				id := req.ID[0].(*tg.InputUser).UserID
				if id == 3 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				result.(*tg.UserClassVector).Elems = []tg.UserClass{&tg.User{ID: id, Photo: &tg.UserProfilePhotoEmpty{}}}
				return nil
			}
		}),
	}})
	h, _ := newTelegramFixtureHub(t)
	h.telegram.client = &gotdTelegramClient{client: client, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{
		"telegram:user:3": &tg.InputPeerUser{UserID: 3},
		"telegram:user:4": &tg.InputPeerUser{UserID: 4},
	}}
	h.telegram.avatarIDs = map[string]int64{telegramFixtureChat: 42}
	h.telegram.avatars = map[telegramAvatarKey]telegramAvatar{
		{chat: telegramFixtureChat, photoID: 42}: {data: []byte("cached avatar"), expires: time.Now().Add(24 * time.Hour)},
	}
	slow := make(chan *httptest.ResponseRecorder, 1)
	go func() { slow <- request(h, "GET", "avatar/telegram:user:3", "") }()
	<-entered
	cached, other := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { cached <- request(h, "GET", "avatar/"+telegramFixtureChat, "") }()
	go func() { other <- request(h, "GET", "avatar/telegram:user:4", "") }()
	select {
	case w := <-cached:
		if w.Code != http.StatusOK || w.Body.String() != "cached avatar" {
			t.Errorf("cached avatar response: %d %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Error("slow avatar RPC blocked another chat's cached avatar")
	}
	select {
	case w := <-other:
		if w.Code != http.StatusNotFound {
			t.Errorf("other avatar response: %d", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Error("slow avatar RPC blocked another chat's RPC")
	}
	close(release)
	if w := <-slow; w.Code != http.StatusNotFound {
		t.Errorf("slow avatar response: %d", w.Code)
	}
}
