package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const serverVersion = "1.1.0"

var (
	home, _    = os.UserHomeDir()
	base       = filepath.Join(home, ".gemgo")
	jobs       = filepath.Join(base, "jobs")
	socketPath = filepath.Join(base, "daemon.sock")
	logMu      sync.Mutex
	writeMu    sync.Mutex
)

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

func mustRead(p string) []os.DirEntry { x, _ := os.ReadDir(p); return x }

func daemon(remote bool, listen, publicURL string, fileIPC bool) {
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
	stopIPC := make(chan struct{})
	if fileIPC {
		startFileIPC(stopIPC)
	}
	logf("daemon started pid=%d socket=%s file_ipc=%v", os.Getpid(), socketPath, fileIPC)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		logf("daemon shutting down")
		close(stopIPC)
		_ = ln.Close()
	}()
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
	shutdownRemote(3 * time.Second)
	cancelAllJobs(3 * time.Second)
	logf("daemon stopped")
}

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
		fileIPC := fs.Bool("file-ipc", false, "")
		fs.Parse(os.Args[2:])
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "invalid arguments")
			os.Exit(1)
		}
		daemon(*remote, *listen, *public, *fileIPC)
		return
	}
	stdio()
}
