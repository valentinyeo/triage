package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var errVoiceLaptopUnavailable = errors.New("laptop unavailable")

type laptopVoiceRequest struct {
	Account    string               `json:"account"`
	Chat       string               `json:"chat"`
	Messages   []laptopVoiceMessage `json:"messages"`
	Transcribe bool                 `json:"transcribe"`
}
type laptopVoiceMessage struct {
	ID        string `json:"id"`
	FromMe    bool   `json:"from_me"`
	Timestamp string `json:"timestamp"`
	AudioSHA  string `json:"audio_sha256,omitempty"`
}
type laptopVoiceItem struct {
	ID            string  `json:"id"`
	SourceAccount string  `json:"source_account"`
	AudioSHA      string  `json:"audio_sha256"`
	Raw           *string `json:"raw"`
}
type laptopVoiceResponse struct {
	OK    bool              `json:"ok"`
	Items []laptopVoiceItem `json:"items"`
}

const voiceLauncher = `import json,os,subprocess,sys
allowed={'SYSTEMROOT','WINDIR','TEMP','TMP','USERPROFILE','LOCALAPPDATA','APPDATA','PATH','SYSTEMDRIVE','COMSPEC','PATHEXT'}
env={k:v for k,v in os.environ.items() if k.upper() in allowed}
try:
 p=subprocess.run([sys.executable,'-I','-c',"exec(__import__('base64').b64decode('"+sys.argv[2]+"'))",sys.argv[1]],env=env,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=90)
 if p.returncode!=0 or len(p.stdout)>2097152: print('{"ok":false}')
 else: sys.stdout.buffer.write(p.stdout)
except Exception:
 print('{"ok":false}')
`

func voiceLaptopCommand(input laptopVoiceRequest) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	argument := base64.StdEncoding.EncodeToString(raw)
	worker := base64.StdEncoding.EncodeToString([]byte(voiceWorker))
	launcher := base64.StdEncoding.EncodeToString([]byte(voiceLauncher))
	return fmt.Sprintf(`& (Get-Command python.exe -ErrorAction Stop).Source -I -c "exec(__import__('base64').b64decode('%s'))" '%s' '%s'`, launcher, argument, worker), nil
}

func laptopVoices(ctx context.Context, input laptopVoiceRequest) ([]laptopVoiceItem, error) {
	command, err := voiceLaptopCommand(input)
	if err != nil {
		return nil, errors.New("voice request unavailable")
	}
	reqBody, err := json.Marshal(map[string]any{"type": "shell", "payload": map[string]any{"command": command, "timeout": 105}})
	if err != nil {
		return nil, errors.New("voice request unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:8766/command", bytes.NewReader(reqBody))
	if err != nil {
		return nil, errors.New("voice request unavailable")
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 110 * time.Second, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Do(req)
	if err != nil {
		return nil, errVoiceLaptopUnavailable
	}
	defer response.Body.Close()
	b, err := io.ReadAll(io.LimitReader(response.Body, 3*1024*1024))
	if err != nil {
		return nil, errVoiceLaptopUnavailable
	}
	var envelope struct {
		Success bool   `json:"success"`
		Data    string `json:"data"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(b, &envelope) != nil {
		return nil, errors.New("voice metadata unavailable")
	}
	if response.StatusCode != http.StatusOK || !envelope.Success {
		if strings.HasPrefix(envelope.Error, "Windows agent not connected:") || envelope.Error == "Request timeout" {
			return nil, errVoiceLaptopUnavailable
		}
		return nil, errors.New("voice metadata unavailable")
	}
	var out laptopVoiceResponse
	if json.Unmarshal([]byte(envelope.Data), &out) != nil || !out.OK || len(out.Items) != len(input.Messages) {
		return nil, errors.New("voice processing unavailable")
	}
	for i, item := range out.Items {
		if item.ID != input.Messages[i].ID || item.SourceAccount == "" || len(item.AudioSHA) != 64 || (input.Messages[i].AudioSHA != "" && item.AudioSHA != input.Messages[i].AudioSHA) {
			return nil, errors.New("voice identity mismatch")
		}
	}
	return out.Items, nil
}
