package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type telegramDownloadStub struct {
	requests []*tg.UploadGetFileRequest
	replies  []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error)
}

func (s *telegramDownloadStub) UploadGetFile(ctx context.Context, request *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	s.requests = append(s.requests, request)
	if len(s.replies) == 0 {
		return &tg.UploadFile{}, nil
	}
	next := s.replies[0]
	s.replies = s.replies[1:]
	return next(request)
}

func telegramDownloadBytes(data []byte) func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	return func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		return &tg.UploadFile{Bytes: data}, nil
	}
}

func telegramDownloadFailure(err error) func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	return func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		return nil, err
	}
}

func telegramDownloadLocation() tg.InputFileLocationClass {
	return &tg.InputDocumentFileLocation{ID: 1}
}

type telegramDownloadFailWriter struct {
	err error
}

func (w telegramDownloadFailWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestDownloadTelegramMediaHomeDC(t *testing.T) {
	const chunk = 512 * 1024
	for _, tc := range []struct {
		name    string
		payload []byte
		replies int
	}{
		{"single", bytes.Repeat([]byte("a"), 2048), 1},
		{"multi", bytes.Join([][]byte{bytes.Repeat([]byte("b"), chunk), bytes.Repeat([]byte("c"), 700)}, nil), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var replies []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error)
			for start := 0; start < len(tc.payload); start += chunk {
				end := start + chunk
				if end > len(tc.payload) {
					end = len(tc.payload)
				}
				replies = append(replies, telegramDownloadBytes(tc.payload[start:end]))
			}
			home := &telegramDownloadStub{replies: replies}
			dcCalls := 0
			var out bytes.Buffer
			written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), home, func(context.Context, int) (telegramFileFetcher, func(), error) {
				dcCalls++
				return nil, nil, errors.New("unexpected DC migration")
			}, &out)
			if err != nil || step != "" || dcCalls != 0 || written != int64(len(tc.payload)) || !bytes.Equal(out.Bytes(), tc.payload) || len(home.requests) != tc.replies {
				t.Fatal("Telegram home DC download mismatch")
			}
			if home.requests[0].Offset != 0 || tc.replies == 2 && home.requests[1].Offset != chunk {
				t.Fatal("Telegram home DC download offsets mismatch")
			}
		})
	}
}

func TestDownloadTelegramMediaMigratesDC(t *testing.T) {
	payload := bytes.Repeat([]byte("m"), 1024)
	home := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadFailure(tgerr.New(303, "FILE_MIGRATE_4"))}}
	migrated := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadBytes(payload)}}
	openedDC := 0
	closed := 0
	var out bytes.Buffer
	written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), home, func(_ context.Context, dc int) (telegramFileFetcher, func(), error) {
		openedDC = dc
		return migrated, func() { closed++ }, nil
	}, &out)
	if err != nil || step != "" || openedDC != 4 || closed != 1 || written != int64(len(payload)) || !bytes.Equal(out.Bytes(), payload) || len(home.requests) != 1 || len(migrated.requests) != 1 || migrated.requests[0].Offset != 0 {
		t.Fatal("Telegram FILE_MIGRATE switch mismatch")
	}
}

func TestDownloadTelegramMediaMigrationCap(t *testing.T) {
	stubs := []*telegramDownloadStub{
		{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadFailure(tgerr.New(303, "FILE_MIGRATE_5"))}},
		{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadFailure(tgerr.New(303, "FILE_MIGRATE_6"))}},
		{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadFailure(tgerr.New(303, "FILE_MIGRATE_7"))}},
	}
	next := 1
	opened := 0
	closed := 0
	written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), stubs[0], func(context.Context, int) (telegramFileFetcher, func(), error) {
		opened++
		stub := stubs[next]
		next++
		return stub, func() { closed++ }, nil
	}, io.Discard)
	rpc, ok := tgerr.As(err)
	if written != 0 || step != "upload.getFile" || !ok || rpc.Type != "FILE_MIGRATE" || rpc.Argument != 7 || opened != 2 || closed != 2 {
		t.Fatal("Telegram repeated FILE_MIGRATE did not stop at cap")
	}
}

