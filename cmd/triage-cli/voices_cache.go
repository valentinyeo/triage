package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const voiceModelSHA = "ed3a0b6b1c0edf879ad9b11b1af5a0e6ab5db9205f891f668f8b0e6c6326e34e"
const voiceEngine = "openai-whisper-20250625"
const postboxRawEngine = "postbox-raw-unknown"

type voiceIdentity struct {
	Provider      string `json:"provider"`
	ViewAccount   string `json:"view_account"`
	SourceAccount string `json:"source_account"`
	ChatID        string `json:"chat_id"`
	MessageID     string `json:"message_id"`
	AudioSHA      string `json:"audio_sha256"`
	Engine        string `json:"engine"`
	ModelSHA      string `json:"model_sha256"`
}

type cachedVoice struct {
	Identity  voiceIdentity `json:"identity"`
	Timestamp time.Time     `json:"timestamp"`
	Sender    string        `json:"sender"`
	FromMe    bool          `json:"from_me"`
	Text      string        `json:"text"`
}

type voiceSnapshot struct {
	Name            string        `json:"name"`
	Account         string        `json:"account"`
	ResolvedAccount string        `json:"resolved_account"`
	ChatID          string        `json:"chat_id"`
	Direction       string        `json:"direction"`
	Limit           int           `json:"limit"`
	AsOf            *time.Time    `json:"as_of"`
	SavedAt         time.Time     `json:"saved_at"`
	Voices          []cachedVoice `json:"voices"`
}

func voiceCacheDir() (string, error) {
	home, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "triage-cli", "voices"), nil
}

func voiceDigest(value any) (string, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), nil
}

func validVoiceIdentity(k voiceIdentity) bool {
	if k.Provider != "whatsapp" || k.ViewAccount == "" || k.SourceAccount == "" || k.ChatID == "" || k.MessageID == "" || !((k.Engine == voiceEngine && k.ModelSHA == voiceModelSHA) || (k.Engine == postboxRawEngine && k.ModelSHA == "unknown")) || len(k.AudioSHA) != 64 {
		return false
	}
	if strings.Contains(k.ViewAccount, ":") || !strings.HasPrefix(k.ChatID, k.ViewAccount+":") || !strings.HasPrefix(k.MessageID, k.ViewAccount+":") || len(k.SourceAccount) != 16 {
		return false
	}
	if _, err := hex.DecodeString(k.SourceAccount); err != nil {
		return false
	}
	_, err := hex.DecodeString(k.AudioSHA)
	return err == nil
}

func voiceReadCache(root string, k voiceIdentity) (cachedVoice, error) {
	if !validVoiceIdentity(k) {
		return cachedVoice{}, errors.New("invalid voice identity")
	}
	name, err := voiceDigest(k)
	if err != nil {
		return cachedVoice{}, err
	}
	b, err := os.ReadFile(filepath.Join(root, "raw", name+".json"))
	if err != nil {
		return cachedVoice{}, err
	}
	if len(b) > 1024*1024 {
		return cachedVoice{}, errors.New("invalid voice cache")
	}
	var r cachedVoice
	if json.Unmarshal(b, &r) != nil || r.Identity != k || r.Timestamp.IsZero() || strings.TrimSpace(r.Text) == "" || !utf8.ValidString(r.Text) || len(r.Text) > 64*1024 {
		return cachedVoice{}, errors.New("invalid voice cache")
	}
	return r, nil
}

func voiceAtomicJSON(path string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".voice-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}

func voiceWriteCache(root string, v cachedVoice) error {
	if !validVoiceIdentity(v.Identity) || v.Timestamp.IsZero() || strings.TrimSpace(v.Text) == "" || !utf8.ValidString(v.Text) || len(v.Text) > 64*1024 {
		return errors.New("invalid voice result")
	}
	name, err := voiceDigest(v.Identity)
	if err != nil {
		return err
	}
	return voiceAtomicJSON(filepath.Join(root, "raw", name+".json"), v)
}

func voiceSnapshotPath(root, name, account, direction string, limit int) (string, error) {
	key, err := voiceDigest([]any{strings.ToLower(strings.TrimSpace(name)), account, direction, limit})
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "snapshots", key+".json"), nil
}

func saveVoiceSnapshot(root string, snapshot voiceSnapshot) error {
	path, err := voiceSnapshotPath(root, snapshot.Name, snapshot.Account, snapshot.Direction, snapshot.Limit)
	if err != nil {
		return err
	}
	if snapshot.ResolvedAccount == "" || snapshot.ChatID == "" {
		return errors.New("invalid snapshot identity")
	}
	for _, v := range snapshot.Voices {
		if v.Identity.ViewAccount != snapshot.ResolvedAccount || v.Identity.ChatID != snapshot.ChatID || !strings.HasPrefix(v.Identity.MessageID, snapshot.ResolvedAccount+":") {
			return errors.New("invalid snapshot identity")
		}
		if _, err := voiceReadCache(root, v.Identity); err != nil {
			return fmt.Errorf("incomplete voice cache")
		}
	}
	return voiceAtomicJSON(path, snapshot)
}

func readVoiceSnapshot(root, name, account, direction string, limit int) (voiceSnapshot, error) {
	path, err := voiceSnapshotPath(root, name, account, direction, limit)
	if err != nil {
		return voiceSnapshot{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return voiceSnapshot{}, err
	}
	if len(b) > 2*1024*1024 {
		return voiceSnapshot{}, errors.New("invalid snapshot")
	}
	var s voiceSnapshot
	if json.Unmarshal(b, &s) != nil || !strings.EqualFold(s.Name, name) || s.Account != account || s.Direction != direction || s.Limit != limit || s.SavedAt.IsZero() || s.ResolvedAccount == "" || s.ChatID == "" || (account != "" && s.ResolvedAccount != account) || s.Voices == nil || len(s.Voices) > limit {
		return voiceSnapshot{}, errors.New("invalid snapshot")
	}
	for i, v := range s.Voices {
		if v.Identity.ViewAccount != s.ResolvedAccount || v.Identity.ChatID != s.ChatID || !strings.HasPrefix(v.Identity.MessageID, s.ResolvedAccount+":") {
			return voiceSnapshot{}, errors.New("invalid snapshot identity")
		}
		r, e := voiceReadCache(root, v.Identity)
		if e != nil || !r.Timestamp.Equal(v.Timestamp) || r.FromMe != v.FromMe || r.Sender != v.Sender {
			return voiceSnapshot{}, errors.New("incomplete voice cache")
		}
		s.Voices[i] = r
	}
	return s, nil
}
