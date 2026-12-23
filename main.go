package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const serverVersion = "1.0.0"

var home, _ = os.UserHomeDir()
var base = filepath.Join(home, ".gemgo")
var jobs = filepath.Join(base, "jobs")
var socketPath = filepath.Join(base, "daemon.sock")
var logMu sync.Mutex
var writeMu sync.Mutex

func logf(f string, a ...any) {
	d := filepath.Join(home, ".gemgo", "logs")
	_ = os.MkdirAll(d, 0700)
	logMu.Lock()
	defer logMu.Unlock()
	p := filepath.Join(d, "bridge.log")
	lock, err := os.OpenFile(filepath.Join(d, ".bridge.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil {
		return
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if st, err := os.Stat(p); err == nil && st.Size() > 5*1024*1024 {
		if err := os.Rename(p, p+".1"); err != nil {
			return
		}
	}
	x, _ := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if x != nil {
		fmt.Fprintf(x, time.Now().Format(time.RFC3339Nano)+" "+f+"\n", a...)
		x.Close()
	}
}
func dir(n string) string { return filepath.Join(jobs, n) }
func ensure() {
	for _, n := range []string{"pending", "running", "done", "logs", "cancel"} {
		_ = os.MkdirAll(dir(n), 0700)
	}
}
func atomicJSON(p string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	t := p + ".tmp"
	if e = os.WriteFile(t, b, 0600); e != nil {
		return e
	}
	return os.Rename(t, p)
}
func intArg(a map[string]any, k string, d int) int {
	v, ok := a[k]
	if !ok {
		return d
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		i, e := strconv.Atoi(n)
		if e == nil {
			return i
		}
	}
	return d
}
func strArg(a map[string]any, k, d string) string {
	if s, ok := a[k].(string); ok {
		return s
	}
	return d
}
func defCWD() string {
	if x := os.Getenv("GEMGO_DEFAULT_CWD"); x != "" {
		return x
	}
	return home
}
func cdpPort() string {
	p := strings.TrimSpace(os.Getenv("GEMGO_CDP_PORT"))
	if p == "" {
		return "9222"
	}
	return p
}
func cdp() string { return "http://127.0.0.1:" + cdpPort() }

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func response(id json.RawMessage, result any, errObj any) {
	m := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id)}
	if errObj != nil {
		m["error"] = errObj
	} else {
		m["result"] = result
	}
	b, e := json.Marshal(m)
	if e == nil {
		writeMu.Lock()
		os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}
}
func rpcErr(id json.RawMessage, code int, msg string) {
	response(id, nil, map[string]any{"code": code, "message": msg})
}

type wireRequest struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}
type wireResponse struct {
	Text  string `json:"text"`
	Error bool   `json:"error"`
}

