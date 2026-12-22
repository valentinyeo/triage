package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestVoiceArgumentsEncodedNotInterpolated(t *testing.T) {
	hostile := "Fixture ' ; $(Write-Output x) 雪"
	request := laptopVoiceRequest{Account: "personal", Chat: hostile, Messages: []laptopVoiceMessage{{ID: "personal:id", FromMe: true}}}
	cmd, err := voiceLaptopCommand(request)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(request)
	encoded := base64.StdEncoding.EncodeToString(b)
	if strings.Contains(cmd, hostile) || !strings.Contains(cmd, encoded) {
		t.Fatal("input not safely encoded")
	}
}
func TestRejectFormattedPostboxSidecars(t *testing.T) {
	for _, v := range []string{"", "  ", "1. Summary", "1) Summary", "Gist: summary"} {
		s := v
		if usablePostboxRaw(&s) {
			t.Fatalf("formatted sidecar accepted: %q", v)
		}
	}
	raw := "synthetic spoken words"
	if !usablePostboxRaw(&raw) {
		t.Fatal("raw sidecar rejected")
	}
}