func TestDownloadTelegramMediaProgressivePhoto(t *testing.T) {
	m := &tg.Message{Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1, DCID: 2, Sizes: []tg.PhotoSizeClass{&tg.PhotoSizeProgressive{Type: "w", Sizes: []int{100, 300}}}}}}
	file, location, dc := telegramMedia(m)
	if file.Size != 300 || location == nil || dc != 2 {
		t.Fatal("Telegram progressive photo metadata mismatch")
	}
	payload := bytes.Repeat([]byte("p"), 137)
	home := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadBytes(payload)}}
	var out bytes.Buffer
	written, step, err := downloadTelegramMedia(context.Background(), location, home, nil, &out)
	if err != nil || step != "" || written != int64(len(payload)) || !bytes.Equal(out.Bytes(), payload) || len(home.requests) != 1 {
		t.Fatal("Telegram progressive photo download rejected size mismatch")
	}
	file.Size = written
	if file.Size != int64(len(payload)) || file.Size == 300 {
		t.Fatal("Telegram progressive photo written size not updated")
	}
}

func TestDownloadTelegramMediaZeroBytes(t *testing.T) {
	home := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadBytes(nil)}}
	var out bytes.Buffer
	written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), home, nil, &out)
	if written != 0 || step != "upload.getFile.empty" || !errors.Is(err, errTelegramUnavailable) || out.Len() != 0 {
		t.Fatal("Telegram zero-byte download was not rejected")
	}
}

func TestDownloadTelegramMediaErrors(t *testing.T) {
	t.Run("open-dc", func(t *testing.T) {
		dcFailure := errors.New("dc unavailable")
		home := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadFailure(tgerr.New(303, "FILE_MIGRATE_4"))}}
		written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), home, func(context.Context, int) (telegramFileFetcher, func(), error) {
			return nil, nil, dcFailure
		}, io.Discard)
		if written != 0 || step != "client.DC" || !errors.Is(err, dcFailure) {
			t.Fatal("Telegram DC open failure mismatch")
		}
	})
	t.Run("rpc", func(t *testing.T) {
		rpcErr := tgerr.New(400, "CHAT_INVALID")
		home := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadFailure(rpcErr)}}
		written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), home, nil, io.Discard)
		if written != 0 || step != "upload.getFile" || !errors.Is(err, rpcErr) {
			t.Fatal("Telegram upload.getFile failure mismatch")
		}
	})
	t.Run("write", func(t *testing.T) {
		writeErr := errors.New("disk full")
		home := &telegramDownloadStub{replies: []func(*tg.UploadGetFileRequest) (tg.UploadFileClass, error){telegramDownloadBytes(bytes.Repeat([]byte("w"), 16))}}
		written, step, err := downloadTelegramMedia(context.Background(), telegramDownloadLocation(), home, nil, telegramDownloadFailWriter{err: writeErr})
		if written != 0 || step != "output.write" || !errors.Is(err, writeErr) {
			t.Fatal("Telegram output write failure mismatch")
		}
	})
}

func TestTelegramDownloadLogsSafeStep(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	c := &gotdTelegramClient{}
	if _, err := c.Download(context.Background(), "telegram:user:987654321", 5, io.Discard); !errors.Is(err, errTelegramUnavailable) {
		t.Fatal("Telegram download failure mismatch")
	}
	if _, err := c.Download(context.Background(), "bad", 5, io.Discard); !errors.Is(err, errTelegramUnavailable) {
		t.Fatal("Telegram malformed chat failure mismatch")
	}
	line := output.String()
	if !strings.Contains(line, "telegram download step=peer kind=user err=*errors.errorString") || !strings.Contains(line, "telegram download step=peer kind=unknown err=*errors.errorString") || strings.Contains(line, "987654321") {
		t.Fatalf("unsafe or missing Telegram download log: %q", line)
	}
}
