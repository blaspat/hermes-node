//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows/svc"
)

// windowsServiceName is the SCM service name registered by install.ps1.
const windowsServiceName = "hermes-node"

// maybeRunAsWindowsService reports whether this process was started by the
// Windows Service Control Manager and, if so, runs the node under the SCM
// dispatcher instead of the signal-driven loop. SCM requires
// StartServiceCtrlDispatcher within ~30s of process start, so this check
// happens before runRun.
func maybeRunAsWindowsService(configPath string, stdout, stderr io.Writer) (int, bool) {
	isSvc, err := svc.IsWindowsService()
	if err != nil || !isSvc {
		return 0, false
	}
	return runAsWindowsService(configPath, stdout, stderr), true
}

func runAsWindowsService(configPath string, stdout, stderr io.Writer) int {
	// SCM launches us with no console, so os.Stdout/os.Stderr are null
	// handles. Reuse runRun's inner-daemon branch: it swaps stdout/stderr
	// for a rotating daemon.log next to config.toml.
	_ = os.Setenv("HERMES_NODE_INNER", "1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := &winServiceHandler{
		ctx:        ctx,
		cancel:     cancel,
		configPath: configPath,
		stdout:     stdout,
		stderr:     stderr,
	}
	if err := svc.Run(windowsServiceName, h); err != nil {
		fmt.Fprintf(stderr, "hermes-node: run as Windows service: %v\n", err)
		return 1
	}
	return h.code
}

// winServiceHandler adapts runRun to the SCM control protocol: report
// Running as soon as the connection loop is up, cancel the loop on Stop /
// Shutdown, and give it a bounded grace period before reporting stopped.
type winServiceHandler struct {
	ctx        context.Context
	cancel     context.CancelFunc
	configPath string
	stdout     io.Writer
	stderr     io.Writer
	code       int
}

func (h *winServiceHandler) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}

	done := make(chan int, 1)
	go func() { done <- runRun(h.ctx, h.configPath, h.stdout, h.stderr) }()

	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}

	for {
		select {
		case code := <-done:
			changes <- svc.Status{State: svc.StopPending}
			h.code = code
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				h.cancel()
				select {
				case h.code = <-done:
				case <-time.After(20 * time.Second):
					// Supervisor did not unwind in time; SCM kills it.
					h.code = 1
				}
				return false, 0
			}
		}
	}
}
