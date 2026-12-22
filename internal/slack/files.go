package slack

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type File struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Title              string `json:"title,omitempty"`
	Filetype           string `json:"filetype"`
	MimeType           string `json:"mimetype,omitempty"`
	Size               int64  `json:"size,omitempty"`
	URLPrivateDownload string `json:"url_private_download"`
	Permalink          string `json:"permalink,omitempty"`
}

var fileIDPattern = regexp.MustCompile(`^F[A-Z0-9]+$`)

func (c *Client) ParseFilePermalink(link string) (teamID, fileID string, err error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.HasSuffix(u.Hostname(), ".slack.com") || u.Port() != "" {
		return "", "", fmt.Errorf("not a Slack file permalink")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "files" || parts[1] == "" || !fileIDPattern.MatchString(parts[2]) {
		return "", "", fmt.Errorf("not a Slack file permalink")
	}
	teamID, ok := c.cfg.FindTeamByHost(u.Host)
	if !ok {
		return "", "", fmt.Errorf("no workspace for file permalink host")
	}
	return teamID, parts[2], nil
}

func (c *Client) FileInfo(teamID, fileID string) (File, error) {
	if !fileIDPattern.MatchString(fileID) {
		return File{}, fmt.Errorf("invalid Slack file id")
	}
	var r struct {
		File File `json:"file"`
	}
	if err := c.call(teamID, "files.info", url.Values{"file": {fileID}}, &r); err != nil {
		return File{}, fmt.Errorf("files.info failed; check workspace access and files:read scope")
	}
	return r.File, nil
}

func (c *Client) DownloadFile(teamID string, file File, path string) error {
	ws, ok := c.cfg.Workspaces[teamID]
	if !ok {
		return fmt.Errorf("unknown workspace")
	}
	u, err := url.Parse(file.URLPrivateDownload)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("file has no valid private download URL; check files:read scope")
	}
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("cannot create file download request")
	}
	req.Header.Set("Authorization", "Bearer "+ws.XOXC)
	req.Header.Set("Cookie", "d="+c.cfg.Cookie(ws))
	hc := *c.http
	hc.Timeout = 5 * time.Minute
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil {
			return fmt.Errorf("unsafe file download redirect")
		}
		if req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
		}
		return nil
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("file download request failed")
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	prefix, err := reader.Peek(512)
	if err != nil && err != io.EOF {
		return fmt.Errorf("cannot read file download response")
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	sniffed := http.DetectContentType([]byte(strings.TrimSpace(strings.TrimPrefix(string(prefix), "\xef\xbb\xbf"))))
	if strings.Contains(contentType, "text/html") || strings.Contains(contentType, "application/xhtml+xml") || strings.HasPrefix(sniffed, "text/html") {
		return fmt.Errorf("Slack returned HTML instead of a file (login page); token needs files:read scope")
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("file download returned HTTP %d; check workspace access and files:read scope", resp.StatusCode)
	}
	if path == "" {
		path = filepath.Base(file.Name)
		if path == "." || path == string(filepath.Separator) || path == ".." {
			return fmt.Errorf("file has no usable name; specify -o path")
		}
	}
	out, err := os.CreateTemp(filepath.Dir(path), ".triage-slack-file-*")
	if err != nil {
		return fmt.Errorf("create download destination: %w", err)
	}
	defer os.Remove(out.Name())
	_, copyErr := io.Copy(out, reader)
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("file download interrupted")
	}
	if closeErr != nil {
		return fmt.Errorf("close download destination: %w", closeErr)
	}
	if err := os.Rename(out.Name(), path); err != nil {
		return fmt.Errorf("save download: %w", err)
	}
	return nil
}
