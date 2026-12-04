// Package backends spawns and tears down local model server processes
// (e.g. ollama serve). Its contract: after Stop() returns, no process this
// package started is alive, so locally loaded models release the GPU.
package backends

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"aiharness/config"
)

type proc struct {
	cmd      *exec.Cmd
	external bool          // port was already served before Start; never killed
	exited   chan struct{} // closed by the reaper goroutine after Wait
}

// Manager owns a set of local backend services.
type Manager struct {
	cfg   config.BackendsCfg
	mu    sync.Mutex
	procs map[string]*proc
	wg    sync.WaitGroup
}

func New(cfg config.BackendsCfg) *Manager {
	return &Manager{cfg: cfg, procs: map[string]*proc{}}
}

// Start launches every configured service that is not already running.
// Each service becomes its own process group so Stop can kill the whole
// tree (ollama serve forks helpers).
func (m *Manager) Start() error {
	if !m.cfg.Enabled {
		return nil
	}
	for _, s := range m.cfg.Services {
		if s.Port > 0 && portOpen(s.Port) {
			m.mu.Lock()
			m.procs[s.Name] = &proc{external: true}
			m.mu.Unlock()
			continue
		}
		if err := m.spawn(s); err != nil {
			m.Stop() // release what we already started
			return fmt.Errorf("backend %s: %w", s.Name, err)
		}
	}
	return nil
}

func (m *Manager) spawn(s config.ServiceCfg) error {
	cmd := exec.Command(s.Command, s.Args...)
	cmd.Env = append(os.Environ(), envList(s.Env)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logPath := s.LogFile
	if logPath == "" {
		logPath = fmt.Sprintf("/tmp/friday-%s.log", s.Name)
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer lf.Close()
	cmd.Stdout = lf
	cmd.Stderr = lf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.Command, err)
	}
	m.mu.Lock()
	p := &proc{cmd: cmd, exited: make(chan struct{})}
	m.procs[s.Name] = p
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		cmd.Wait() // reaped here; Stop signals the group first
		close(p.exited)
	}()

	if s.Port > 0 {
		if err := waitPort(s.Port, 45*time.Second); err != nil {
			return fmt.Errorf("port %d never opened: %w", s.Port, err)
		}
	}
	return nil
}

// Stop terminates every spawned service. Idempotent; safe to call from
// defer, signal handlers, and the normal quit path. After Stop returns,
// nothing it spawned is running (GPU released when ReleaseOnExit set).
func (m *Manager) Stop() {
	m.mu.Lock()
	procs := make([]*proc, 0, len(m.procs))
	for _, p := range m.procs {
		if p.cmd != nil && !p.external {
			procs = append(procs, p)
		}
	}
	m.procs = map[string]*proc{}
	m.mu.Unlock()

	for _, p := range procs {
		// signal the whole process group (-pgid)
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(3 * time.Second)
	for _, p := range procs {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			remaining = time.Millisecond
		}
		select {
		case <-p.exited:
		case <-time.After(remaining):
			syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			<-p.exited
		}
	}
	m.wg.Wait()
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// portOpen reports whether 127.0.0.1:port accepts a TCP connection.
func portOpen(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func waitPort(port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if portOpen(port) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("timeout after %s", timeout)
}
