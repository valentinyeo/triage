package main

import (
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

var errVoiceHistoryUnavailable = errors.New("message history unavailable")

type voicePageReader interface {
	MessagesPage(string, int, string) (whatsapp.MessagePage, error)
}

type voiceSelection struct {
	Messages   []whatsapp.Message
	LastSyncAt *time.Time
}

func selectVoiceMessages(reader voicePageReader, chat string, limit int, direction string) (voiceSelection, error) {
	if chat == "" || limit < 1 || limit > 100 || (direction != "both" && direction != "sent" && direction != "received") {
		return voiceSelection{}, errors.New("invalid voice selection")
	}
	result := voiceSelection{Messages: []whatsapp.Message{}}
	seen := map[string]bool{}
	cursors := map[string]bool{}
	cursor := ""
	for pageNumber := 0; pageNumber < 20; pageNumber++ {
		page, err := reader.MessagesPage(chat, 100, cursor)
		if err != nil {
			if errors.Is(err, whatsapp.ErrMessagePageInvalid) {
				return voiceSelection{}, errors.New("message history metadata invalid")
			}
			return voiceSelection{}, errVoiceHistoryUnavailable
		}
		if pageNumber == 0 {
			result.LastSyncAt = page.LastSyncAt
		}
		for _, m := range page.Messages {
			if m.ChatJID != chat || m.ID == "" || m.Timestamp.IsZero() {
				return voiceSelection{}, errors.New("message identity unavailable")
			}
			if seen[m.ID] {
				return voiceSelection{}, errors.New("duplicate message identity")
			}
			seen[m.ID] = true
			if !strings.EqualFold(m.MediaType, "audio") || m.IsReaction() || m.Revoked || m.DeletedForMe || (direction == "sent" && !m.FromMe) || (direction == "received" && m.FromMe) {
				continue
			}
			result.Messages = append(result.Messages, m)
		}
		if len(result.Messages) >= limit || !page.HasMore {
			sort.SliceStable(result.Messages, func(i, j int) bool { return result.Messages[i].Timestamp.After(result.Messages[j].Timestamp) })
			if len(result.Messages) > limit {
				result.Messages = result.Messages[:limit]
			}
			return result, nil
		}
		if page.NextCursor == "" || cursors[page.NextCursor] {
			return voiceSelection{}, errors.New("message history incomplete")
		}
		cursors[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return voiceSelection{}, errors.New("message history exceeds search limit")
}
