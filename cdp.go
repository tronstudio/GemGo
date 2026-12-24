package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func cdpPort() string {
	p := strings.TrimSpace(os.Getenv("GEMGO_CDP_PORT"))
	if p == "" {
		return "9222"
	}
	return p
}

func cdp() string { return "http://127.0.0.1:" + cdpPort() }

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
