//go:build !linux

package sandbox

import (
	"log/slog"
	"runtime"
)

// apply does nothing outside Linux (macOS and Windows development builds):
// Landlock and seccomp are Linux features.
func apply(_ *Policy, log *slog.Logger) (Result, error) {
	log.Debug("sandbox: not supported on this OS; nothing applied", "os", runtime.GOOS)

	return Result{}, nil
}
