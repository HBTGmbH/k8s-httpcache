//go:build !linux

package sandbox

import (
	"log/slog"
	"os"
	"os/exec"
)

// RunLauncher runs path with args unconfined: there is no Landlock outside
// Linux (the controller only uses the launcher on Linux). It returns the
// exit code.
func RunLauncher(args []string) int {
	cfg, path, rest, err := parseLauncherArgs(args)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err != nil {
		log.Error("varnishd launcher", "error", err)

		return 2
	}
	_ = cfg
	cmd := exec.Command(path, rest...) //nolint:noctx // runs for varnishd's whole life
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if err != nil {
		log.Error("varnishd launcher", "path", path, "error", err)

		return 1
	}

	return 0
}
