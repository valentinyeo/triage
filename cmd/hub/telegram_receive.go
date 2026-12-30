package main

import (
	"context"

	"github.com/gotd/td/tg"
)

type telegramEvent struct {
	Chat string
	TS   string
	Kind string
}

func (t *telegramProvider) run(ctx context.Context) {
	t.client.Run(ctx, func(e telegramEvent) {
		if e.Kind != "message" && e.Kind != "reaction" && e.Kind != "read" && e.Kind != "reset" {
			return
		}
		if e.Chat != "" {
			if _, _, err := splitTelegramChat(e.Chat); err != nil {
				return
			}
		}
		t.events.emit(sseEvent{Chat: e.Chat, TS: e.TS, Kind: e.Kind})
	})
	if ctx.Err() == nil {
		t.events.emit(sseEvent{Kind: "reset"})
	}
}

func (c *gotdTelegramClient) event(e telegramEvent) {
	c.mu.Lock()
	emit := c.emit
	c.mu.Unlock()
	if emit != nil {
		emit(e)
	}
}

func (c *gotdTelegramClient) entities(e tg.Entities) {
	users := make([]tg.UserClass, 0, len(e.Users))
	chats := make([]tg.ChatClass, 0, len(e.Chats)+len(e.Channels))
	for _, u := range e.Users {
		users = append(users, u)
	}
	for _, chat := range e.Chats {
		chats = append(chats, chat)
	}
	for _, channel := range e.Channels {
		chats = append(chats, channel)
	}
	c.remember(users, chats)
}

func (c *gotdTelegramClient) receiveMessage(e tg.Entities, raw tg.MessageClass) error {
	c.entities(e)
	switch m := raw.(type) {
	case *tg.Message:
		c.event(telegramEvent{Chat: telegramPeer(m.PeerID), TS: telegramTime(m.Date), Kind: "message"})
	case *tg.MessageService:
		c.event(telegramEvent{Chat: telegramPeer(m.PeerID), TS: telegramTime(m.Date), Kind: "message"})
	}
	return nil
}

func (c *gotdTelegramClient) receive(d tg.UpdateDispatcher) {
	d.OnLoginToken(func(context.Context, tg.Entities, *tg.UpdateLoginToken) error {
		select {
		case c.loginToken <- struct{}{}:
		default:
		}
		return nil
	})
	d.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		return c.receiveMessage(e, u.Message)
	})
	d.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return c.receiveMessage(e, u.Message)
	})
	d.OnEditMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
		return c.receiveMessage(e, u.Message)
	})
	d.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		return c.receiveMessage(e, u.Message)
	})
	d.OnDeleteMessages(func(ctx context.Context, e tg.Entities, u *tg.UpdateDeleteMessages) error {
		if len(u.Messages) > 0 {
			c.entities(e)
			c.event(telegramEvent{Kind: "reset"})
		}
		return nil
	})
	d.OnDeleteChannelMessages(func(ctx context.Context, e tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		if len(u.Messages) > 0 {
			c.entities(e)
			c.event(telegramEvent{Chat: telegramChat("channel", u.ChannelID), Kind: "reset"})
		}
		return nil
	})
	d.OnMessageReactions(func(ctx context.Context, e tg.Entities, u *tg.UpdateMessageReactions) error {
		c.entities(e)
		c.event(telegramEvent{Chat: telegramPeer(u.Peer), Kind: "reaction"})
		return nil
	})
	d.OnReadHistoryInbox(func(ctx context.Context, e tg.Entities, u *tg.UpdateReadHistoryInbox) error {
		c.entities(e)
		c.event(telegramEvent{Chat: telegramPeer(u.Peer), Kind: "read"})
		return nil
	})
	d.OnReadHistoryOutbox(func(ctx context.Context, e tg.Entities, u *tg.UpdateReadHistoryOutbox) error {
		c.entities(e)
		c.event(telegramEvent{Chat: telegramPeer(u.Peer), Kind: "read"})
		return nil
	})
	d.OnReadChannelInbox(func(ctx context.Context, e tg.Entities, u *tg.UpdateReadChannelInbox) error {
		c.entities(e)
		c.event(telegramEvent{Chat: telegramChat("channel", u.ChannelID), Kind: "read"})
		return nil
	})
	d.OnReadChannelOutbox(func(ctx context.Context, e tg.Entities, u *tg.UpdateReadChannelOutbox) error {
		c.entities(e)
		c.event(telegramEvent{Chat: telegramChat("channel", u.ChannelID), Kind: "read"})
		return nil
	})
}
