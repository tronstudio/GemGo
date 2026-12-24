package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	jobMu         sync.Mutex
	completions   = map[string]chan struct{}{}
	cancellations = map[string]chan struct{}{}
	jobSlots      = make(chan struct{}, 16)
	errJobLimit   = errors.New("并发任务已达上限（16）")
)

func dir(n string) string { return filepath.Join(jobs, n) }

func ensure() {
	for _, n := range []string{"pending", "running", "done", "logs"} {
		_ = os.MkdirAll(dir(n), 0700)
	}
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

func cancelAllJobs(timeout time.Duration) {
	jobMu.Lock()
	dones := make([]chan struct{}, 0, len(completions))
	for _, ch := range cancellations {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	for _, done := range completions {
		dones = append(dones, done)
	}
	jobMu.Unlock()

	if len(dones) == 0 {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, done := range dones {
		select {
		case <-done:
		case <-deadline.C:
			return
		}
	}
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
