package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileIPCRoundTripAndGuards(t *testing.T) {
	origBase := base
	tmpBase := t.TempDir()
	base = tmpBase
	defer func() { base = origBase }()

	stop := make(chan struct{})
	startFileIPC(stop)
	defer close(stop)

	root := filepath.Join(tmpBase, "file-ipc")
	inbox := filepath.Join(root, "inbox")
	outbox := filepath.Join(root, "outbox")

	waitResp := func(id string) fileIPCResponse {
		t.Helper()
		p := filepath.Join(outbox, id+".json")
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(p); err == nil {
				var resp fileIPCResponse
				if err := json.Unmarshal(b, &resp); err != nil {
					t.Fatalf("unmarshal response %s: %v", id, err)
				}
				return resp
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for outbox response %s", id)
		return fileIPCResponse{}
	}

	// 1. Valid runner_health request
	req1 := `{"id":"test_health","name":"runner_health","args":{}}`
	if err := os.WriteFile(filepath.Join(inbox, "test_health.json"), []byte(req1), 0600); err != nil {
		t.Fatal(err)
	}
	resp1 := waitResp("test_health")
	if !resp1.OK || !strings.Contains(resp1.Result, "daemon_alive=true") {
		t.Fatalf("unexpected runner_health response: %+v", resp1)
	}

	// 2. Forbidden internal admin command (__pair)
	req2 := `{"id":"test_admin","name":"__pair","args":{}}`
	if err := os.WriteFile(filepath.Join(inbox, "test_admin.json"), []byte(req2), 0600); err != nil {
		t.Fatal(err)
	}
	resp2 := waitResp("test_admin")
	if resp2.OK || !strings.Contains(resp2.Result, "forbidden") {
		t.Fatalf("expected forbidden error for __pair, got: %+v", resp2)
	}

	// 3. Invalid JSON
	if err := os.WriteFile(filepath.Join(inbox, "test_badjson.json"), []byte("{not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	resp3 := waitResp("test_badjson")
	if resp3.OK || !strings.Contains(resp3.Result, "invalid json") {
		t.Fatalf("expected invalid json error, got: %+v", resp3)
	}

	// 4. Oversized request (>256KB)
	big := make([]byte, fileIPCMaxBytes+10)
	for i := range big {
		big[i] = 'a'
	}
	if err := os.WriteFile(filepath.Join(inbox, "test_big.json"), big, 0600); err != nil {
		t.Fatal(err)
	}
	resp4 := waitResp("test_big")
	if resp4.OK || !strings.Contains(resp4.Result, "256KB") {
		t.Fatalf("expected size limit error, got: %+v", resp4)
	}
}
