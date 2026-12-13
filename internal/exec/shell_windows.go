//go:build windows

package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Session is the Windows executor: PowerShell, one process per call.
//
// Windows has no equivalent of the bash framing protocol this package
// uses on Unix, so there is no long-lived shell process. Each Run starts
// a fresh powershell.exe inside the session's working directory and takes
// exit code / stdout / stderr straight from the process.
//
// Consequence: shell state (variables, functions, `cd`) does not survive
// between calls. Callers that need a specific directory pass `cwd` on the
// call, which the adapter turns into a `cd` prefix on the command.
type Session struct {
	id string

	mu      sync.Mutex
	psPath  string
	cwd     string
	closed  bool
	maxOut  int
	chunkW  func(ctx context.Context, data []byte, more bool) error
	chunkSz int
}

// NewSession prepares a PowerShell-backed session rooted at the first
// allowed path. sandbox is unused: the seatbelt sandbox is macOS-only and
// SandboxFor returns nil off darwin.
func NewSession(ctx context.Context, allowedPaths []string, maxOutputBytes int, sandbox *Sandbox) (*Session, error) {
	_ = ctx
	_ = sandbox

	id, err := randomID(8)
	if err != nil {
		return nil, fmt.Errorf("shell: generate session id: %w", err)
	}

	psPath, err := lookPowerShell()
	if err != nil {
		return nil, err
	}

	initialCwd := ""
	if len(allowedPaths) > 0 {
		initialCwd = allowedPaths[0]
	}
	if initialCwd == "" {
		initialCwd = os.Getenv("HERMES_CWD")
	}
	if initialCwd == "" {
		initialCwd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("shell: determine initial cwd: %w", err)
		}
	}
	if st, err := os.Stat(initialCwd); err != nil {
		return nil, fmt.Errorf("shell: initial cwd %q: %w", initialCwd, err)
	} else if !st.IsDir() {
		return nil, fmt.Errorf("shell: initial cwd %q is not a directory", initialCwd)
	}

	if maxOutputBytes <= 0 {
		maxOutputBytes = DefaultMaxOutputBytes
	}

	return &Session{
		id:     id,
		psPath: psPath,
		cwd:    initialCwd,
		maxOut: maxOutputBytes,
	}, nil
}

// lookPowerShell prefers Windows PowerShell (present on every supported
// Windows) and falls back to PowerShell 7 if it was installed instead.
func lookPowerShell() (string, error) {
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p, nil
	}
	if p, err := exec.LookPath("pwsh.exe"); err == nil {
		return p, nil
	}
	return "", errors.New("shell: powershell.exe not found in PATH")
}

// ID returns the session identifier, stable for the session's lifetime.
func (s *Session) ID() string { return s.id }

// Sandboxed is always false on Windows: no sandbox is wired up here.
func (s *Session) Sandboxed() bool { return false }

// SetChunkWriter configures the next Run to stream partial stdout via w
// in chunks of at least chunkSize bytes. The writer is consumed once.
func (s *Session) SetChunkWriter(w func(ctx context.Context, data []byte, more bool) error, chunkSize int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chunkW = w
	if chunkSize < 4096 {
		chunkSize = 4096
	}
	if chunkSize > s.maxOut {
		chunkSize = s.maxOut
	}
	s.chunkSz = chunkSize
}

// Run executes cmd with PowerShell in the session's working directory.
// The contract matches the Unix session: (stdout, stderr, exit, err),
// with err carrying ctx.Err() when the call timed out or was cancelled.
func (s *Session) Run(ctx context.Context, cmd string) (string, string, int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", "", -1, ErrClosed
	}
	dir, psPath, maxOut := s.cwd, s.psPath, s.maxOut
	cw, chunkSize := s.chunkW, s.chunkSz
	s.chunkW = nil
	s.mu.Unlock()

	stdout := &cappedWriter{limit: maxOut, chunk: cw, chunkSize: chunkSize}
	stderr := &cappedWriter{limit: maxOut}

	c := exec.CommandContext(ctx, psPath, "-NoProfile", "-NonInteractive", "-Command", cmd)
	c.Dir = dir
	c.Env = windowsEnv()
	c.Stdout = stdout
	c.Stderr = stderr

	runErr := c.Run()

	// A killed child (timeout / cancel) also surfaces as a non-zero exit;
	// report the context error so the handler can classify it as timeout.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return stdout.String(), stderr.String(), -1, ctxErr
	}
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return stdout.String(), stderr.String(), ee.ExitCode(), nil
		}
		return stdout.String(), stderr.String(), -1, fmt.Errorf("shell: run powershell: %w", runErr)
	}
	return stdout.String(), stderr.String(), 0, nil
}

// GetCwd returns the session's working directory. On Windows it never
// changes: `cd` inside a call does not persist.
func (s *Session) GetCwd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwd
}

// Close marks the session closed. There is no long-lived process to kill;
// in-flight calls finish (or are cancelled) on their own context.
func (s *Session) Close() error {
	s.mu.Lock()
	s.closed = true
	s.chunkW = nil
	s.mu.Unlock()
	return nil
}

// windowsEnvAllow is the set of environment variables the PowerShell child
// inherits. The daemon's own env (node token, keys, sentinel vars) must not
// leak into a shell the brain can drive, so this is an allowlist, not a
// denylist. Names are compared upper-case (Windows env names are
// case-insensitive).
var windowsEnvAllow = map[string]bool{
	"PATH": true, "PATHEXT": true, "COMSPEC": true, "SYSTEMROOT": true,
	"WINDIR": true, "SYSTEMDRIVE": true, "TEMP": true, "TMP": true,
	"USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true,
	"APPDATA": true, "LOCALAPPDATA": true, "PROGRAMDATA": true,
	"PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true,
	"PSMODULEPATH": true, "PROCESSOR_ARCHITECTURE": true,
	"NUMBER_OF_PROCESSORS": true, "OS": true,
}

func windowsEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		if windowsEnvAllow[strings.ToUpper(kv[:i])] {
			out = append(out, kv)
		}
	}
	return out
}
