package main

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRateLimitAndExpiry(t *testing.T) {
	rateRequests = map[string][]time.Time{}
	r := httptest.NewRequest("POST", "https://example.com/register", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	for i := 0; i < 10; i++ {
		if !allowRequest(r) {
			t.Fatal("limited too early")
		}
	}
	if allowRequest(r) {
		t.Fatal("limit not enforced")
	}
	rateRequests["127.0.0.1|/register"] = []time.Time{time.Now().Add(-time.Minute)}
	if !allowRequest(r) {
		t.Fatal("expired entry not cleared")
	}
}
func TestCapacityAndRevocation(t *testing.T) {
	base = t.TempDir()
	oauthState = oauthDisk{Clients: map[string]oauthClient{}, Tokens: map[string]oauthToken{}}
	for i := 0; i < 32; i++ {
		oauthState.Clients[fmt.Sprint(i)] = oauthClient{}
	}
	r := httptest.NewRequest("POST", "https://example.com/register", strings.NewReader(`{"redirect_uris":["https://google.com/callback"],"token_endpoint_auth_method":"none"}`))
	w := httptest.NewRecorder()
	register(w, r)
	if w.Code != 429 {
		t.Fatalf("registration status: %d", w.Code)
	}
	oauthState.Tokens["hash"] = oauthToken{Client: "0", Kind: "access", Exp: time.Now().Add(time.Hour).Unix()}
	remoteEnabled = true
	if _, bad := manageTokens(true); bad {
		t.Fatal("revoke failed")
	}
	if len(oauthState.Tokens) != 0 {
		t.Fatal("token remains in memory")
	}
	if err := loadOAuth(); err != nil || len(oauthState.Tokens) != 0 {
		t.Fatalf("token remains on disk: %v", err)
	}
	completions = map[string]chan struct{}{}
	for i := 0; i < 16; i++ {
		completions[fmt.Sprint(i)] = make(chan struct{})
	}
	if _, err := submit("true", t.TempDir(), 60); err != errJobLimit {
		t.Fatalf("job limit: %v", err)
	}
	completions = map[string]chan struct{}{}
}
func TestAuthorizationFormLimit(t *testing.T) {
	oauthState = oauthDisk{Clients: map[string]oauthClient{"client": {Redirects: []string{"https://google.com/callback"}}}, Tokens: map[string]oauthToken{}}
	forms = map[string]authForm{}
	for i := 0; i < 64; i++ {
		forms[fmt.Sprint(i)] = authForm{Exp: time.Now().Add(time.Minute)}
	}
	r := httptest.NewRequest("GET", "https://example.com/authorize?client_id=client&response_type=code&redirect_uri=https%3A%2F%2Fgoogle.com%2Fcallback&code_challenge_method=S256&code_challenge="+strings.Repeat("a", 43), nil)
	w := httptest.NewRecorder()
	authorize(w, r)
	if w.Code != 429 {
		t.Fatalf("form limit status: %d", w.Code)
	}
	forms["0"] = authForm{Exp: time.Now().Add(-time.Minute)}
	w = httptest.NewRecorder()
	authorize(w, r)
	if w.Code != 200 {
		t.Fatalf("expired form was not cleared: %d", w.Code)
	}
}
func TestCleanupHistory(t *testing.T) {
	jobs = filepath.Join(t.TempDir(), "jobs")
	ensure()
	old := filepath.Join(dir("done"), "old.json")
	fresh := filepath.Join(dir("logs"), "fresh.log")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	cleanupHistory()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file still exists: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file missing: %v", err)
	}
}

func TestBrowserTabsAndReadPureGoCDP(t *testing.T) {
	writeServerFrame := func(w io.Writer, fin bool, op byte, payload []byte) {
		b0 := op
		if fin {
			b0 |= 0x80
		}
		var hdr []byte
		hdr = append(hdr, b0)
		n := len(payload)
		if n < 126 {
			hdr = append(hdr, byte(n))
		} else {
			hdr = append(hdr, 126, 0, 0)
			binary.BigEndian.PutUint16(hdr[len(hdr)-2:], uint16(n))
		}
		_, _ = w.Write(hdr)
		_, _ = w.Write(payload)
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = w.Write([]byte(`{"Browser":"Chrome/153.0"}`))
		case "/json/list":
			wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/devtools/page/1"
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"type": "service_worker", "title": "sw", "url": "chrome://sw"},
				{"type": "page", "title": "GemGo Home", "url": "https://example.com/gemgo", "webSocketDebuggerUrl": wsURL},
			})
		case "/devtools/page/1":
			key := r.Header.Get("Sec-WebSocket-Key")
			sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			accept := base64.StdEncoding.EncodeToString(sum[:])
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
			_ = rw.Flush()
			// Read client masked frame
			var h [2]byte
			if _, err := io.ReadFull(rw, h[:]); err != nil {
				return
			}
			plen := int(h[1] & 0x7f)
			if plen == 126 {
				var ext [2]byte
				_, _ = io.ReadFull(rw, ext[:])
				plen = int(binary.BigEndian.Uint16(ext[:]))
			}
			var mask [4]byte
			_, _ = io.ReadFull(rw, mask[:])
			buf := make([]byte, plen)
			_, _ = io.ReadFull(rw, buf)
			// Send a Ping frame, an unrelated CDP event, then a fragmented response with Chinese runes
			writeServerFrame(rw, true, 0x9, []byte("hi"))
			writeServerFrame(rw, true, 0x1, []byte(`{"method":"Log.entryAdded","params":{}}`))
			bodyText := strings.Repeat("中文测试", 125)
			val, _ := json.Marshal(map[string]any{"title": "GemGo 标题", "url": "https://example.com/gemgo", "total_len": 800, "truncated": true, "body": bodyText})
			respJSON, _ := json.Marshal(map[string]any{"id": 1, "result": map[string]any{"result": map[string]any{"value": string(val)}}})
			mid := len(respJSON) / 2
			writeServerFrame(rw, false, 0x1, respJSON[:mid])
			writeServerFrame(rw, true, 0x0, respJSON[mid:])
			_ = rw.Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	t.Setenv("GEMGO_CDP_PORT", u.Port())

	tabsOut, bad := browserTabs()
	if bad || !strings.Contains(tabsOut, "tabs=1") || !strings.Contains(tabsOut, "GemGo Home") {
		t.Fatalf("unexpected browserTabs output: bad=%v out=%s", bad, tabsOut)
	}
	readOut, bad := browserRead(map[string]any{"url_contains": "gemgo", "max_chars": 500})
	if bad {
		t.Fatalf("browserRead failed: %s", readOut)
	}
	if !strings.Contains(readOut, "TITLE: GemGo 标题") || !strings.Contains(readOut, "TEXT_LEN: 800") || !strings.Contains(readOut, "...(truncated)...") {
		t.Fatalf("unexpected browserRead output: %s", readOut)
	}
}

