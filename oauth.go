package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type oauthClient struct {
	Redirects []string `json:"redirect_uris"`
	Method    string   `json:"method"`
	Secret    string   `json:"secret_hash,omitempty"`
	Name      string   `json:"name,omitempty"`
}

type oauthToken struct {
	Client string `json:"client"`
	Kind   string `json:"kind"`
	Exp    int64  `json:"expires"`
	Family string `json:"family"`
}

type oauthDisk struct {
	Clients map[string]oauthClient `json:"clients"`
	Tokens  map[string]oauthToken  `json:"tokens"`
}

type authGrant struct {
	Client, Redirect, Challenge string
	Exp                         time.Time
}

type authForm struct {
	Values url.Values
	Exp    time.Time
}

var (
	oauthMu       sync.Mutex
	oauthState    = oauthDisk{Clients: map[string]oauthClient{}, Tokens: map[string]oauthToken{}}
	grants        = map[string]authGrant{}
	forms         = map[string]authForm{}
	pairHash      string
	pairExpiry    time.Time
	pairAttempts  int
	remoteEnabled bool
	publicBase    string
	remoteServer  *http.Server
	hashRE        = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	verifierRE    = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	rateMu        sync.Mutex
	rateRequests  = map[string][]time.Time{}
)

func randomString(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func saveOAuth() error       { return atomicJSON(filepath.Join(base, "oauth_tokens.json"), oauthState) }

func loadOAuth() error {
	b, e := os.ReadFile(filepath.Join(base, "oauth_tokens.json"))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	var d oauthDisk
	if e = json.Unmarshal(b, &d); e != nil {
		return e
	}
	if d.Clients == nil || d.Tokens == nil {
		return fmt.Errorf("invalid OAuth store")
	}
	oauthState = d
	return nil
}

func manageTokens(revoke bool) (string, bool) {
	oauthMu.Lock()
	defer oauthMu.Unlock()
	if !remoteEnabled {
		return "远程模式未启用", true
	}
	if revoke {
		old := oauthState.Tokens
		oauthState.Tokens = map[string]oauthToken{}
		if err := saveOAuth(); err != nil {
			oauthState.Tokens = old
			return "保存失败: " + err.Error(), true
		}
		return "已撤销所有远程令牌", false
	}
	counts := map[string]int{}
	for _, t := range oauthState.Tokens {
		if (t.Kind == "access" || t.Kind == "refresh") && t.Exp > time.Now().Unix() {
			counts[t.Client]++
		}
	}
	ids := make([]string, 0, len(counts))
	total := 0
	for id, n := range counts {
		ids = append(ids, id)
		total += n
	}
	sort.Strings(ids)
	lines := []string{fmt.Sprintf("活跃令牌总数: %d（含访问令牌与刷新令牌）", total)}
	for _, id := range ids {
		lines = append(lines, fmt.Sprintf("%s (%s): %d", oauthState.Clients[id].Name, id, counts[id]))
	}
	return strings.Join(lines, "\n"), false
}

func makePair() (string, bool) {
	oauthMu.Lock()
	defer oauthMu.Unlock()
	if !remoteEnabled {
		return "远程模式未启用", true
	}
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 8)
	if _, e := rand.Read(b); e != nil {
		return "生成配对码失败", true
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	code := string(b[:4]) + "-" + string(b[4:])
	pairHash = digest(strings.ReplaceAll(code, "-", ""))
	pairExpiry = time.Now().Add(10 * time.Minute)
	pairAttempts = 0
	return code, false
}

func validRedirect(s string) bool {
	u, e := url.Parse(s)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	for _, allowed := range []string{"google.com", "googleusercontent.com", "googleapis.com", "localhost"} {
		if h == allowed || (allowed != "localhost" && strings.HasSuffix(h, "."+allowed)) {
			return true
		}
	}
	return false
}

func baseURL(r *http.Request) string {
	if publicBase != "" {
		return publicBase
	}
	u, e := url.Parse("https://" + r.Host)
	if e != nil || u.Host != r.Host || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return "https://" + r.Host
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, s string) {
	writeJSON(w, status, map[string]any{"error": s})
}

func startRemote(addr, public string) error {
	host, _, e := net.SplitHostPort(addr)
	if e != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("远程服务只能监听回环地址")
	}
	if public != "" {
		u, e := url.Parse(public)
		if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("public-url 必须是 HTTPS 根地址")
		}
		publicBase = strings.TrimSuffix(public, "/")
	}
	if e = loadOAuth(); e != nil {
		return fmt.Errorf("读取 OAuth 数据失败: %w", e)
	}
	ln, e := net.Listen("tcp", addr)
	if e != nil {
		return e
	}
	remoteEnabled = true
	srv := &http.Server{Handler: http.HandlerFunc(remoteHandler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384}
	remoteServer = srv
	go func() {
		if e := srv.Serve(ln); e != nil && e != http.ErrServerClosed {
			logf("remote server: %v", e)
		}
	}()
	return nil
}