func tool(name string, a map[string]any) (string, bool) {
	c, e := net.DialTimeout("unix", socketPath, 2*time.Second)
	if e != nil {
		return "本机后台执行服务无法连接: " + e.Error(), true
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if e = json.NewEncoder(c).Encode(wireRequest{name, a}); e != nil {
		return e.Error(), true
	}
	var r wireResponse
	if e = json.NewDecoder(c).Decode(&r); e != nil {
		return e.Error(), true
	}
	return r.Text, r.Error
}

var jobMu sync.Mutex
var completions = map[string]chan struct{}{}
var cancellations = map[string]chan struct{}{}
var jobSlots = make(chan struct{}, 16)
var errJobLimit = errors.New("并发任务已达上限（16）")

func daemonTool(name string, a map[string]any) (string, bool) {
	if a == nil {
		a = map[string]any{}
	}
	switch name {
	case "runner_health":
		return fmt.Sprintf("daemon_alive=true (pid=%d)", os.Getpid()), false
	case "run_shell", "run_background":
		cmd := strArg(a, "command", "")
		if strings.TrimSpace(cmd) == "" {
			return "command 不能为空", true
		}
		id, e := submit(cmd, strArg(a, "cwd", defCWD()), max(60, intArg(a, "max_seconds", 1800)))
		if e != nil {
			return e.Error(), true
		}
		jobMu.Lock()
		done := completions[id]
		jobMu.Unlock()
		if done == nil {
			done = make(chan struct{})
			close(done)
		}
		if name == "run_background" {
			return fmt.Sprintf("state=submitted job_id=%s\n请用 job_status 查看进度。", id), false
		}
		wait := max(1, min(18, intArg(a, "wait_seconds", 18)))
		select {
		case <-done:
		case <-time.After(time.Duration(wait) * time.Second):
		}
		return status(id, 120, 12000)
	case "job_status":
		return status(strArg(a, "job_id", ""), intArg(a, "tail_lines", 80), intArg(a, "max_chars", 12000))
	case "job_cancel":
		id := strArg(a, "job_id", "")
		if !validID(id) {
			return "invalid job_id", true
		}
		jobMu.Lock()
		ch, ok := cancellations[id]
		if ok {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		jobMu.Unlock()
		if !ok {
			return "任务不存在或已经结束: " + id, false
		}
		return "已发送取消信号给任务 " + id, false
	case "list_jobs":
		type item struct {
			t    time.Time
			line string
		}
		var entries []item
		for _, state := range []string{"pending", "running", "done"} {
			for _, entry := range mustRead(dir(state)) {
				if !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				path := filepath.Join(dir(state), entry.Name())
				info, e := entry.Info()
				if e != nil {
					continue
				}
				b, e := os.ReadFile(path)
				if e != nil {
					continue
				}
				var m map[string]any
				if json.Unmarshal(b, &m) != nil {
					continue
				}
				ts := info.ModTime()
				if v, ok := m["created_at"].(float64); ok {
					ts = time.Unix(0, int64(v*1e9))
				} else if v, ok := m["started_at"].(float64); ok {
					ts = time.Unix(0, int64(v*1e9))
				}
				st := state
				if state == "done" {
					st = strArg(m, "state", state)
				}
				entries = append(entries, item{ts, fmt.Sprintf("%s | %s | %s", strings.TrimSuffix(entry.Name(), ".json"), st, strArg(m, "command", ""))})
			}
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].t.After(entries[j].t) })
		cap := max(1, min(50, intArg(a, "limit", 10)))
		var lines []string
		for i, x := range entries {
			if i >= cap {
				break
			}
			lines = append(lines, x.line)
		}
		if len(lines) == 0 {
			return "当前无任务记录。", false
		}
		return strings.Join(lines, "\n"), false
	case "cdp_browser_tabs":
		return browserTabs()
	case "cdp_browser_read":
		return browserRead(a)
	}
	return "unknown tool: " + name, true
}
func status(id string, lines, chars int) (string, bool) {
	if !validID(id) {
		return "invalid job_id", true
	}
	jobMu.Lock()
	defer jobMu.Unlock()
	for _, s := range []string{"done", "running", "pending"} {
		b, e := os.ReadFile(filepath.Join(dir(s), id+".json"))
		if e != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		out := tail(id, max(1, lines), max(1, chars))
		if s == "done" {
			errLine := ""
			if errStr, ok := m["error"].(string); ok && errStr != "" {
				errLine = "error=" + errStr + "\n"
			}
			return fmt.Sprintf("state=%v exit_code=%v elapsed=%.2fs job_id=%s\n%s--- OUTPUT ---\n%s", m["state"], m["exit_code"], m["elapsed_sec"], id, errLine, out), false
		}
		return fmt.Sprintf("state=%s pid=%v job_id=%s\n--- OUTPUT SO FAR ---\n%s", s, m["pid"], id, out), false
	}
	return "未找到任务 " + id, false
}
func cdpGet(path string, v any) error {
	cl := http.Client{Timeout: 3 * time.Second}
	r, e := cl.Get(cdp() + path)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", r.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(v)
}
func cdpPages() ([]map[string]any, error) {
	var tabs []map[string]any
	if e := cdpGet("/json/list", &tabs); e != nil {
		return nil, e
	}
	var pages []map[string]any
	for _, t := range tabs {
		if t["type"] == "page" {
			pages = append(pages, t)
		}
	}
	return pages, nil
}
func browserTabs() (string, bool) {
	var v map[string]any
	if e := cdpGet("/json/version", &v); e != nil {
		return "cdp_browser=unreachable error=" + e.Error(), true
	}
	pages, e := cdpPages()
	if e != nil {
		return e.Error(), true
	}
	out := []string{fmt.Sprintf("cdp_browser=online browser=%v tabs=%d", v["Browser"], len(pages))}
	for i, t := range pages {
		out = append(out, fmt.Sprintf("[%d] %v | %v", i, t["title"], t["url"]))
	}
	return strings.Join(out, "\n"), false
}
func wsWriteFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, 0, 0)
		binary.BigEndian.PutUint16(hdr[len(hdr)-2:], uint16(n))
	default:
		hdr = append(hdr, 0x80|127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(hdr[len(hdr)-8:], uint64(n))
	}
	var mask [4]byte
	if _, e := rand.Read(mask[:]); e != nil {
		return e
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, e := w.Write(hdr); e != nil {
		return e
	}
	if n > 0 {
		if _, e := w.Write(masked); e != nil {
			return e
		}
	}
	return nil
}
func wsReadText(rw *bufio.ReadWriter, maxBytes int) ([]byte, error) {
	var msg []byte
	inFrag := false
	for {
		var h [2]byte
		if _, e := io.ReadFull(rw, h[:]); e != nil {
			return nil, e
		}
		if h[0]&0x70 != 0 {
			return nil, errors.New("unexpected websocket RSV bits")
		}
		fin := h[0]&0x80 != 0
		op := h[0] & 0x0f
		masked := h[1]&0x80 != 0
		plen := int64(h[1] & 0x7f)
		switch plen {
		case 126:
			var ext [2]byte
			if _, e := io.ReadFull(rw, ext[:]); e != nil {
				return nil, e
			}
			plen = int64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, e := io.ReadFull(rw, ext[:]); e != nil {
				return nil, e
			}
			plen = int64(binary.BigEndian.Uint64(ext[:]))
		}
		if op >= 0x8 && (!fin || plen > 125) {
			return nil, errors.New("invalid websocket control frame")
		}
		if plen < 0 || int64(len(msg))+plen > int64(maxBytes) {
			return nil, errors.New("websocket frame exceeds limit")
		}
		var mask [4]byte
		if masked {
			if _, e := io.ReadFull(rw, mask[:]); e != nil {
				return nil, e
			}
		}
		buf := make([]byte, plen)
		if _, e := io.ReadFull(rw, buf); e != nil {
			return nil, e
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			_ = wsWriteFrame(rw, 0xA, buf)
			_ = rw.Flush()
			continue
		case 0xA:
			continue
		case 0x1:
			if inFrag {
				return nil, errors.New("unexpected text frame during fragmentation")
			}
			msg = append(msg, buf...)
			if fin {
				return msg, nil
			}
			inFrag = true
		case 0x0:
			if !inFrag {
				return nil, errors.New("unexpected continuation frame")
			}
			msg = append(msg, buf...)
			if fin {
				return msg, nil
			}
		default:
			return nil, fmt.Errorf("unexpected websocket opcode %d", op)
		}
	}
}
func validateCDPWSURL(wsURL string) (*url.URL, error) {
	u, e := url.Parse(wsURL)
	if e != nil {
		return nil, e
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("refusing non-loopback CDP host %q", host)
	}
	if u.Port() != cdpPort() {
		return nil, fmt.Errorf("refusing unexpected CDP port %q (expected %s)", u.Port(), cdpPort())
	}
	return u, nil
}
func cdpEval(wsURL, expr string) (string, error) {
	u, e := validateCDPWSURL(wsURL)
	if e != nil {
		return "", e
	}
	conn, e := net.DialTimeout("tcp", net.JoinHostPort(u.Hostname(), u.Port()), 5*time.Second)
	if e != nil {
		return "", e
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var keyBytes [16]byte
	if _, e := rand.Read(keyBytes[:]); e != nil {
		return "", e
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", u.RequestURI(), u.Host, secKey)
	if _, e := io.WriteString(conn, req); e != nil {
		return "", e
	}
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	resp, e := http.ReadResponse(rw.Reader, nil)
	if e != nil {
		return "", e
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return "", fmt.Errorf("websocket upgrade HTTP %d", resp.StatusCode)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") || !strings.Contains(strings.ToLower(resp.Header.Get("Connection")), "upgrade") {
		return "", errors.New("missing websocket upgrade headers")
	}
	sum := sha1.Sum([]byte(secKey + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		return "", errors.New("invalid websocket accept key")
	}
	payload, e := json.Marshal(map[string]any{
		"id":     1,
		"method": "Runtime.evaluate",
		"params": map[string]any{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  false,
		},
	})
	if e != nil {
		return "", e
	}
	if e := wsWriteFrame(rw, 0x1, payload); e != nil {
		return "", e
	}
	if e := rw.Flush(); e != nil {
		return "", e
	}
	defer func() {
		_ = wsWriteFrame(rw, 0x8, nil)
		_ = rw.Flush()
	}()
	for {
		raw, e := wsReadText(rw, 4*1024*1024)
		if e != nil {
			return "", e
		}
		var reply struct {
			ID     int `json:"id"`
			Result struct {
				Result struct {
					Value any `json:"value"`
				} `json:"result"`
				ExceptionDetails *struct {
					Text string `json:"text"`
				} `json:"exceptionDetails"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &reply) != nil || reply.ID != 1 {
			continue
		}
		if reply.Error != nil {
			return "", errors.New(reply.Error.Message)
		}
		if reply.Result.ExceptionDetails != nil {
			return "", errors.New(reply.Result.ExceptionDetails.Text)
		}
		if s, ok := reply.Result.Result.Value.(string); ok {
			return s, nil
		}
		return "", errors.New("unexpected CDP evaluate result")
	}
}
func browserRead(a map[string]any) (string, bool) {
	pages, e := cdpPages()
	if e != nil {
		return "cdp_browser=unreachable error=" + e.Error(), true
	}
	if len(pages) == 0 {
		return "cdp_browser: no open tabs.", false
	}
	sub := strings.ToLower(strings.TrimSpace(strArg(a, "url_contains", "")))
	idx := intArg(a, "tab_index", -1)
	capChars := max(500, min(30000, intArg(a, "max_chars", 8000)))
	var target map[string]any
	if sub != "" {
		for _, p := range pages {
			if strings.Contains(strings.ToLower(fmt.Sprint(p["url"])), sub) {
				target = p
				break
			}
		}
	} else {
		if idx < 0 || idx >= len(pages) {
			idx = 0
		}
		target = pages[idx]
	}
	if target == nil {
		out := []string{"No matching tab found."}
		for i, p := range pages {
			out = append(out, fmt.Sprintf("[%d] %v", i, p["url"]))
		}
		return strings.Join(out, "\n"), false
	}
	wsURL, _ := target["webSocketDebuggerUrl"].(string)
	if wsURL == "" {
		return "target tab has no webSocketDebuggerUrl (may be attached to another debugger)", true
	}
	expr := fmt.Sprintf(`(()=>{const raw=(document.body&&document.body.innerText?document.body.innerText:'').trim();const chars=Array.from(raw);const cap=%d;const truncated=chars.length>cap;return JSON.stringify({title:document.title||'',url:location.href||'',total_len:chars.length,truncated,body:truncated?chars.slice(0,cap).join(''):raw});})()`, capChars)
	raw, e := cdpEval(wsURL, expr)
	if e != nil {
		return "failed to read browser tab: " + e.Error(), true
	}
	var page struct {
		Title     string `json:"title"`
		URL       string `json:"url"`
		TotalLen  int    `json:"total_len"`
		Truncated bool   `json:"truncated"`
		Body      string `json:"body"`
	}
	if e := json.Unmarshal([]byte(raw), &page); e != nil {
		return "failed to parse page result: " + e.Error(), true
	}
	if page.Title == "" {
		page.Title = fmt.Sprint(target["title"])
	}
	if page.URL == "" {
		page.URL = fmt.Sprint(target["url"])
	}
	bodyOut := page.Body
	if page.Truncated {
		bodyOut += "\n...(truncated)..."
	}
	return fmt.Sprintf("TITLE: %s\nURL: %s\nTEXT_LEN: %d\n--- BODY ---\n%s", page.Title, page.URL, page.TotalLen, bodyOut), false
}
func validID(s string) bool {
	return s != "" && !strings.ContainsAny(s, "/\\") && s != "." && s != ".."
}
func submit(command, cwd string, mx int) (string, error) {
	if info, e := os.Stat(cwd); e != nil || !info.IsDir() {
		cwd = home
	}
	b := make([]byte, 8)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	now := time.Now()
	id := now.Format("20060102_150405") + "_" + hex.EncodeToString(b)
	spec := map[string]any{"job_id": id, "command": command, "cwd": cwd, "max_seconds": mx, "created_at": float64(now.UnixNano()) / 1e9}
	jobMu.Lock()
	defer jobMu.Unlock()
	if len(completions) >= 16 {
		return "", errJobLimit
	}
	if e := atomicJSON(filepath.Join(dir("pending"), id+".json"), spec); e != nil {
		return "", e
	}
	completions[id] = make(chan struct{})
	cancellations[id] = make(chan struct{})
	go runJob(spec)
	return id, nil
}
func tail(id string, n, cap int) string {
	f, e := os.Open(filepath.Join(dir("logs"), id+".log"))
	if e != nil {
		return ""
	}
	defer f.Close()
	const maxRead = 128 * 1024
	if st, err := f.Stat(); err == nil && st.Size() > maxRead {
		_, _ = f.Seek(-maxRead, io.SeekEnd)
	}
	b, e := io.ReadAll(f)
	if e != nil {
		return ""
	}
	s := strings.Split(string(b), "\n")
	if n > 0 && len(s) > n {
		s = s[len(s)-n:]
	}
	v := strings.Join(s, "\n")
	runes := []rune(v)
	if cap > 0 && len(runes) > cap {
		v = "...(truncated)...\n" + string(runes[len(runes)-cap:])
	}
	return v
}
func defs() []any {
	type definition struct {
		name, desc string
		props      map[string]any
		required   []string
	}
	prop := func(t, desc string, def any) map[string]any {
		m := map[string]any{"type": t, "description": desc}
		if def != nil {
			m["default"] = def
		}
		return m
	}
	command := func() map[string]any {
		return map[string]any{"command": prop("string", "Shell command to execute", nil), "cwd": prop("string", "Working directory", defCWD())}
	}
	sh := command()
	sh["wait_seconds"] = prop("integer", "Max synchronous wait seconds (1-18); longer commands continue in background", 18)
	bg := command()
	bg["max_seconds"] = prop("integer", "Max runtime in seconds (minimum 60)", 1800)
	defs := []definition{
		{"run_shell", "Run a local macOS shell, Node, or Python command outside the sandbox. Returns output directly if finished within wait_seconds; otherwise continues in the background and returns a job_id.", sh, []string{"command"}},
		{"run_background", "Start a long-running local command immediately in the background and return a job_id.", bg, []string{"command"}},
		{"job_status", "Check status, exit code, and recent log output of a background job.", map[string]any{"job_id": prop("string", "Background job ID", nil), "tail_lines": prop("integer", "Max trailing log lines to return", 80), "max_chars": prop("integer", "Max log characters to return", 12000)}, []string{"job_id"}},
		{"list_jobs", "List running, pending, and completed background jobs from newest to oldest.", map[string]any{"limit": prop("integer", "Max jobs to return (1-50)", 10)}, nil},
		{"job_cancel", "Cancel a running or pending background job and its process group.", map[string]any{"job_id": prop("string", "Background job ID", nil)}, []string{"job_id"}},
		{"cdp_browser_tabs", "Check local Chrome CDP status and list open page tabs (index, title, URL) without stealing focus.", map[string]any{}, nil},
		{"cdp_browser_read", "Read title, URL, and text content of a local Chrome tab via CDP. Matches by url_contains first, else tab_index (default 0).", map[string]any{"url_contains": prop("string", "Case-insensitive URL substring (takes priority over tab_index)", ""), "tab_index": prop("integer", "Tab index from cdp_browser_tabs (default 0)", -1), "max_chars": prop("integer", "Max text characters to return (500-30000)", 8000)}, nil},
		{"runner_health", "Check whether the local GemGo background daemon is online.", map[string]any{}, nil},
	}
	out := []any{}
	for _, d := range defs {
		req := d.required
		if req == nil {
			req = []string{}
		}
		out = append(out, map[string]any{"name": d.name, "description": d.desc, "inputSchema": map[string]any{"type": "object", "properties": d.props, "required": req}})
	}
	return out
}
func handle(q rpc) {
	start := time.Now()
	defer func() { logf("method=%s duration=%s", q.Method, time.Since(start)) }()
	if q.JSONRPC != "2.0" {
		rpcErr(q.ID, -32600, "Invalid Request")
		return
	}
	if len(q.ID) == 0 || string(q.ID) == "null" {
		return
	}
	switch q.Method {
	case "initialize":
		var p map[string]any
		_ = json.Unmarshal(q.Params, &p)
		v := "2024-11-05"
		if x, ok := p["protocolVersion"].(string); ok && x != "" {
			v = x
		}
		logf("initialize protocolVersion=%s", v)
		response(q.ID, map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "gemgo", "version": serverVersion}}, nil)
	case "ping":
		response(q.ID, map[string]any{}, nil)
	case "tools/list":
		response(q.ID, map[string]any{"tools": defs()}, nil)
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.Unmarshal(q.Params, &p) != nil || p.Name == "" {
			rpcErr(q.ID, -32602, "Invalid params")
			return
		}
		s, b := tool(p.Name, p.Arguments)
		response(q.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}, "isError": b}, nil)
	default:
		rpcErr(q.ID, -32601, "Method not found")
	}
}
func stdio() {
	logf("stdio bridge started")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 4096), 10*1024*1024)
	var wg sync.WaitGroup
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var q rpc
		if e := json.Unmarshal(line, &q); e != nil {
			rpcErr(nil, -32700, "Parse error")
			continue
		}
		wg.Add(1)
		go func(req rpc) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logf("panic recovered method=%s err=%v", req.Method, r)
					if len(req.ID) > 0 && string(req.ID) != "null" {
						rpcErr(req.ID, -32603, "Internal error")
					}
				}
			}()
			handle(req)
		}(q)
	}
	wg.Wait()
	if e := sc.Err(); e != nil {
		logf("stdio disconnect: %v", e)
	} else {
		logf("stdio disconnect: EOF")
	}
}
func runJob(spec map[string]any) {
	jobSlots <- struct{}{}
	defer func() { <-jobSlots }()
	id := strArg(spec, "job_id", "")
	cmd := strArg(spec, "command", "")
	cwd := strArg(spec, "cwd", home)
	st := time.Now()
	jobMu.Lock()
	cancel := cancellations[id]
	done := completions[id]
	spec["started_at"] = float64(st.UnixNano()) / 1e9
	_ = atomicJSON(filepath.Join(dir("running"), id+".json"), spec)
	_ = os.Remove(filepath.Join(dir("pending"), id+".json"))
	jobMu.Unlock()
	state, reason, rc := "done", "", 0
	f, e := os.OpenFile(filepath.Join(dir("logs"), id+".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if e != nil {
		state, reason, rc = "failed", e.Error(), -1
	} else {
		c := exec.Command("/bin/bash", "-lc", cmd)
		c.Dir = cwd
		c.Env = append(os.Environ(), "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:"+os.Getenv("PATH"))
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		c.Stdout = f
		c.Stderr = f
		select {
		case <-cancel:
			state, reason, rc = "cancelled", "任务已手动取消", -15
		default:
			e = c.Start()
			if e != nil {
				state, reason, rc = "failed", e.Error(), -1
			} else {
				jobMu.Lock()
				spec["pid"] = c.Process.Pid
				_ = atomicJSON(filepath.Join(dir("running"), id+".json"), spec)
				jobMu.Unlock()
				exited := make(chan error, 1)
				go func() { exited <- c.Wait() }()
				timer := time.NewTimer(time.Duration(max(60, intArg(spec, "max_seconds", 1800))) * time.Second)
				select {
				case e = <-exited:
					if e != nil {
						state = "failed"
						var x *exec.ExitError
						if errors.As(e, &x) {
							rc = x.ExitCode()
						} else {
							rc = -1
						}
						reason = e.Error()
					}
				case <-cancel:
					state, reason, rc = "cancelled", "任务已手动取消", -15
					terminateGroup(c.Process.Pid, exited)
				case <-timer.C:
					state, reason, rc = "timeout", "任务超时", -9
					terminateGroup(c.Process.Pid, exited)
				}
				timer.Stop()
			}
		}
		f.Close()
	}
	jobMu.Lock()
	spec["state"] = state
	spec["exit_code"] = rc
	spec["error"] = reason
	spec["finished_at"] = time.Now().Unix()
	spec["elapsed_sec"] = time.Since(st).Seconds()
	_ = atomicJSON(filepath.Join(dir("done"), id+".json"), spec)
	_ = os.Remove(filepath.Join(dir("running"), id+".json"))
	delete(cancellations, id)
	delete(completions, id)
	close(done)
	jobMu.Unlock()
}
func terminateGroup(pid int, exited <-chan error) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	// Give every member of the group the full grace period, even if the leader exits first.
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	leaderExited := false
	select {
	case <-exited:
		leaderExited = true
		<-timer.C
	case <-timer.C:
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	if !leaderExited {
		<-exited
	}
}
func cleanupHistory() {
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	jobMu.Lock()
	defer jobMu.Unlock()
	for _, name := range []string{"done", "logs"} {
		for _, entry := range mustRead(dir(name)) {
			if entry.IsDir() {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			if _, active := completions[id]; active {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir("running"), id+".json")); err == nil {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir("pending"), id+".json")); err == nil {
				continue
			}
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				if err := os.Remove(filepath.Join(dir(name), entry.Name())); err != nil {
					logf("history cleanup: %v", err)
				}
			}
		}
	}
}
func daemon(remote bool, listen, publicURL string) {
	ensure()
	_ = os.MkdirAll(base, 0700)
	if c, e := net.DialTimeout("unix", socketPath, 300*time.Millisecond); e == nil {
		c.Close()
		logf("daemon already running")
		return
	}
	_ = os.Remove(socketPath)
	ln, e := net.Listen("unix", socketPath)
	if e != nil {
		logf("daemon socket error: %v", e)
		os.Exit(1)
	}
	if e = os.Chmod(socketPath, 0600); e != nil {
		ln.Close()
		os.Exit(1)
	}
	defer os.Remove(socketPath)
	cleanupHistory()
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			cleanupHistory()
		}
	}()
	// Recover persisted work before accepting requests.
	for _, entry := range mustRead(dir("running")) {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir("running"), entry.Name())
		b, e := os.ReadFile(p)
		if e != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		m["state"] = "failed"
		m["error"] = "守护进程重启，原任务状态无法恢复"
		m["exit_code"] = -1
		m["elapsed_sec"] = 0
		_ = atomicJSON(filepath.Join(dir("done"), entry.Name()), m)
		_ = os.Remove(p)
	}
	for _, entry := range mustRead(dir("pending")) {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		b, e := os.ReadFile(filepath.Join(dir("pending"), entry.Name()))
		var spec map[string]any
		if e != nil || json.Unmarshal(b, &spec) != nil {
			continue
		}
		id := strArg(spec, "job_id", "")
		if !validID(id) {
			continue
		}
		jobMu.Lock()
		completions[id] = make(chan struct{})
		cancellations[id] = make(chan struct{})
		jobMu.Unlock()
		go runJob(spec)
	}
	if remote {
		if err := startRemote(listen, publicURL); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	logf("daemon started pid=%d socket=%s", os.Getpid(), socketPath)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; ln.Close() }()
	for {
		c, e := ln.Accept()
		if e != nil {
			break
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			var req wireRequest
			if e := json.NewDecoder(c).Decode(&req); e != nil {
				return
			}
			var text string
			var failed bool
			if req.Name == "__pair" {
				text, failed = makePair()
			} else if req.Name == "__tokens" || req.Name == "__revoke_all" {
				text, failed = manageTokens(req.Name == "__revoke_all")
			} else {
				text, failed = daemonTool(req.Name, req.Args)
			}
			_ = json.NewEncoder(c).Encode(wireResponse{text, failed})
		}(c)
	}
}
func mustRead(p string) []os.DirEntry { x, _ := os.ReadDir(p); return x }
func main() {
	if len(os.Args) > 1 && (os.Args[1] == "pair" || os.Args[1] == "tokens" || os.Args[1] == "revoke-all") {
		name := map[string]string{"pair": "__pair", "tokens": "__tokens", "revoke-all": "__revoke_all"}[os.Args[1]]
		s, bad := tool(name, nil)
		if bad {
			fmt.Fprintln(os.Stderr, s)
			os.Exit(1)
		}
		fmt.Println(s)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--daemon" {
		fs := flag.NewFlagSet("daemon", flag.ExitOnError)
		remote := fs.Bool("remote", false, "")
		listen := fs.String("listen", "127.0.0.1:18765", "")
		public := fs.String("public-url", "", "")
		fs.Parse(os.Args[2:])
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "invalid arguments")
			os.Exit(1)
		}
		daemon(*remote, *listen, *public)
		return
	}
	stdio()
}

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

var oauthMu sync.Mutex
var oauthState = oauthDisk{Clients: map[string]oauthClient{}, Tokens: map[string]oauthToken{}}
var grants = map[string]authGrant{}
var forms = map[string]authForm{}
var pairHash string
var pairExpiry time.Time
var pairAttempts int
var remoteEnabled bool
var publicBase string
var hashRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var verifierRE = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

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
		if t.Exp > time.Now().Unix() {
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
	go func() {
		if e := srv.Serve(ln); e != nil && e != http.ErrServerClosed {
			logf("remote server: %v", e)
		}
	}()
	return nil
}

var rateMu sync.Mutex
var rateRequests = map[string][]time.Time{}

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
		if !ok || t.Kind != "refresh" || t.Client != id {
			oauthError(w, 400, "invalid_grant")
			return
		}
		family = t.Family
		for k, v := range next {
			if v.Family == family {
				delete(next, k)
			}
		}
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
func mcpHTTP(w http.ResponseWriter, r *http.Request, base string) {
	hdr := strings.Fields(r.Header.Get("Authorization"))
	valid := false
	if len(hdr) == 2 && strings.EqualFold(hdr[0], "Bearer") {
		oauthMu.Lock()
		t, ok := oauthState.Tokens[digest(hdr[1])]
		valid = ok && t.Kind == "access" && t.Exp > time.Now().Unix()
		oauthMu.Unlock()
	}
	if !valid {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`)
		w.WriteHeader(401)
		return
	}
	if r.Method == "DELETE" {
		w.WriteHeader(204)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var q rpc
	if json.NewDecoder(r.Body).Decode(&q) != nil {
		writeJSON(w, 400, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "Parse error"}})
		return
	}
	if q.JSONRPC != "2.0" || q.Method == "" {
		writeJSON(w, 400, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32600, "message": "Invalid Request"}})
		return
	}
	if len(q.ID) == 0 {
		w.WriteHeader(202)
		return
	}
	result := map[string]any{"jsonrpc": "2.0", "id": q.ID}
	switch q.Method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(q.Params, &p)
		if p.Version == "" {
			p.Version = "2024-11-05"
		}
		result["result"] = map[string]any{"protocolVersion": p.Version, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "gemgo", "version": serverVersion}}
	case "ping":
		result["result"] = map[string]any{}
	case "tools/list":
		result["result"] = map[string]any{"tools": defs()}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.Unmarshal(q.Params, &p) != nil || p.Name == "" {
			result["error"] = map[string]any{"code": -32602, "message": "Invalid params"}
		} else {
			s, b := daemonTool(p.Name, p.Arguments)
			if b && s == errJobLimit.Error() {
				w.Header().Set("Retry-After", "1")
				writeJSON(w, 429, map[string]any{"jsonrpc": "2.0", "id": q.ID, "error": map[string]any{"code": -32000, "message": s}})
				return
			}
			result["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}, "isError": b}
		}
	default:
		result["error"] = map[string]any{"code": -32601, "message": "Method not found"}
	}
	writeJSON(w, 200, result)
}
