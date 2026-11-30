package localapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/romanvolkov/flows/internal/host"
)

type sessionHost interface {
	Record() host.Record
	WaitCheckoutReady(context.Context) error
	Wait() host.Record
	WaitContext(context.Context) host.Record
	RequestStop(time.Duration) error
	Interrupt() error
	Close() error
	Preview() []byte
	PreviewFrame() []byte
}

// hostProcess is the daemon's reconnectable client for one detached flows-host.
// A process it started is reaped while this daemon lives; adopted processes are
// observed through their durable host record and control socket.
type hostProcess struct {
	stateDir    string
	expectedPID int
	cmd         *exec.Cmd
	waitDone    chan struct{}
	waitErr     error

	mu       sync.Mutex
	record   host.Record
	api      *host.ProcessAPIClient
	apiNonce string
}

func startHostProcess(binary string, args []string, cfg host.Config, env []string) (*hostProcess, error) {
	if binary == "" {
		return nil, errors.New("flows-host binary path is required")
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, fmt.Errorf("create host state directory: %w", err)
	}
	logFile, err := os.OpenFile(filepath.Join(cfg.StateDir, "host.err"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("open host log: %w", err)
	}
	if len(args) == 0 {
		args = []string{"serve", "--spec-stdin"}
	}
	cmd := exec.Command(binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout = io.Discard
	cmd.Stderr = logFile
	if env != nil {
		cmd.Env = append([]string(nil), env...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("open host launch pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = logFile.Close()
		return nil, fmt.Errorf("start flows-host: %w", err)
	}
	_ = logFile.Close()
	p := &hostProcess{stateDir: cfg.StateDir, expectedPID: cmd.Process.Pid, cmd: cmd, waitDone: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.mu.Unlock()
		close(p.waitDone)
	}()
	if err := host.EncodeProcessSpec(stdin, cfg); err != nil {
		_ = stdin.Close()
		p.killStartedProcess()
		return nil, err
	}
	if err := stdin.Close(); err != nil {
		p.killStartedProcess()
		return nil, fmt.Errorf("close host launch pipe: %w", err)
	}
	return p, nil
}

func (m *RunManager) hostBinaryPath() (string, error) {
	m.mu.Lock()
	configured := m.hostBinary
	m.mu.Unlock()
	if configured != "" {
		return configured, nil
	}
	if executable, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(executable), "flows-host")
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return candidate, nil
		}
	}
	if candidate, err := exec.LookPath("flows-host"); err == nil {
		return candidate, nil
	}
	return "", errors.New("flows-host executable not found beside flowsd or on PATH")
}

func adoptHostProcess(record host.Record, stateDir string) *hostProcess {
	return &hostProcess{stateDir: stateDir, expectedPID: record.Host.PID, record: record}
}

func (p *hostProcess) Record() host.Record {
	if current, err := host.LoadRecord(p.stateDir); err == nil {
		p.mu.Lock()
		p.record = current
		p.mu.Unlock()
		return current
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.record
}

func (p *hostProcess) apiClient() *host.ProcessAPIClient {
	record := p.Record()
	if record.SocketPath == "" || record.SessionID == "" || record.StartNonce == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.api == nil || p.apiNonce != record.StartNonce {
		if p.api != nil {
			p.api.Close()
		}
		p.api = host.NewProcessAPIClient(record.SocketPath, record.SessionID, record.StartNonce)
		p.apiNonce = record.StartNonce
	}
	return p.api
}

func (p *hostProcess) WaitCheckoutReady(ctx context.Context) error {
	readyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		record, err := host.LoadRecord(p.stateDir)
		if err == nil {
			if p.expectedPID > 0 && record.Host.PID != p.expectedPID {
				return fmt.Errorf("flows-host identity mismatch: got pid %d, want %d", record.Host.PID, p.expectedPID)
			}
			p.mu.Lock()
			p.record = record
			p.mu.Unlock()
			if record.Status == "exited" || record.ExitCode != nil {
				return nil // Short-lived harnesses can finish before the parent observes readiness.
			}
			if err := host.VerifyProcess(record.Host); err != nil {
				return fmt.Errorf("verify flows-host identity before readiness: %w", err)
			}
			if client := p.apiClient(); client != nil {
				status, stateErr := client.State(readyCtx)
				if stateErr == nil && status.Protocol == host.ProcessProtocolVersion && status.CheckoutReady {
					return nil
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read host state before readiness: %w", err)
		}
		select {
		case <-readyCtx.Done():
			return readyCtx.Err()
		case <-p.processDone():
			if record, err := host.LoadRecord(p.stateDir); err == nil && (record.Status == "exited" || record.ExitCode != nil) {
				return nil
			}
			return p.processExitError()
		case <-ticker.C:
		}
	}
}

func (p *hostProcess) processDone() <-chan struct{} {
	if p.waitDone != nil {
		return p.waitDone
	}
	return neverDone
}

var neverDone = make(chan struct{})

func (p *hostProcess) processExitError() error {
	p.mu.Lock()
	err := p.waitErr
	p.mu.Unlock()
	if err == nil {
		return errors.New("flows-host exited before writing a host record")
	}
	return fmt.Errorf("flows-host exited before readiness: %w", err)
}

func (p *hostProcess) Wait() host.Record {
	return p.WaitContext(context.Background())
}

func (p *hostProcess) WaitContext(ctx context.Context) host.Record {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if record, err := host.LoadRecord(p.stateDir); err == nil {
			p.mu.Lock()
			p.record = record
			p.mu.Unlock()
			if record.Status == "exited" || record.ExitCode != nil {
				return record
			}
		}
		select {
		case <-ctx.Done():
			return host.Record{}
		case <-p.processDone():
			if record, err := host.LoadRecord(p.stateDir); err == nil && (record.Status == "exited" || record.ExitCode != nil) {
				return record
			}
			return p.lostRecord()
		case <-ticker.C:
		}
	}
}

func (p *hostProcess) lostRecord() host.Record {
	record := p.Record()
	if record.Status == "" || record.Status == "running" || record.Status == "starting" {
		record.Status = "exited"
		code := -1
		record.ExitCode = &code
		record.ExitSignal = "flows-host exited without an exit receipt"
	}
	return record
}

func (p *hostProcess) RequestStop(grace time.Duration) error {
	client := p.apiClient()
	if client == nil {
		if record := p.Record(); record.Status == "exited" || record.ExitCode != nil {
			return nil
		}
		return errors.New("host control socket is unavailable")
	}
	if grace < 0 {
		grace = 0
	}
	if grace > 30*time.Second {
		grace = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace+5*time.Second)
	defer cancel()
	_, err := client.Command(ctx, host.ControlRequest{Action: "stop", GraceMS: int(grace / time.Millisecond)})
	if err != nil {
		if record := p.Record(); record.Status == "exited" || record.ExitCode != nil {
			return nil
		}
	}
	return err
}

func (p *hostProcess) Interrupt() error {
	client := p.apiClient()
	if client == nil {
		return errors.New("host control socket is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := client.Command(ctx, host.ControlRequest{Action: "interrupt"})
	return err
}

func (p *hostProcess) Preview() []byte {
	if client := p.apiClient(); client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		preview, err := client.Preview(ctx)
		cancel()
		if err == nil {
			return preview.Replay
		}
	}
	data, _ := os.ReadFile(filepath.Join(p.stateDir, "snapshot.bin"))
	return data
}

func (p *hostProcess) PreviewFrame() []byte {
	if client := p.apiClient(); client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		preview, err := client.Preview(ctx)
		cancel()
		if err == nil {
			return preview.Frame
		}
	}
	data, _ := os.ReadFile(filepath.Join(p.stateDir, "screen.json"))
	return data
}

func (p *hostProcess) Close() error {
	p.mu.Lock()
	api := p.api
	p.api = nil
	p.mu.Unlock()
	if api != nil {
		api.Close()
	}
	return nil
}

func (p *hostProcess) killStartedProcess() {
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	select {
	case <-p.processDone():
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.processDone():
	case <-time.After(500 * time.Millisecond):
		_ = p.cmd.Process.Kill()
		<-p.processDone()
	}
}

func (p *hostProcess) abortStartup() {
	if err := p.RequestStop(500 * time.Millisecond); err != nil {
		if record, readErr := host.LoadRecord(p.stateDir); readErr == nil && host.VerifyProcess(record.Child) == nil {
			_ = syscall.Kill(-record.Child.PGID, syscall.SIGTERM)
			deadline := time.Now().Add(750 * time.Millisecond)
			for time.Now().Before(deadline) && host.VerifyProcess(record.Child) == nil {
				time.Sleep(25 * time.Millisecond)
			}
			if host.VerifyProcess(record.Child) == nil {
				_ = syscall.Kill(-record.Child.PGID, syscall.SIGKILL)
			}
		}
	}
	p.killStartedProcess()
	_ = p.Close()
}

func (p *hostProcess) canReleaseStartupClaim() bool {
	select {
	case <-p.processDone():
	default:
		return false
	}
	record, err := host.LoadRecord(p.stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	return host.VerifyProcess(record.Host) != nil && host.VerifyProcess(record.Child) != nil
}