func shutdownRemote(timeout time.Duration) {
	if remoteServer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := remoteServer.Shutdown(ctx); err != nil {
		logf("remote server shutdown: %v", err)
	}
}

func allowRequest(r *http.Request) bool {
	limits := map[string]int{"/register": 10, "/authorize": 30, "/token": 30}
	limit, ok := limits[r.URL.Path]
	if !ok {
		return true
	}
	// The listener accepts loopback only. Forwarded headers are untrusted, so all
	// tunnel traffic shares the proxy's peer address instead of trusting spoofed IPs.
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if os.Getenv("GEMGO_TRUST_PROXY_HEADERS") == "1" {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if forwarded := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); forwarded != nil {
			ip = forwarded.String()
		}
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	key := ip + "|" + r.URL.Path
	rateMu.Lock()
	defer rateMu.Unlock()
	for k, stamps := range rateRequests {
		i := 0
		for i < len(stamps) && !stamps[i].After(cutoff) {
			i++
		}
		if i == len(stamps) {
			delete(rateRequests, k)
		} else {
			rateRequests[k] = stamps[i:]
		}
	}
	if len(rateRequests) >= 4096 && len(rateRequests[key]) == 0 {
		return false
	}
	if len(rateRequests[key]) >= limit {
		return false
	}
	rateRequests[key] = append(rateRequests[key], now)
	return true
}

func remoteHandler(w http.ResponseWriter, r *http.Request) {
	if !allowRequest(r) {
		w.Header().Set("Retry-After", "60")
		oauthError(w, 429, "rate_limit_exceeded")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	base := baseURL(r)
	if base == "" {
		http.Error(w, "invalid host", 400)
		return
	}
	switch r.URL.Path {
	case "/healthz":
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "pid": os.Getpid()})
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		writeJSON(w, 200, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}, "bearer_methods_supported": []string{"header"}})
	case "/.well-known/oauth-authorization-server":
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		writeJSON(w, 200, map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token", "registration_endpoint": base + "/register", "revocation_endpoint": base + "/revoke", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"}})
	case "/register":
		register(w, r)
	case "/authorize":
		authorize(w, r)
	case "/token":
		tokenEndpoint(w, r, false)
	case "/revoke":
		tokenEndpoint(w, r, true)
	case "/mcp":
		mcpHTTP(w, r, base)
	default:
		http.NotFound(w, r)
	}
}

