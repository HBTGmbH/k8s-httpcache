//go:build linux

package sandbox

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"

	"github.com/landlock-lsm/go-landlock/landlock"
	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"
	"golang.org/x/sys/unix"
)

// accessAllFS is every file system right go-landlock knows: the complement
// of the deny list gets all of them (directories), or all that apply to a
// file (accessAllFile).
var accessAllFS = landlock.V11.HandledAccessFS //nolint:gochecknoglobals // a constant set, not exported as one by go-landlock

const accessAllFile = llsys.AccessFSExecute | llsys.AccessFSWriteFile | llsys.AccessFSReadFile | llsys.AccessFSTruncate | llsys.AccessFSIoctlDev

// launcherConfig handles every file system right (best effort lowers it to
// the kernel's ABI) and nothing else: varnishd's network, signals and IPC
// stay as they are.
var launcherConfig = landlock.Config{HandledAccessFS: accessAllFS}.BestEffort() //nolint:gochecknoglobals // see accessAllFS

// RunLauncher is the launcher (args: the arguments after LauncherArg): it
// confines itself with Landlock to everything but cfg.Deny and executes
// path with args, which keeps the confinement. It returns only on error,
// with the exit code. Without Landlock in the kernel it warns and executes
// path unconfined.
func RunLauncher(args []string) int {
	cfg, path, rest, err := parseLauncherArgs(args)
	log := launcherLogger(cfg)
	if err != nil {
		log.Error("varnishd launcher", "error", err)

		return 2
	}
	// The controller passes the name it was configured with ("vinyld"):
	// search PATH like exec.Command would. Before confining: a missing
	// program fails without restricting anything.
	resolved, err := exec.LookPath(path)
	if err != nil {
		log.Error("varnishd launcher: executing varnishd failed", "path", path, "error", err)

		return 1
	}
	err = confine(cfg, log)
	if err != nil {
		log.Error("varnishd launcher: confining varnishd failed; not starting it", "error", err)

		return 1
	}
	err = unix.Exec(resolved, append([]string{path}, rest...), os.Environ())

	log.Error("varnishd launcher: executing varnishd failed", "path", path, "error", err)

	return 1
}

func launcherLogger(cfg LauncherConfig) *slog.Logger {
	if cfg.LogJSON {
		return slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}

	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

// confine restricts the calling process to everything but cfg.Deny.
func confine(cfg LauncherConfig, log *slog.Logger) error {
	kernel, abi, err := effectiveABI()
	if abi < 1 {
		log.Warn("sandbox: Landlock is not available; varnishd is not confined (it can read the service account token)", "error", err)

		return nil
	}
	rules, err := complement(cfg.Deny)
	if err != nil {
		return err
	}
	pin(rules.Dirs, rules.Files, rules.Ancestors, cfg.Exec)
	// Everything but the deny list, except executing: only cfg.Exec.
	err = launcherConfig.Restrict(
		landlock.PathAccess(accessAllFS&^llsys.AccessFSExecute, rules.Dirs...).IgnoreIfMissing(),
		landlock.PathAccess(accessAllFile&^llsys.AccessFSExecute, rules.Files...).IgnoreIfMissing(),
		landlock.PathAccess(llsys.AccessFSReadDir, rules.Ancestors...).IgnoreIfMissing(),
		landlock.PathAccess(accessExec, cfg.Exec...).IgnoreIfMissing(),
	)
	if err != nil {
		return fmt.Errorf("landlock: %w", err)
	}
	log.Info("sandbox: varnishd confined by Landlock", "abi", abi, "kernel_abi", kernel, "deny", cfg.Deny, "exec", cfg.Exec)

	return nil
}
