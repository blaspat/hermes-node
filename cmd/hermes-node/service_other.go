//go:build !windows

package main

import "io"

// maybeRunAsWindowsService is a no-op off Windows.
func maybeRunAsWindowsService(configPath string, stdout, stderr io.Writer) (int, bool) {
	_ = configPath
	_ = stdout
	_ = stderr
	return 0, false
}
