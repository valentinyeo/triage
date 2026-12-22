//go:build windows

package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

const (
	waCall                 = ".local/bin/wa-call"
	createNoWindow         = 0x08000000
	createBreakawayFromJob = 0x01000000
	createDetachedProcess  = 0x00000008
	createNewProcessGroup  = 0x00000200
	mirrorAgeMinutes       = 14 * 24 * 60
)

var (
	host    = os.Getenv("WACLI_REMOTE_HOST")
	avatars = filepath.Join(wacliDir, "remote-avatars")
)

func ssh(remote string) *exec.Cmd {
	c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH", "ssh.exe"),
		"-o", "ConnectTimeout=10", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2",
		"-i", filepath.Join(home, ".ssh", "claude_vps"), host, remote)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return c
}

func fail(err string) int {
	b, _ := json.Marshal(map[string]any{"success": false, "data": nil, "error": err})
	os.Stdout.Write(append(b, '\n'))
	return 1
}

func avatar(jid string) (string, bool) {
	if !safeRel.MatchString(jid) || strings.ContainsAny(jid, "/\\") || strings.HasPrefix(jid, ".") {
		return "", true
	}
	p := filepath.Join(avatars, jid+".jpg")
	if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) < 7*24*time.Hour {
		if st.Size() == 0 {
			return "", true
		}
		return "file:///" + filepath.ToSlash(p), true
	}
	key := bridgeKey()
	if key == "" {
		return "", true
	}
	req, _ := http.NewRequest("GET", bridge+"/v1/avatar/"+account+"/"+url.PathEscape(jid), nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || (resp.StatusCode != 200 && resp.StatusCode != 404) {
		return "", false
	}
	if resp.StatusCode == 404 {
		body = nil
	}
	if os.MkdirAll(avatars, 0o755) != nil || os.WriteFile(p, body, 0o644) != nil || len(body) == 0 {
		return "", true
	}
	return "file:///" + filepath.ToSlash(p), true
}

var exts = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "video/mp4": ".mp4", "audio/ogg": ".ogg", "application/ogg": ".ogg", "audio/mpeg": ".mp3", "application/pdf": ".pdf"}

func download(chat, id string) int {
	if localPath("", chat, id) != "" {
		return emit(map[string]any{})
	}
	key := bridgeKey()
	u := bridge + "/v1/media/" + account + "/" + url.PathEscape(chat) + "/" + url.PathEscape(id)
	for i := 0; i < 50; i++ {
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			return fail("media: " + err.Error())
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 202 {
			time.Sleep(2 * time.Second)
			continue
		}
		if err != nil || resp.StatusCode != 200 || len(body) == 0 {
			return fail(fmt.Sprintf("media: HTTP %d", resp.StatusCode))
		}
		ext := exts[strings.Split(http.DetectContentType(body), ";")[0]]
		if ext == "" {
			ext = ".bin"
		}
		dir := filepath.Join(mirror, "by-id", strings.NewReplacer(":", "_", "@", "_").Replace(chat))
		os.MkdirAll(dir, 0o700)
		tmp := filepath.Join(dir, id+".part")
		if os.WriteFile(tmp, body, 0o600) != nil || os.Rename(tmp, filepath.Join(dir, id+ext)) != nil {
			return fail("write media")
		}
		return emit(map[string]any{})
	}
	return fail("media: still downloading on the VM")
}

func run(remote string) int {
	c := ssh(remote)
	var errb bytes.Buffer
	c.Stdout, c.Stderr = io.Discard, &errb
	if c.Run() != nil {
		return fail(strings.TrimSpace(errb.String()))
	}
	return emit(map[string]any{})
}

func send(args []string) int {
	local := flag(args, "--file")
	vm := "wacli --store .local/state/wacli"
	if local != "" {
		ext := filepath.Ext(local)
		if !regexp.MustCompile(`^\.[A-Za-z0-9]{1,8}$`).MatchString(ext) {
			ext = ""
		}
		if flag(args, "--filename") == "" {
			args = append(args, "--filename", filepath.Base(local))
		}
		vm = `f=$(mktemp --suffix=` + ext + `) && trap 'rm -f "$f"' EXIT && cat > "$f" && ` + vm
	}
	vm += " --lock-wait " + whatsapp.NoLockWait.String()
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--lock-wait":
			i++
		case "--file":
			vm += ` --file "$f"`
			i++
		default:
			vm += " " + q(args[i])
		}
	}
	remote := vm
	if local != "" {
		remote = "ssh -o ConnectTimeout=10 triage " + q(vm)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		c := ssh(remote)
		if local != "" {
			f, err := os.Open(local)
			if err != nil {
				return fail("send: " + err.Error())
			}
			c.Stdin = f
			defer f.Close()
		}
		var out, errb bytes.Buffer
		c.Stdout, c.Stderr = &out, &errb
		err := c.Run()
		if err != nil && strings.Contains(out.String()+errb.String(), "locked") && time.Now().Before(deadline) {
			time.Sleep(2 * time.Second)
			continue
		}
		os.Stdout.Write(out.Bytes())
		os.Stderr.Write(errb.Bytes())
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		} else if err != nil {
			return 1
		}
		return 0
	}
}

