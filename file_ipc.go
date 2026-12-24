package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	fileIPCMaxBytes     = 256 * 1024
	fileIPCMaxConc      = 6
	fileIPCPollInterval = 100 * time.Millisecond
	fileIPCRetention    = 24 * time.Hour
)

var fileIPCIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`)

type fileIPCRequest struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type fileIPCResponse struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	OK         bool    `json:"ok"`
	Result     string  `json:"result"`
	ElapsedSec float64 `json:"elapsed_sec"`
	FinishedAt string  `json:"finished_at"`
}

func startFileIPC(stop <-chan struct{}) {
	root := filepath.Join(base, "file-ipc")
	inbox := filepath.Join(root, "inbox")
	processing := filepath.Join(root, "processing")
	outbox := filepath.Join(root, "outbox")
	for _, d := range []string{root, inbox, processing, outbox} {
		_ = os.MkdirAll(d, 0700)
	}

	cleanupFileIPC(processing, outbox)
	sem := make(chan struct{}, fileIPCMaxConc)

	go func() {
		logf("file-ipc watcher started root=%s", root)
		pollTicker := time.NewTicker(fileIPCPollInterval)
		cleanTicker := time.NewTicker(time.Hour)
		defer pollTicker.Stop()
		defer cleanTicker.Stop()

		for {
			select {
			case <-stop:
				logf("file-ipc watcher stopped")
				return
			case <-cleanTicker.C:
				cleanupFileIPC(processing, outbox)
			case <-pollTicker.C:
				scanFileIPCInbox(inbox, processing, outbox, sem)
			}
		}
	}()
}

func scanFileIPCInbox(inbox, processing, outbox string, sem chan struct{}) {
	entries, err := os.ReadDir(inbox)
	if err != nil {
		return
	}
	for _, entry := range entries {
		fname := entry.Name()
		if strings.HasPrefix(fname, ".") || !strings.HasSuffix(fname, ".json") {
			continue
		}
		if filepath.Base(fname) != fname {
			continue
		}
		reqID := strings.TrimSuffix(fname, ".json")
		if !fileIPCIDRe.MatchString(reqID) {
			continue
		}
		inPath := filepath.Join(inbox, fname)
		fi, err := os.Lstat(inPath)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi.Size() > fileIPCMaxBytes {
			_ = os.Remove(inPath)
			_ = writeFileIPCResp(outbox, reqID, fileIPCResponse{
				ID:         reqID,
				OK:         false,
				Result:     "request exceeds 256KB limit",
				FinishedAt: time.Now().Format(time.RFC3339),
			})
			continue
		}

		acquired := false
		select {
		case sem <- struct{}{}:
			acquired = true
		default:
		}
		if !acquired {
			break
		}

		procPath := filepath.Join(processing, fname)
		if err := os.Rename(inPath, procPath); err != nil {
			<-sem
			continue
		}

		go func(id, p string) {
			defer func() {
				<-sem
				_ = os.Remove(p)
			}()
			handleFileIPC(id, p, outbox)
		}(reqID, procPath)
	}
}

func handleFileIPC(reqID, procPath, outbox string) {
	start := time.Now()
	b, err := os.ReadFile(procPath)
	if err != nil {
		_ = writeFileIPCResp(outbox, reqID, fileIPCResponse{
			ID:         reqID,
			OK:         false,
			Result:     fmt.Sprintf("read error: %v", err),
			ElapsedSec: time.Since(start).Seconds(),
			FinishedAt: time.Now().Format(time.RFC3339),
		})
		return
	}
	var req fileIPCRequest
	if err := json.Unmarshal(b, &req); err != nil {
		_ = writeFileIPCResp(outbox, reqID, fileIPCResponse{
			ID:         reqID,
			OK:         false,
			Result:     fmt.Sprintf("invalid json: %v", err),
			ElapsedSec: time.Since(start).Seconds(),
			FinishedAt: time.Now().Format(time.RFC3339),
		})
		return
	}
	if req.ID != "" && fileIPCIDRe.MatchString(req.ID) {
		reqID = req.ID
	}
	if req.Name == "" || strings.HasPrefix(req.Name, "__") {
		_ = writeFileIPCResp(outbox, reqID, fileIPCResponse{
			ID:         reqID,
			Name:       req.Name,
			OK:         false,
			Result:     "forbidden or empty tool name",
			ElapsedSec: time.Since(start).Seconds(),
			FinishedAt: time.Now().Format(time.RFC3339),
		})
		return
	}
	if req.Args == nil {
		req.Args = map[string]any{}
	}

	text, failed := daemonTool(req.Name, req.Args)
	_ = writeFileIPCResp(outbox, reqID, fileIPCResponse{
		ID:         reqID,
		Name:       req.Name,
		OK:         !failed,
		Result:     text,
		ElapsedSec: time.Since(start).Seconds(),
		FinishedAt: time.Now().Format(time.RFC3339),
	})
}

func writeFileIPCResp(outbox, reqID string, resp fileIPCResponse) error {
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	tmp := filepath.Join(outbox, fmt.Sprintf(".%s.%d.tmp", reqID, time.Now().UnixNano()))
	final := filepath.Join(outbox, reqID+".json")
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

func cleanupFileIPC(dirs ...string) {
	cutoff := time.Now().Add(-fileIPCRetention)
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			fi, err := os.Lstat(p)
			if err == nil && fi.ModTime().Before(cutoff) {
				_ = os.Remove(p)
			}
		}
	}
}
