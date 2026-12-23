package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/internal/nodespawn"
	pitext "github.com/MichaelKinsy/PiG/internal/text"
)

// µPi: optional interactive PTY session manager (kill-switch: MICROPI_PTY=0).

const (
	defaultPTYCols         = 80
	defaultPTYRows         = 24
	maxPTYSessions         = 16
	maxPTYPendingBytes     = 256 * 1024
	defaultPTYInitialYield = 2 * time.Second
	defaultPTYWriteYield   = 250 * time.Millisecond
	defaultPTYPollYield    = 2 * time.Second
	maxPTYYield            = 30 * time.Second
	ptyIdleSettle          = 200 * time.Millisecond
	ptyExitDrainTimeout    = 200 * time.Millisecond
)

// PTYEnabled reports whether interactive PTY mode is enabled (default true; MICROPI_PTY=0 disables).
func PTYEnabled() bool {
	return os.Getenv("MICROPI_PTY") != "0"
}

type ptyStepResult struct {
	SessionID string
	Output    string
	Exited    bool
	ExitCode  int
}

type ptySession struct {
	id         string
	cwd        string
	cmd        *exec.Cmd
	master     *os.File
	closeOnce  sync.Once
	outputCh   chan struct{}
	doneCh     chan struct{}
	readerDone chan struct{}

	writeMu sync.Mutex

	mu       sync.Mutex
	pending  []byte
	exited   bool
	exitCode int
	closed   bool
}

func (s *ptySession) closeMaster() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		_ = s.master.Close()
	})
}

func (s *ptySession) killAndClose() {
	if s.cmd != nil && s.cmd.Process != nil {
		// Always signal the process group (ignoring ESRCH) even if doneCh is already closed,
		// so background descendants still holding the slave PTY open are reaped.
		_ = killProcessGroup(s.cmd.Process)
	}
	s.closeMaster()
	<-s.readerDone
	<-s.doneCh
}

