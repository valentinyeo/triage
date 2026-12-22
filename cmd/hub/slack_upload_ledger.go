package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const slackUploadLedgerMax = 10000

type slackUploadRecord struct {
	Version     int    `json:"version"`
	Fingerprint string `json:"fingerprint"`
	Stage       string `json:"stage"`
	FileID      string `json:"file_id,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	Checks      int    `json:"checks,omitempty"`
}

type slackUploadLedger struct{ dir string }

type slackUploadLock struct {
	ledger *slackUploadLedger
	file   *os.File
	path   string
}

func (l *slackUploadLedger) path(team, clientID string) string {
	sum := sha256.Sum256([]byte(team + "\x00" + clientID))
	return filepath.Join(l.dir, hex.EncodeToString(sum[:]))
}

func (l *slackUploadLedger) contains(team, clientID string) (bool, error) {
	if l == nil || l.dir == "" {
		return false, nil
	}
	_, err := os.Stat(l.path(team, clientID) + ".json")
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func (l *slackUploadLedger) lock(team, clientID, fingerprint string) (*slackUploadLock, *slackUploadRecord, error) {
	if l == nil || l.dir == "" {
		return nil, nil, errors.New("upload ledger unavailable")
	}
	_, statErr := os.Lstat(l.dir)
	if err := os.MkdirAll(l.dir, 0700); err != nil {
		return nil, nil, err
	}
	info, err := os.Lstat(l.dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, nil, errors.New("invalid upload ledger directory")
	}
	if os.IsNotExist(statErr) {
		parent, err := os.Open(filepath.Dir(l.dir))
		if err != nil {
			return nil, nil, err
		}
		err = parent.Sync()
		parent.Close()
		if err != nil {
			return nil, nil, err
		}
	} else if statErr != nil {
		return nil, nil, statErr
	}
	guard, err := os.OpenFile(filepath.Join(l.dir, ".capacity.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, nil, err
	}
	defer guard.Close()
	if err = syscall.Flock(int(guard.Fd()), syscall.LOCK_EX); err != nil {
		return nil, nil, err
	}
	defer syscall.Flock(int(guard.Fd()), syscall.LOCK_UN)
	path := l.path(team, clientID)
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil, nil, err
	}
	count := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			count++
		}
		if strings.HasPrefix(entry.Name(), ".upload-") {
			name := strings.TrimPrefix(entry.Name(), ".upload-")
			if len(name) < 65 || name[64] != '-' {
				count++
			} else if _, err := os.Lstat(filepath.Join(l.dir, name[:64]+".json")); os.IsNotExist(err) {
				count++
			} else if err != nil {
				return nil, nil, err
			}
		}
		if strings.HasSuffix(entry.Name(), ".oplock") {
			lockPath := filepath.Join(l.dir, entry.Name())
			if _, err := os.Lstat(strings.TrimSuffix(lockPath, ".oplock") + ".json"); os.IsNotExist(err) {
				f, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
				if err != nil {
					return nil, nil, err
				}
				if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
					err = os.Remove(lockPath)
					syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				}
				f.Close()
				if err != nil {
					return nil, nil, err
				}
			} else if err != nil {
				return nil, nil, err
			}
		}
	}
	_, statErr = os.Lstat(path + ".json")
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, nil, statErr
	}
	f, err := os.OpenFile(path+".oplock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, nil, err
	}
	lock := &slackUploadLock{ledger: l, file: f, path: path}
	prefix := ".upload-" + filepath.Base(path) + "-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			if err := os.Remove(filepath.Join(l.dir, entry.Name())); err != nil {
				lock.close()
				return nil, nil, err
			}
			if os.IsNotExist(statErr) {
				count--
			}
		}
	}
	if os.IsNotExist(statErr) && count >= slackUploadLedgerMax {
		lock.close()
		return nil, nil, errors.New("upload ledger full")
	}
	record, err := lock.read()
	if err != nil {
		lock.close()
		return nil, nil, err
	}
	if record == nil {
		record = &slackUploadRecord{Version: 1, Fingerprint: fingerprint, Stage: "starting"}
		if err := lock.write(record); err != nil {
			lock.close()
			return nil, nil, err
		}
	}
	return lock, record, nil
}

func (l *slackUploadLock) close() {
	syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	l.file.Close()
}

func (l *slackUploadLock) read() (*slackUploadRecord, error) {
	f, err := os.Open(l.path + ".json")
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return nil, errors.New("invalid upload record")
	}
	var record slackUploadRecord
	if json.Unmarshal(data, &record) != nil || record.Version != 1 || len(record.Fingerprint) != 64 {
		return nil, errors.New("invalid upload record")
	}
	switch record.Stage {
	case "starting":
		if record.FileID != "" || record.MessageID != "" || record.Checks != 0 {
			return nil, errors.New("invalid upload record")
		}
	case "completing":
		if !slackUploadFileID.MatchString(record.FileID) || record.MessageID != "" || record.Checks < 0 {
			return nil, errors.New("invalid upload record")
		}
	case "sent":
		if !slackUploadFileID.MatchString(record.FileID) || !slackUploadTimestamp.MatchString(record.MessageID) || record.Checks < 0 {
			return nil, errors.New("invalid upload record")
		}
	default:
		return nil, errors.New("invalid upload record")
	}
	return &record, nil
}

func (l *slackUploadLock) write(record *slackUploadRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(l.ledger.dir, ".upload-"+filepath.Base(l.path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), l.path+".json"); err != nil {
		return err
	}
	dir, err := os.Open(l.ledger.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
