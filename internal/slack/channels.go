package slack

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

type ChannelRef struct {
	Team      string `json:"team"`
	Workspace string `json:"workspace"`
	Channel   string `json:"channel"`
	Name      string `json:"name"`
}

type GmailConfig struct {
	Account string `json:"account"`
	Query   string `json:"query"`
}

type WhatsAppRef struct {
	JID     string `json:"jid"`
	Name    string `json:"name"`
	Account string `json:"account"`
}

type ProjectMapping struct {
	Slack    []ChannelRef  `json:"slack"`
	Gmail    GmailConfig   `json:"gmail,omitempty"`
	WhatsApp []WhatsAppRef `json:"whatsapp,omitempty"`
}

type Mapping struct {
	Projects map[string]ProjectMapping `json:"projects"`
}

func LoadMapping(path string) (*Mapping, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Mapping
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m.Projects == nil {
		m.Projects = map[string]ProjectMapping{}
	}
	return &m, nil
}

func (m *Mapping) Project(name string) (ProjectMapping, bool) {
	p, ok := m.Projects[name]
	return p, ok
}

func (m *Mapping) ProjectNames() []string {
	names := make([]string, 0, len(m.Projects))
	for n := range m.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