func (s *ptySession) readLoop() {
	defer close(s.readerDone)
	defer s.closeMaster()
	buf := make([]byte, 4096)
	for {
		n, err := s.master.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.pending = appendBounded(s.pending, buf[:n], maxPTYPendingBytes)
			s.mu.Unlock()
			select {
			case s.outputCh <- struct{}{}:
			default:
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *ptySession) waitLoop() {
	defer close(s.doneCh)
	if s.cmd != nil && s.cmd.Process != nil {
		defer UntrackDetachedChild(s.cmd.Process)
	}
	_ = s.cmd.Wait()
	code := shellExitCode(s.cmd.ProcessState)
	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	s.mu.Unlock()
}

func (s *ptySession) takePending() (string, bool, int) {
	s.mu.Lock()
	raw := string(s.pending)
	s.pending = s.pending[:0]
	exited := s.exited
	code := s.exitCode
	s.mu.Unlock()
	return cleanPTYOutput(raw), exited, code
}

// takePendingOrFinish drains pending output without waiting when still running.
// When the process has exited, it gives readLoop a brief moment to drain final
// buffered bytes before closing master and waiting for readLoop to finish
// BEFORE taking the final pending output, preventing a tail-drop race.
func (s *ptySession) takePendingOrFinish() (string, bool, int) {
	s.mu.Lock()
	if !s.exited {
		raw := string(s.pending)
		s.pending = s.pending[:0]
		s.mu.Unlock()
		return cleanPTYOutput(raw), false, 0
	}
	s.mu.Unlock()
	drainTimer := time.NewTimer(ptyExitDrainTimeout)
	select {
	case <-s.readerDone:
		drainTimer.Stop()
	case <-drainTimer.C:
		s.closeMaster()
		<-s.readerDone
	}
	return s.takePending()
}

func (s *ptySession) waitForYield(ctx context.Context, yield time.Duration) {
	var yieldNs uint64
	if yield > 0 {
		yieldNs = uint64(yield)
	}
	yield = time.Duration(clampPositiveDuration(yieldNs, uint64(defaultPTYWriteYield), uint64(maxPTYYield)))
	maxTimer := time.NewTimer(yield)
	defer maxTimer.Stop()

	var settleTimer *time.Timer
	var settleCh <-chan time.Time
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()

	armSettle := func() {
		if settleTimer == nil {
			settleTimer = time.NewTimer(ptyIdleSettle)
			settleCh = settleTimer.C
		} else {
			if !settleTimer.Stop() {
				select {
				case <-settleTimer.C:
				default:
				}
			}
			settleTimer.Reset(ptyIdleSettle)
		}
	}

	// If unread bytes already arrived before we entered waitForYield, arm the settle timer.
	s.mu.Lock()
	hasPending := len(s.pending) > 0
	s.mu.Unlock()
	if hasPending {
		armSettle()
	}

	for {
		select {
		case <-s.doneCh:
			// Give the reader a brief moment to drain final buffered bytes before closing master.
			drainTimer := time.NewTimer(ptyExitDrainTimeout)
			select {
			case <-s.readerDone:
				drainTimer.Stop()
			case <-drainTimer.C:
				s.closeMaster()
				<-s.readerDone
			}
			return
		case <-s.outputCh:
			armSettle()
		case <-settleCh:
			return
		case <-maxTimer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// boundedDropBytes returns how many leading bytes to drop so totalBytes - drop <= maxBytes,
// returning 0 when totalBytes <= maxBytes without underflowing.
func boundedDropBytes(totalBytes, maxBytes uint64) uint64 {
	if totalBytes <= maxBytes {
		return 0
	}
	return totalBytes - maxBytes
}

func appendBounded(dst, src []byte, limit int) []byte {
	dst = append(dst, src...)
	var capBytes uint64
	if limit > 0 {
		capBytes = uint64(limit)
	}
	excess := int(boundedDropBytes(uint64(len(dst)), capBytes))
	if excess > 0 {
		// Advance past UTF-8 continuation bytes (10xxxxxx) so we never split a multi-byte rune.
		for excess < len(dst) && dst[excess]&0xc0 == 0x80 {
			excess++
		}
		remaining := len(dst) - excess
		copy(dst, dst[excess:])
		dst = dst[:remaining]
	}
	return dst
}

func cleanPTYOutput(raw string) string {
	if raw == "" {
		return ""
	}
	cleaned := pitext.SanitizeBinaryOutput(pitext.StripANSIString(raw))
	return collapseCarriageReturns(cleaned)
}

// PTYManager manages interactive PTY sessions for bash(tty: true) and write_stdin.
type PTYManager struct {
	mu            sync.Mutex
	sessions      map[string]*ptySession
	pendingStarts int
	nextID        int
	closed        bool
}

// NewPTYManager creates an empty PTYManager.
func NewPTYManager() *PTYManager {
	return &PTYManager{
		sessions: make(map[string]*ptySession),
	}
}

// CloseAll terminates and cleans up all active PTY sessions, ensuring zero leaked file descriptors.
func (m *PTYManager) CloseAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	sessions := make([]*ptySession, 0, len(m.sessions))
	for id, s := range m.sessions {
		sessions = append(sessions, s)
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		s.killAndClose()
	}
}

// ActiveCount returns the number of currently tracked PTY sessions.
func (m *PTYManager) ActiveCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// Start spawns a shell command attached to a fresh PTY, waits up to initialYield for initial output or exit,
// and either returns the completed output or keeps the session open for write_stdin.
func (m *PTYManager) Start(ctx context.Context, shell ShellConfig, command, cwd string, env []string, initialYield time.Duration) (ptyStepResult, error) {
	if m == nil {
		return ptyStepResult{}, errors.New("PTY manager is not configured")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ptyStepResult{}, errors.New("PTY manager is closed")
	}
	if len(m.sessions)+m.pendingStarts >= maxPTYSessions {
		m.mu.Unlock()
		return ptyStepResult{}, fmt.Errorf("maximum concurrent PTY sessions (%d) reached", maxPTYSessions)
	}
	m.pendingStarts++
	m.nextID++
	id := "pty" + strconv.Itoa(m.nextID)
	m.mu.Unlock()

	args := append([]string{}, shell.Args...)
	args = append(args, command)
	//nolint:gosec // G204: interactive PTY bash tool sink running model command through resolved shell.
	cmd := exec.Command(shell.Path, args...)
	cmd.Dir = cwd
	nodespawn.SetEnv(cmd, env)

	trackedDetachedChildren.spawning.RLock()
	master, err := startPTYCommand(cmd, defaultPTYCols, defaultPTYRows)
	if err == nil && cmd.Process != nil {
		TrackDetachedChild(cmd.Process)
	}
	trackedDetachedChildren.spawning.RUnlock()
	if err != nil {
		m.mu.Lock()
		m.pendingStarts--
		m.mu.Unlock()
		return ptyStepResult{}, err
	}

	sess := &ptySession{
		id:         id,
		cwd:        cwd,
		cmd:        cmd,
		master:     master,
		outputCh:   make(chan struct{}, 1),
		doneCh:     make(chan struct{}),
		readerDone: make(chan struct{}),
	}

	m.mu.Lock()
	m.pendingStarts--
	if m.closed {
		m.mu.Unlock()
		go sess.readLoop()
		go sess.waitLoop()
		sess.killAndClose()
		return ptyStepResult{}, errors.New("PTY manager is closed")
	}
	m.sessions[id] = sess
	m.mu.Unlock()

	go sess.readLoop()
	go sess.waitLoop()

	var initNs uint64
	if initialYield > 0 {
		initNs = uint64(initialYield)
	}
	initialYield = time.Duration(clampPositiveDuration(initNs, uint64(defaultPTYInitialYield), 0))
	sess.waitForYield(ctx, initialYield)

	out, exited, code := sess.takePendingOrFinish()
	if exited {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		return ptyStepResult{SessionID: id, Output: out, Exited: true, ExitCode: code}, nil
	}
	if err := ctx.Err(); err != nil {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		sess.killAndClose()
		return ptyStepResult{}, err
	}
	return ptyStepResult{SessionID: id, Output: out, Exited: false}, nil
}

// WriteAndRead writes chars (if non-empty) to the PTY session and waits up to yield for output or exit.
func (m *PTYManager) WriteAndRead(ctx context.Context, sessionID, chars string, yield time.Duration) (ptyStepResult, error) {
	if m == nil {
		return ptyStepResult{}, errors.New("PTY manager is not configured")
	}
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return ptyStepResult{}, fmt.Errorf("unknown PTY session: %s", sessionID)
	}

	if chars != "" {
		sess.writeMu.Lock()
		_, err := sess.master.WriteString(chars)
		sess.writeMu.Unlock()
		if err != nil {
			// If the process just exited (master closed / EIO before doneCh closes),
			// wait briefly for waitLoop so we surface its remaining output and exit status cleanly.
			exitWait := time.NewTimer(50 * time.Millisecond)
			select {
			case <-sess.doneCh:
				exitWait.Stop()
			case <-exitWait.C:
				return ptyStepResult{}, fmt.Errorf("write to PTY session %s: %w", sessionID, err)
			}
		}
	}

	sess.waitForYield(ctx, yield)
	out, exited, code := sess.takePendingOrFinish()
	if exited {
		m.mu.Lock()
		delete(m.sessions, sessionID)
		m.mu.Unlock()
		if sess.cwd != "" {
			InvalidateSearchCache(sess.cwd)
		}
		return ptyStepResult{SessionID: sessionID, Output: out, Exited: true, ExitCode: code}, nil
	}
	if err := ctx.Err(); err != nil {
		return ptyStepResult{}, err
	}
	return ptyStepResult{SessionID: sessionID, Output: out, Exited: false}, nil
}

// CloseSession terminates and removes a single PTY session by ID.
func (m *PTYManager) CloseSession(sessionID string) error {
	if m == nil {
		return errors.New("PTY manager is not configured")
	}
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if ok {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown PTY session: %s", sessionID)
	}
	sess.killAndClose()
	return nil
}
