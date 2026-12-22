package whatsapp

import (
	"encoding/json"
	"fmt"
	"strings"
)

func DecodeList(data json.RawMessage, list string) ([]json.RawMessage, error) {
	var required []string
	switch list {
	case "chats":
		required = []string{"jid", "last_message_ts", "unread_count"}
	case "messages":
		required = []string{"MsgID", "ChatJID", "Timestamp"}
	default:
		return nil, fmt.Errorf("unknown wacli list %q", list)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		var wrap map[string]json.RawMessage
		if err := json.Unmarshal(data, &wrap); err != nil {
			return nil, fmt.Errorf("parse %s json: %w", list, err)
		}
		var payload json.RawMessage
		for key, value := range wrap {
			if strings.EqualFold(key, list) {
				payload = value
			}
		}
		if err := json.Unmarshal(payload, &rows); err != nil {
			return nil, fmt.Errorf("parse %s json: %w", list, err)
		}
	}
	for i, row := range rows {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(row, &object); err != nil {
			return nil, fmt.Errorf("parse %s row %d: %w", list, i, err)
		}
		for _, requiredKey := range required {
			found := false
			for key := range object {
				if strings.EqualFold(key, requiredKey) {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("parse %s row %d: missing required key %s", list, i, requiredKey)
			}
		}
	}
	if rows == nil {
		rows = []json.RawMessage{}
	}
	return rows, nil
}
