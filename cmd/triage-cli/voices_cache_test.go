package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureVoice() cachedVoice {
	return cachedVoice{Identity: voiceIdentity{Provider: "whatsapp", ViewAccount: "personal", SourceAccount: "aaaaaaaaaaaaaaaa", ChatID: "personal:fixture", MessageID: "personal:id", AudioSHA: strings.Repeat("a", 64), Engine: voiceEngine, ModelSHA: voiceModelSHA}, Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Sender: "me", FromMe: true, Text: "synthetic words"}
}
func TestVoiceCacheRequiresExactIdentity(t *testing.T) {
	dir := t.TempDir()
	v := fixtureVoice()
	if err := voiceWriteCache(dir, v); err != nil {
		t.Fatal(err)
	}
	got, err := voiceReadCache(dir, v.Identity)
	if err != nil || got.Text != v.Text {
		t.Fatal("cache hit failed")
	}
	for _, change := range []func(*voiceIdentity){func(i *voiceIdentity) { i.Provider = "slack" }, func(i *voiceIdentity) { i.ViewAccount = "other" }, func(i *voiceIdentity) { i.SourceAccount = "other" }, func(i *voiceIdentity) { i.ChatID = "other" }, func(i *voiceIdentity) { i.MessageID = "other" }, func(i *voiceIdentity) { i.AudioSHA = strings.Repeat("b", 64) }, func(i *voiceIdentity) { i.ModelSHA = strings.Repeat("c", 64) }} {
		id := v.Identity
		change(&id)
		if _, err := voiceReadCache(dir, id); err == nil {
			t.Fatal("wrong identity accepted")
		}
	}
	n, _ := voiceDigest(v.Identity)
	path := filepath.Join(dir, "raw", n+".json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("cache permission")
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := voiceReadCache(dir, v.Identity); err == nil {
		t.Fatal("corrupt cache accepted")
	}
}
func TestVoiceSnapshotNeedsCompletePrivateCache(t *testing.T) {
	dir := t.TempDir()
	v := fixtureVoice()
	s := voiceSnapshot{Name: "Fixture", Account: "personal", ResolvedAccount: "personal", ChatID: "personal:fixture", Direction: "sent", Limit: 5, SavedAt: time.Now(), Voices: []cachedVoice{v}}
	if err := saveVoiceSnapshot(dir, s); err == nil {
		t.Fatal("missing raw cache accepted")
	}
	if err := voiceWriteCache(dir, v); err != nil {
		t.Fatal(err)
	}
	if err := saveVoiceSnapshot(dir, s); err != nil {
		t.Fatal(err)
	}
	got, err := readVoiceSnapshot(dir, "Fixture", "personal", "sent", 5)
	if err != nil || len(got.Voices) != 1 || got.Voices[0].Text != v.Text {
		t.Fatal("snapshot not restored")
	}
}

func TestVoiceCacheConcurrentWritersRemainReadable(t *testing.T) {
	dir := t.TempDir()
	v := fixtureVoice()
	if err := voiceWriteCache(dir, v); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			for n := 0; n < 10; n++ {
				if err := voiceWriteCache(dir, v); err != nil {
					done <- err
					return
				}
				if _, err := voiceReadCache(dir, v.Identity); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