func register(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var v struct {
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
		Name      string   `json:"client_name"`
	}
	if json.NewDecoder(r.Body).Decode(&v) != nil || len(v.Redirects) == 0 || len(v.Redirects) > 10 || len(v.Name) > 256 {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, u := range v.Redirects {
		if !validRedirect(u) {
			oauthError(w, 400, "invalid_redirect_uri")
			return
		}
	}
	if v.Method == "" {
		v.Method = "client_secret_basic"
	}
	if v.Method != "none" && v.Method != "client_secret_post" && v.Method != "client_secret_basic" {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	id := randomString(24)
	secret := ""
	c := oauthClient{Redirects: v.Redirects, Method: v.Method, Name: v.Name}
	if v.Method != "none" {
		secret = randomString(32)
		c.Secret = digest(secret)
	}
	oauthMu.Lock()
	if len(oauthState.Clients) >= 32 {
		oauthMu.Unlock()
		oauthError(w, 429, "client_limit_exceeded")
		return
	}
	oauthState.Clients[id] = c
	e := saveOAuth()
	if e != nil {
		delete(oauthState.Clients, id)
	}
	oauthMu.Unlock()
	if e != nil {
		oauthError(w, 500, "server_error")
		return
	}
	result := map[string]any{"client_id": id, "redirect_uris": v.Redirects, "token_endpoint_auth_method": v.Method, "client_name": v.Name, "client_id_issued_at": time.Now().Unix()}
	if secret != "" {
		result["client_secret"] = secret
		result["client_secret_expires_at"] = 0
	}
	writeJSON(w, 201, result)
}

func validAuth(v url.Values) bool {
	c, ok := oauthState.Clients[v.Get("client_id")]
	if !ok || v.Get("response_type") != "code" || v.Get("code_challenge_method") != "S256" || !hashRE.MatchString(v.Get("code_challenge")) {
		return false
	}
	for _, u := range c.Redirects {
		if u == v.Get("redirect_uri") {
			return true
		}
	}
	return false
}

var authPage = template.Must(template.New("auth").Parse(`<!doctype html><html lang="zh"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>授权本机连接</title><style>body{background:#111827;color:#eee;font:16px system-ui;max-width:30rem;margin:12vh auto;padding:1.5rem}input,button{box-sizing:border-box;width:100%;padding:1rem;border-radius:8px;font-size:1rem}button{margin-top:1rem;background:#6366f1;color:white;border:0}</style><h1>授权本机连接</h1><p>客户端：{{.Name}}</p><p>请输入本机终端生成的配对码。授权后客户端可以执行本机命令。</p><form method="post"><input type="hidden" name="session" value="{{.Session}}"><input name="pair_code" placeholder="XXXX-XXXX" autocomplete="one-time-code" required><button>确认授权</button></form></html>`))

func authorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	oauthMu.Lock()
	defer oauthMu.Unlock()
	now := time.Now()
	for k, v := range forms {
		if now.After(v.Exp) {
			delete(forms, k)
		}
	}
	for k, v := range grants {
		if now.After(v.Exp) {
			delete(grants, k)
		}
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == "GET" {
		v := r.URL.Query()
		if !validAuth(v) {
			http.Error(w, "无效的授权请求", 400)
			return
		}
		if len(forms) >= 64 {
			oauthError(w, 429, "authorization_limit_exceeded")
			return
		}
		session := randomString(32)
		forms[digest(session)] = authForm{v, now.Add(5 * time.Minute)}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		name := oauthState.Clients[v.Get("client_id")].Name
		if name == "" {
			name = v.Get("client_id")
		}
		_ = authPage.Execute(w, map[string]string{"Name": name, "Session": session})
		return
	}
	if r.ParseForm() != nil {
		http.Error(w, "无效请求", 400)
		return
	}
	key := digest(r.PostForm.Get("session"))
	f, ok := forms[key]
	if !ok || now.After(f.Exp) || !validAuth(f.Values) {
		delete(forms, key)
		http.Error(w, "授权请求已过期", 400)
		return
	}
	rawCode := strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\t", "", "\n", "", "\r", "", "—", "", "－", "").Replace(r.PostForm.Get("pair_code")))
	if pairHash == "" || now.After(pairExpiry) || pairAttempts >= 5 || !equal(pairHash, digest(rawCode)) {
		logf("authorize pair failed: hasHash=%v expired=%v attempts=%d inputLen=%d", pairHash != "", now.After(pairExpiry), pairAttempts, len(rawCode))
		pairAttempts++
		if pairAttempts >= 5 {
			pairHash = ""
		}
		http.Error(w, "配对码无效或已过期，请返回重试", 400)
		return
	}
	delete(forms, key)
	pairHash = ""
	code := randomString(32)
	grants[digest(code)] = authGrant{f.Values.Get("client_id"), f.Values.Get("redirect_uri"), f.Values.Get("code_challenge"), now.Add(2 * time.Minute)}
	u, _ := url.Parse(f.Values.Get("redirect_uri"))
	q := u.Query()
	q.Set("code", code)
	if s := f.Values.Get("state"); s != "" {
		q.Set("state", s)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func tokenEndpoint(w http.ResponseWriter, r *http.Request, revoke bool) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	if r.ParseForm() != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id = r.PostForm.Get("client_id")
		secret = r.PostForm.Get("client_secret")
	} else if r.PostForm.Get("client_id") != "" || r.PostForm.Get("client_secret") != "" {
		oauthError(w, 400, "invalid_request")
		return
	}
	oauthMu.Lock()
	defer oauthMu.Unlock()
	c, ok := oauthState.Clients[id]
	if !ok || (c.Method == "none" && (basic || secret != "")) || (c.Method == "client_secret_basic" && (!basic || !equal(c.Secret, digest(secret)))) || (c.Method == "client_secret_post" && (basic || !equal(c.Secret, digest(secret)))) {
		oauthError(w, 401, "invalid_client")
		return
	}
	if revoke {
		h := digest(r.PostForm.Get("token"))
		if t, ok := oauthState.Tokens[h]; ok && t.Client == id {
			old := oauthState.Tokens
			copyMap := map[string]oauthToken{}
			for k, v := range old {
				if v.Family != t.Family {
					copyMap[k] = v
				}
			}
			oauthState.Tokens = copyMap
			if saveOAuth() != nil {
				oauthState.Tokens = old
				oauthError(w, 500, "server_error")
				return
			}
		}
		w.WriteHeader(200)
		return
	}
	gt := r.PostForm.Get("grant_type")
	family := ""
	old := oauthState.Tokens
	next := map[string]oauthToken{}
	for k, v := range old {
		if v.Exp > time.Now().Unix() {
			next[k] = v
		}
	}
	switch gt {
	case "authorization_code":
		key := digest(r.PostForm.Get("code"))
		g, ok := grants[key]
		if !ok || time.Now().After(g.Exp) || g.Client != id || g.Redirect != r.PostForm.Get("redirect_uri") {
			oauthError(w, 400, "invalid_grant")
			return
		}
		verifier := r.PostForm.Get("code_verifier")
		h := sha256.Sum256([]byte(verifier))
		if !verifierRE.MatchString(verifier) || !equal(base64.RawURLEncoding.EncodeToString(h[:]), g.Challenge) {
			oauthError(w, 400, "invalid_grant")
			return
		}
		delete(grants, key)
		family = randomString(24)
	case "refresh_token":
		h := digest(r.PostForm.Get("refresh_token"))
		t, ok := next[h]
		if !ok || t.Client != id {
			oauthError(w, 400, "invalid_grant")
			return
		}
		if t.Kind == "used_refresh" {
			// Refresh token replay detected: revoke the entire token family.
			for k, v := range next {
				if v.Family == t.Family {
					delete(next, k)
				}
			}
			oauthState.Tokens = next
			_ = saveOAuth()
			logf("oauth refresh token replay detected for client=%s family revoked", id)
			oauthError(w, 400, "invalid_grant")
			return
		}
		if t.Kind != "refresh" {
			oauthError(w, 400, "invalid_grant")
			return
		}
		family = t.Family
		for k, v := range next {
			if v.Family == family && v.Kind != "used_refresh" {
				delete(next, k)
			}
		}
		next[h] = oauthToken{Client: t.Client, Kind: "used_refresh", Exp: t.Exp, Family: family}
	default:
		oauthError(w, 400, "unsupported_grant_type")
		return
	}
	access, refresh := randomString(32), randomString(32)
	now := time.Now().Unix()
	next[digest(access)] = oauthToken{id, "access", now + 3600, family}
	next[digest(refresh)] = oauthToken{id, "refresh", now + 90*86400, family}
	oauthState.Tokens = next
	if saveOAuth() != nil {
		oauthState.Tokens = old
		oauthError(w, 500, "server_error")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "refresh_token": refresh})
}