func TestCDPWSURLTrustBoundary(t *testing.T) {
	t.Setenv("GEMGO_CDP_PORT", "9222")
	for _, bad := range []string{
		"ws://evil.example.com:9222/devtools/page/1",
		"ws://127.0.0.1:8888/devtools/page/1",
		"wss://127.0.0.1:9222/devtools/page/1",
	} {
		if _, err := validateCDPWSURL(bad); err == nil {
			t.Fatalf("expected error for untrusted WS URL %q", bad)
		}
	}
	if _, err := validateCDPWSURL("ws://127.0.0.1:9222/devtools/page/1"); err != nil {
		t.Fatalf("expected valid loopback WS URL, got %v", err)
	}
}

func TestCDPHandshakeAndFrameBounds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		// Missing Upgrade/Connection headers on 101
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nSec-WebSocket-Accept: invalid\r\n\r\n")
		_ = rw.Flush()
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	t.Setenv("GEMGO_CDP_PORT", u.Port())
	if _, err := cdpEval("ws://127.0.0.1:"+u.Port()+"/ws", "1"); err == nil {
		t.Fatal("expected handshake failure for missing Upgrade header")
	}
}

func TestRefreshTokenReplayRevokesFamily(t *testing.T) {
	base = t.TempDir()
	oauthState = oauthDisk{
		Clients: map[string]oauthClient{
			"c1": {Redirects: []string{"https://google.com/callback"}, Method: "none"},
		},
		Tokens: map[string]oauthToken{},
	}
	now := time.Now().Unix()
	oldRefresh := "refresh-token-1"
	oauthState.Tokens[digest(oldRefresh)] = oauthToken{Client: "c1", Kind: "refresh", Exp: now + 3600, Family: "fam1"}

	// First rotation succeeds.
	form1 := url.Values{"grant_type": {"refresh_token"}, "client_id": {"c1"}, "refresh_token": {oldRefresh}}
	r1 := httptest.NewRequest("POST", "https://example.com/token", strings.NewReader(form1.Encode()))
	r1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w1 := httptest.NewRecorder()
	tokenEndpoint(w1, r1, false)
	if w1.Code != 200 {
		t.Fatalf("first refresh failed: %d %s", w1.Code, w1.Body.String())
	}
	var resp1 map[string]any
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	newAccess, _ := resp1["access_token"].(string)
	newRefresh, _ := resp1["refresh_token"].(string)
	if newAccess == "" || newRefresh == "" {
		t.Fatalf("missing rotated tokens: %v", resp1)
	}

	// Replaying the old refresh token must fail and revoke the entire family.
	r2 := httptest.NewRequest("POST", "https://example.com/token", strings.NewReader(form1.Encode()))
	r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w2 := httptest.NewRecorder()
	tokenEndpoint(w2, r2, false)
	if w2.Code != 400 {
		t.Fatalf("expected 400 on replay, got %d", w2.Code)
	}
	if _, ok := oauthState.Tokens[digest(newAccess)]; ok {
		t.Fatal("new access token was not revoked after replay")
	}
	if _, ok := oauthState.Tokens[digest(newRefresh)]; ok {
		t.Fatal("new refresh token was not revoked after replay")
	}
}

func TestCancelAllJobsGracefulShutdown(t *testing.T) {
	jobs = filepath.Join(t.TempDir(), "jobs")
	ensure()
	id, err := submit("sleep 30", t.TempDir(), 60)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	cancelAllJobs(3 * time.Second)
	out, bad := status(id, 20, 2000)
	if bad {
		t.Fatalf("status failed: %s", out)
	}
	if !strings.Contains(out, "state=cancelled") {
		t.Fatalf("expected cancelled state, got: %s", out)
	}
}
