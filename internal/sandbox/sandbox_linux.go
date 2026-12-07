//go:build linux

package sandbox

import (
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"time"
	"unsafe"

	"github.com/landlock-lsm/go-landlock/landlock"
	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"
	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

var errThreadSync = errors.New("a thread could not be synchronised")

func apply(p *Policy, log *slog.Logger) (Result, error) {
	var r Result
	if p.Landlock {
		abi, err := applyLandlock(p, log)
		if err != nil {
			return r, fmt.Errorf("landlock: %w", err)
		}
		r.LandlockABI = abi
	}
	if p.Seccomp {
		ok, err := applySeccomp(log, kernelSeccomp)
		if err != nil {
			return r, fmt.Errorf("seccomp: %w", err)
		}
		r.Seccomp = ok
	}

	return r, nil
}

// Landlock access rights. Execute is handled (so denied) and granted only
// on Policy.ExecFiles.
const (
	accessRO     = llsys.AccessFSReadFile | llsys.AccessFSReadDir
	accessROFile = llsys.AccessFSReadFile
	accessRWFile = llsys.AccessFSReadFile | llsys.AccessFSWriteFile | llsys.AccessFSTruncate
	accessExec   = llsys.AccessFSReadFile | llsys.AccessFSExecute
	accessRW     = llsys.AccessFSReadFile | llsys.AccessFSReadDir | llsys.AccessFSWriteFile | llsys.AccessFSTruncate |
		llsys.AccessFSMakeReg | llsys.AccessFSMakeDir | llsys.AccessFSRemoveFile | llsys.AccessFSRemoveDir
)

// llConfig handles every file system right go-landlock knows (V11; best
// effort lowers it to the kernel's), TCP bind (ABI >= 4; connect stays
// open: the API server, broadcast targets and varnishd's admin port; UDP
// stays open for DNS) and the abstract unix socket scope (ABI >= 6). The
// signal scope is not handled: varnishd is outside the sandbox, and the
// controller forwards signals to it.
var llConfig = landlock.Config{
	HandledAccessFS:  landlock.V11.HandledAccessFS,
	HandledAccessNet: llsys.AccessNetBindTCP,
	Scoped:           llsys.ScopeAbstractUnixSocket,
}.BestEffort()

// newestABI is the newest Landlock ABI go-landlock (v0.11) knows.
const newestABI = 11

// errataSignalScope is the Landlock erratum bit for the signal-scoping
// fix; go-landlock treats a kernel without it as ABI 5.
const errataSignalScope = 0x2

// effectiveABI is the Landlock ABI go-landlock enforces: the kernel's,
// capped at newestABI, and lowered from >= 6 to 5 (no IPC scopes) unless
// the kernel reports the fix for the signal-scoping erratum (mirrors
// go-landlock's internal.DetectedABIVersion). 0: no Landlock.
// It returns the kernel's ABI, the effective one and the error that made
// Landlock unavailable.
func effectiveABI() (int, int, error) {
	kernel, err := llsys.LandlockGetABIVersion()
	if err != nil || kernel < 1 {
		return kernel, 0, err //nolint:wrapcheck // the caller logs it as the reason Landlock is unavailable
	}
	effective := min(kernel, newestABI)
	if effective >= 6 {
		errata, eerr := llsys.LandlockGetErrata()
		if eerr != nil || errata&errataSignalScope == 0 {
			effective = 5
		}
	}

	return kernel, effective, nil
}

// applyLandlock returns the Landlock ABI version enforced, or 0 (with a
// warning) when the kernel has no Landlock.
func applyLandlock(p *Policy, log *slog.Logger) (int, error) {
	kernel, abi, err := effectiveABI()
	if abi < 1 {
		log.Warn("sandbox: Landlock is not available (kernel < 5.13, not enabled at boot via lsm=, or blocked by the container's seccomp profile); "+
			"file system and execute restrictions not applied", "error", err)

		return 0, nil
	}
	warmUp()
	pin(p.RWDirs, p.RODirs, p.ROFiles, p.RWFiles, p.ExecFiles)
	rules := []landlock.Rule{
		landlock.PathAccess(accessRW, p.RWDirs...),
		landlock.PathAccess(accessRO, p.RODirs...).IgnoreIfMissing(),
		landlock.PathAccess(accessROFile, p.ROFiles...).IgnoreIfMissing(),
		landlock.PathAccess(accessRWFile, p.RWFiles...).IgnoreIfMissing(),
		landlock.PathAccess(accessExec, p.ExecFiles...).IgnoreIfMissing(),
	}
	for _, port := range p.BindTCP {
		rules = append(rules, landlock.BindTCP(port))
	}
	err = llConfig.Restrict(rules...)
	if err != nil {
		return 0, err //nolint:wrapcheck // apply wraps it with "landlock:"
	}
	log.Info("sandbox: Landlock enforced", "abi", abi, "kernel_abi", kernel, "bind_tcp_restricted", abi >= 4, "ipc_scoped", abi >= 6,
		"rw_dirs", p.RWDirs, "ro_dirs", p.RODirs, "ro_files", p.ROFiles, "rw_files", p.RWFiles, "exec", p.ExecFiles, "bind_tcp", p.BindTCP)

	return abi, nil
}

// pinned holds an O_PATH descriptor on every rule path for the life of the
// process. A Landlock rule belongs to the inode it was added on, and procfs
// makes a new inode when it looks a path up again after memory pressure
// evicted the dentry: the /proc/self and /proc/stat rules (the metrics
// process collector) would silently stop matching. An open descriptor keeps
// the dentry, so the inode. Other file systems find the same inode again,
// but pinning every rule path costs a few descriptors and needs no
// per-file-system knowledge.
var pinned []int //nolint:gochecknoglobals // descriptors kept open for the life of the process

func pin(lists ...[]string) {
	for _, l := range lists {
		for _, path := range l {
			fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
			if err == nil {
				pinned = append(pinned, fd)
			}
		}
	}
}

// warmUp loads, before Landlock, what Go reads lazily from files on first
// use: the system CA pool (its certificates in /etc/ssl/certs are often
// symlinks into /usr/share; an out-of-cluster kubeconfig may rely on it)
// and the local time zone (/etc/localtime, TZ).
func warmUp() {
	_, _ = x509.SystemCertPool() // only the cached pool matters; an error just means no system roots
	_, _ = time.Now().Zone()
}

// auditArchs maps GOARCH to the AUDIT_ARCH_* value seccomp reports for
// native syscalls: the release builds' Linux targets.
var auditArchs = map[string]uint32{
	"amd64": unix.AUDIT_ARCH_X86_64,
	"arm64": unix.AUDIT_ARCH_AARCH64,
}

// seccompKernel is the kernel interface applySeccomp uses (tests replace
// it).
type seccompKernel struct {
	// available reports whether filters returning an errno can be installed.
	available func() error
	// install sets no_new_privs and installs prog on every thread (TSYNC);
	// tid is a thread that could not be synchronised.
	install func(prog *unix.SockFprog) (tid uintptr, err error)
}

var kernelSeccomp = seccompKernel{
	available: func() error {
		action := uint32(unix.SECCOMP_RET_ERRNO)
		_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_GET_ACTION_AVAIL, 0,
			uintptr(unsafe.Pointer(&action))) //nolint:gosec // G103: the kernel reads action during the call
		if errno != 0 {
			return fmt.Errorf("seccomp(SECCOMP_GET_ACTION_AVAIL): %w", errno)
		}

		return nil
	},
	install: func(prog *unix.SockFprog) (uintptr, error) {
		// no_new_privs (required for an unprivileged filter) is per thread:
		// set it on the thread that installs the filter; TSYNC then applies
		// both to every other thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
		if err != nil {
			return 0, fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS): %w", err)
		}
		tid, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC,
			uintptr(unsafe.Pointer(prog))) //nolint:gosec // G103: the kernel reads the filter during the call
		if errno != 0 {
			return 0, fmt.Errorf("seccomp(SECCOMP_SET_MODE_FILTER): %w", errno)
		}

		return tid, nil
	},
}

