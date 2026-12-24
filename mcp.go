package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type wireRequest struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type wireResponse struct {
	Text  string `json:"text"`
	Error bool   `json:"error"`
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