func touch(p string) {
	now := time.Now()
	if os.Chtimes(p, now, now) != nil {
		os.WriteFile(p, []byte(now.UTC().Format(time.RFC3339)), 0o600)
	}
}

func pullMedia(minutes int) bool {
	c := ssh(fmt.Sprintf(`ssh triage 'cd .local/state/wacli/media && find . -type f -mmin -%d -printf "%%P\n"'`, minutes))
	stop := time.AfterFunc(2*time.Minute, func() {
		if c.Process != nil {
			c.Process.Kill()
		}
	})
	out, err := c.Output()
	stop.Stop()
	if err != nil {
		return false
	}
	var missing []string
	for _, rel := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if !safeRel.MatchString(rel) {
			continue
		}
		if _, err := os.Stat(filepath.Join(mirror, filepath.FromSlash(rel))); err != nil {
			missing = append(missing, rel)
		}
	}
	got := false
	for len(missing) > 0 {
		n := min(len(missing), 40)
		batch := missing[:n]
		missing = missing[n:]
		t := ssh(`ssh triage 'cd .local/state/wacli/media && tar cf - -- ` + strings.Join(batch, " ") + `'`)
		r, err := t.StdoutPipe()
		if err != nil || t.Start() != nil {
			return got
		}
		kill := time.AfterFunc(3*time.Minute, func() { t.Process.Kill() })
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if h.Typeflag != tar.TypeReg || !safeRel.MatchString(h.Name) {
				continue
			}
			dst := filepath.Join(mirror, filepath.FromSlash(h.Name))
			os.MkdirAll(filepath.Dir(dst), 0o700)
			f, err := os.Create(dst + ".part")
			if err != nil {
				continue
			}
			_, cerr := io.Copy(f, tr)
			f.Close()
			if cerr == nil && os.Rename(dst+".part", dst) == nil {
				got = true
			}
		}
		t.Wait()
		kill.Stop()
	}
	return got
}

func mirrorLoop() int {
	l, err := net.Listen("tcp", "127.0.0.1:47811")
	if err != nil {
		return 0
	}
	defer l.Close()
	wal, beat := filepath.Join(wacliDir, "wacli.db-wal"), filepath.Join(wacliDir, "HEARTBEAT")
	if pullMedia(mirrorAgeMinutes) {
		touch(wal)
	}
	for {
		time.Sleep(15 * time.Second)
		if st, err := os.Stat(beat); err != nil || time.Since(st.ModTime()) > 10*time.Minute {
			return 0
		}
		if pullMedia(10) {
			touch(wal)
		}
	}
}

func startMirror() {
	for _, flags := range []uint32{createBreakawayFromJob | createDetachedProcess | createNewProcessGroup, createDetachedProcess | createNewProcessGroup} {
		c := exec.Command(os.Args[0], "__mirror")
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
		if c.Start() == nil {
			c.Process.Release()
			return
		}
	}
}

func follow() int {
	os.MkdirAll(wacliDir, 0o700)
	os.Remove(filepath.Join(wacliDir, "SESSION_REVOKED"))
	wal, beat := filepath.Join(wacliDir, "wacli.db-wal"), filepath.Join(wacliDir, "HEARTBEAT")
	touch(beat)
	startMirror()
	c := ssh(`ssh triage 'cd .local/state/wacli && while :; do stat -c %Y.%s wacli.db-wal wacli.db | tr "\n" " "; echo; sleep 1; done'`)
	out, err := c.StdoutPipe()
	if err != nil || c.Start() != nil {
		return 1
	}
	last := ""
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		touch(beat)
		if line := sc.Text(); line != last {
			last = line
			touch(wal)
		}
	}
	c.Wait()
	return 1
}

func main() {
	args := os.Args[1:]
	switch {
	case len(args) == 1 && args[0] == "__mirror":
		os.Exit(mirrorLoop())
	case has(args, "sync") && has(args, "--follow"):
		os.Exit(follow())
	case has(args, "picture-info"):
		u, ok := avatar(flag(args, "--jid"))
		if !ok {
			fmt.Fprintln(os.Stderr, "avatar not ready yet")
			os.Exit(1)
		}
		os.Exit(emit(map[string]any{"url": u}))
	case has(args, "chats") && has(args, "mark-read"):
		os.Exit(run(waCall + " mark-read " + q(flag(args, "--chat"))))
	case has(args, "chats") && (has(args, "archive") || has(args, "unarchive")):
		os.Exit(run(waCall + " archive " + q(flag(args, "--chat")) + " " + fmt.Sprint(has(args, "archive"))))
	case has(args, "media") && has(args, "download"):
		os.Exit(download(flag(args, "--chat"), flag(args, "--id")))
	}
	if code, ok := fastRead(args); ok {
		os.Exit(code)
	}
	if has(args, "send") {
		os.Exit(send(args))
	}
	c := ssh(remoteCommand(args))
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		os.Exit(1)
	}
}