// applySeccomp installs the filter (sandboxFilter: listen, MPTCP sockets,
// io_uring, foreign ABIs) on every thread. It reports false (with a
// warning) when seccomp is unavailable: no filter support in the kernel,
// or seccomp(2) itself denied by a container runtime's profile.
// Availability is probed first, so a failure to install is always an
// error, never mistaken for "unavailable".
func applySeccomp(log *slog.Logger, k seccompKernel) (bool, error) {
	arch, ok := auditArchs[runtime.GOARCH]
	if !ok {
		log.Warn("sandbox: seccomp filter not available on this architecture; not applied", "arch", runtime.GOARCH)

		return false, nil
	}
	err := k.available()
	if err != nil {
		log.Warn("sandbox: seccomp is not available; filter not applied", "error", err)

		return false, nil
	}
	raw, err := bpf.Assemble(sandboxFilter(syscalls{
		auditArch: arch, listen: unix.SYS_LISTEN, socket: unix.SYS_SOCKET, socketpair: unix.SYS_SOCKETPAIR,
		ioUringSetup: unix.SYS_IO_URING_SETUP, denyX32: runtime.GOARCH == "amd64",
	}))
	if err != nil {
		return false, fmt.Errorf("assembling the filter: %w", err)
	}
	prog := make([]unix.SockFilter, len(raw))
	for i, ins := range raw {
		prog[i] = unix.SockFilter{Code: ins.Op, Jt: ins.Jt, Jf: ins.Jf, K: ins.K}
	}
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]} //nolint:gosec // G115: a handful of instructions
	tid, err := k.install(&fprog)
	runtime.KeepAlive(prog)
	switch {
	case err != nil:
		return false, err
	case tid != 0:
		// TSYNC: nothing was installed.
		return false, fmt.Errorf("%w: thread %d", errThreadSync, tid)
	}
	log.Info("sandbox: seccomp filter installed (listen, MPTCP sockets, io_uring and foreign-ABI syscalls fail with EPERM)")

	return true, nil
}
