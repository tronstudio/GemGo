package main

import (
	"fmt"
	"net/http/httptest"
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
