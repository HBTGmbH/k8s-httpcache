//go:build linux

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The sandbox cannot be undone, so each test applies it in a child: the
// test binary re-executed with childEnv set to the JSON of a childSpec.
// The child prints one JSON probeResult per line. With helperEnv set, the
// test binary instead plays a helper the sandboxed child executes
// (varnishadm, ...): it reads the file helperEnv names and exits with the
// errno (0 on success), showing that a helper inherits the sandbox.
const (
	childEnv  = "K8S_HTTPCACHE_SANDBOX_TEST_CHILD"
	helperEnv = "K8S_HTTPCACHE_SANDBOX_TEST_HELPER"
)

type childSpec struct {
	Policy   Policy `json:"policy"`
	RW       string `json:"rw"`       // in Policy.RWDirs
	Outside  string `json:"outside"`  // a directory no rule covers, holding "secret" and "exe" (a copy of the test binary)
	RO       string `json:"ro"`       // in Policy.ROFiles
	Abstract string `json:"abstract"` // an abstract unix socket the parent listens on
	Allowed  uint16 `json:"allowed"`  // in Policy.BindTCP
	Denied   uint16 `json:"denied"`   // not in Policy.BindTCP
}

type probeResult struct {
	Probe string `json:"probe"`
	Errno string `json:"errno"` // "" on success, else e.g. "EACCES" (or the error text)
}

func TestMain(m *testing.M) {
	// The launcher tests run the test binary as the launcher, which then
	// executes it again with launchProbeEnv set.
	if len(os.Args) > 1 && os.Args[1] == LauncherArg {
		os.Exit(RunLauncher(os.Args[2:]))
	}
	if spec := os.Getenv(launchProbeEnv); spec != "" {
		os.Exit(launchProbes(spec))
	}
	if path := os.Getenv(helperEnv); path != "" {
		os.Exit(helper(path))
	}
	if spec := os.Getenv(childEnv); spec != "" {
		os.Exit(child(spec))
	}
	m.Run()
}

func helper(path string) int {
	_, err := os.ReadFile(path)
	var errno syscall.Errno
	switch {
	case err == nil:
		return 0
	case errors.As(err, &errno):
		return int(errno)
	default:
		return 255
	}
}

// child applies the sandbox and runs the probes.
func child(raw string) int {
	var s childSpec
	err := json.Unmarshal([]byte(raw), &s)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		return 2
	}
	out := json.NewEncoder(os.Stdout)
	report := func(probe string, err error) {
		eerr := out.Encode(probeResult{probe, errnoName(err)})
		if eerr != nil {
			_, _ = fmt.Fprintln(os.Stderr, eerr)
		}
	}

	// A thread that exists before the sandbox (and stays locked to its
	// goroutine) must be restricted too.
	type job struct {
		fn   func() error
		done chan error
	}
	jobs := make(chan job)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread dies with the goroutine
		for j := range jobs {
			j.done <- j.fn()
		}
	}()
	onOldThread := func(fn func() error) error {
		j := job{fn, make(chan error)}
		jobs <- j

		return <-j.done
	}
	_ = onOldThread(func() error { return nil })

	_, err = Apply(&s.Policy, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "apply:", err)

		return 3
	}

	self, _ := os.Executable()
	write := func(path string) error { return os.WriteFile(path, []byte("x"), 0o600) }
	report("write_rw", write(filepath.Join(s.RW, "new")))
	report("rename_rw", os.Rename(filepath.Join(s.RW, "new"), filepath.Join(s.RW, "new2")))
	report("remove_rw", os.Remove(filepath.Join(s.RW, "new2")))
	// The TLS certificate directory: os.MkdirTemp, then os.RemoveAll.
	report("mkdir_rw", os.Mkdir(filepath.Join(s.RW, "d"), 0o700))
	report("write_rw_subdir", write(filepath.Join(s.RW, "d", "f")))
	report("removeall_rw", os.RemoveAll(filepath.Join(s.RW, "d")))
	report("write_outside", write(filepath.Join(s.Outside, "new")))
	report("read_outside", readFile(filepath.Join(s.Outside, "secret")))
	report("read_ro", readFile(s.RO))
	f, err := os.OpenFile(s.RO, os.O_WRONLY, 0)
	if err == nil {
		_ = f.Close()
	}
	report("write_ro", err)
	report("dev_null", readWrite(os.DevNull))
	report("thread_write_outside", onOldThread(func() error { return write(filepath.Join(s.Outside, "thread")) }))
	// varnishd is outside the sandbox: the controller must still signal it.
	report("signal_parent", unix.Kill(os.Getppid(), 0))
	report("abstract_unix_outside", connectAbstract(s.Abstract))
	report("socket_mptcp", newSocket(unix.IPPROTO_MPTCP))
	report("socket_tcp", newSocket(unix.IPPROTO_TCP))
	report("io_uring", ioUringSetup())
	report("bind_allowed", bindTCP(s.Allowed))
	report("bind_denied", bindTCP(s.Denied))
	report("listen_unbound", listenUnbound())
	report("read_proc_self", readFile("/proc/self/stat"))
	// Executing: the test binary (in Policy.ExecFiles) as a helper that
	// reads a file, and a copy of it outside every rule.
	report("exec_helper_read_ro", runHelper(self, s.RO))
	report("exec_helper_read_outside", runHelper(self, filepath.Join(s.Outside, "secret")))
	report("exec_outside", runHelper(filepath.Join(s.Outside, "exe"), s.RO))
	report("thread_exec_outside", onOldThread(func() error { return runHelper(filepath.Join(s.Outside, "exe"), s.RO) }))

	return 0
}

// runHelper executes path as a helper that reads file, the way the
// controller runs varnishadm: os/exec, standard input from /dev/null.
func runHelper(path, file string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-test.run=^$")
	cmd.Env = []string{helperEnv + "=" + file}
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 && exitErr.ExitCode() < 255 {
		return syscall.Errno(exitErr.ExitCode()) //nolint:wrapcheck // compared by errno
	}

	return err //nolint:wrapcheck // compared by errno
}

func readWrite(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err //nolint:wrapcheck // compared by errno
	}

	return f.Close() //nolint:wrapcheck // compared by errno
}

// connectAbstract connects to the abstract unix socket name.
func connectAbstract(name string) error {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err //nolint:wrapcheck // compared by errno
	}
	defer func() { _ = unix.Close(fd) }()

	return unix.Connect(fd, &unix.SockaddrUnix{Name: "@" + name}) //nolint:wrapcheck // compared by errno
}

// listenUnbound listens on a socket that was never bound: the kernel binds
// it to a random port without a bind call, so Landlock never sees it.
func listenUnbound() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err //nolint:wrapcheck // compared by errno
	}
	defer func() { _ = unix.Close(fd) }()

	return unix.Listen(fd, 1) //nolint:wrapcheck // compared by errno
}

// newSocket creates (and closes) an AF_INET stream socket with proto.
func newSocket(proto int) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, proto)
	if err == nil {
		_ = unix.Close(fd)
	}

	return err //nolint:wrapcheck // compared by errno
}

// ioUringSetup creates (and closes) a one-entry io_uring.
func ioUringSetup() error {
	var params [120]byte                                                                             // struct io_uring_params, zeroed
	fd, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params[0])), 0) //nolint:gosec // G103: valid for the call
	if errno != 0 {
		return errno //nolint:wrapcheck // compared by errno
	}
	_ = unix.Close(int(fd))

	return nil
}

func readFile(path string) error {
	_, err := os.ReadFile(path)

	return err //nolint:wrapcheck // compared by errno
}

// bindTCP binds a TCP socket to 127.0.0.1:port (no listen: the seccomp
// filter refuses that whatever the port).
func bindTCP(port uint16) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	if err != nil {
		return err //nolint:wrapcheck // compared by errno
	}
	defer func() { _ = unix.Close(fd) }()

	return unix.Bind(fd, &unix.SockaddrInet4{Port: int(port), Addr: [4]byte{127, 0, 0, 1}}) //nolint:wrapcheck // compared by errno
}

func errnoName(err error) string {
	if err == nil {
		return ""
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		if n := unix.ErrnoName(errno); n != "" {
			return n
		}
	}

	return err.Error()
}

// runChild runs the sandboxed child and returns its probe results.
func runChild(t *testing.T, s *childSpec) map[string]string {
	t.Helper()
	raw, _ := json.Marshal(s) // plain strings, numbers and bools
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^$")
	cmd.Env = append(os.Environ(), childEnv+"="+string(raw))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("child: %v\nstderr:\n%s", err, stderr.String())
	}
	t.Logf("child stderr:\n%s", stderr.String())
	got := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	for sc.Scan() {
		var r probeResult
		err := json.Unmarshal(sc.Bytes(), &r)
		if err != nil {
			t.Fatalf("child output %q: %v", sc.Text(), err)
		}
		got[r.Probe] = r.Errno
	}

	return got
}

// newSpec prepares the directories, the test binary's copy outside every
// rule, an abstract unix socket and two free ports, and completes p with
// the rules the probes rely on.
func newSpec(t *testing.T, p *Policy) *childSpec {
	t.Helper()
	base := t.TempDir()
	s := &childSpec{RW: filepath.Join(base, "rw"), Outside: filepath.Join(base, "outside"), RO: filepath.Join(base, "ro", "file")}
	for _, d := range []string{s.RW, s.Outside, filepath.Dir(s.RO)} {
		mkdir(t, d)
	}
	for _, f := range []string{filepath.Join(s.Outside, "secret"), s.RO} {
		writeFile(t, f, "data", 0o600)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyFile(t, self, filepath.Join(s.Outside, "exe"))

	s.Abstract = "k8s-httpcache-sandbox-test-" + strconv.Itoa(os.Getpid()) + "-" + filepath.Base(filepath.Dir(base)) // TestX123456
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", "@"+s.Abstract)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	s.Allowed, s.Denied = freePort(t), freePort(t)
	exe, _, warn := executables(&pathResolver{}, self)
	if warn != "" {
		t.Fatal(warn)
	}
	// The loader rules FromConfig grants: the test binary is dynamically
	// linked with cgo (-race).
	p.RWDirs, p.ROFiles, p.RWFiles, p.ExecFiles, p.BindTCP = []string{s.RW}, append([]string{s.RO}, loaderFiles...), []string{os.DevNull}, exe, []uint16{s.Allowed}
	p.RODirs = slices.Clone(libDirs)
	s.Policy = *p

	return s
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	ta, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("not TCP: %v", ln.Addr())
	}

	return uint16(ta.Port)
}

// landlockABI is the ABI the sandbox will enforce (skips without Landlock).
func landlockABI(t *testing.T) int {
	t.Helper()
	kernel, abi, err := effectiveABI()
	if abi < 1 {
		t.Skipf("Landlock not available on this kernel (%v)", err)
	}
	t.Logf("Landlock ABI: kernel %d, enforced %d", kernel, abi)

	return abi
}

func expect(t *testing.T, got map[string]string, want map[string][]string) {
	t.Helper()
	for probe, ok := range want {
		e, ran := got[probe]
		if !ran {
			t.Errorf("%s: did not run", probe)

			continue
		}
		if !slices.Contains(ok, e) {
			t.Errorf("%s: %q, want one of %q", probe, e, ok)
		}
	}
}

//nolint:gochecknoglobals // probe outcomes shared by the tests
var (
	allowed = []string{""}
	eacces  = []string{"EACCES"}
	eperm   = []string{"EPERM"}
)

// unrestricted is what the file system and exec probes give without
// Landlock.
//
//nolint:gochecknoglobals // probe outcomes shared by the tests
var unrestricted = map[string][]string{
	"write_rw": allowed, "rename_rw": allowed, "remove_rw": allowed, "mkdir_rw": allowed, "write_rw_subdir": allowed,
	"removeall_rw": allowed, "write_outside": allowed, "read_outside": allowed, "read_ro": allowed, "write_ro": allowed,
	"dev_null": allowed, "thread_write_outside": allowed, "signal_parent": allowed, "abstract_unix_outside": allowed,
	"bind_allowed": allowed, "bind_denied": allowed, "read_proc_self": allowed, "exec_helper_read_ro": allowed,
	"exec_helper_read_outside": allowed, "exec_outside": allowed, "thread_exec_outside": allowed,
}

func TestSeccompOnly(t *testing.T) {
	t.Parallel()

	got := runChild(t, newSpec(t, &Policy{Seccomp: true}))
	want := map[string][]string{
		"socket_mptcp":   eperm,
		"socket_tcp":     allowed,
		"io_uring":       eperm,
		"listen_unbound": eperm,
	}
	maps.Copy(want, unrestricted)
	expect(t, got, want)
}

func TestLandlockOnly(t *testing.T) {
	t.Parallel()
	abi := landlockABI(t)

	got := runChild(t, newSpec(t, &Policy{Landlock: true}))
	want := map[string][]string{
		"write_rw":                 allowed,
		"rename_rw":                allowed,
		"remove_rw":                allowed,
		"mkdir_rw":                 allowed,
		"write_rw_subdir":          allowed,
		"removeall_rw":             allowed,
		"write_outside":            eacces,
		"read_outside":             eacces,
		"read_ro":                  allowed,
		"write_ro":                 eacces,
		"dev_null":                 allowed,
		"read_proc_self":           eacces, // no /proc/self rule in this policy
		"bind_allowed":             allowed,
		"listen_unbound":           allowed,
		"socket_mptcp":             {"", "EPROTONOSUPPORT", "ENOPROTOOPT"}, // kernel without MPTCP
		"io_uring":                 {"", "ENOSYS", "EPERM"},                // io_uring may be disabled (sysctl, container profile)
		"signal_parent":            allowed,                                // the signal scope is never handled
		"thread_write_outside":     eacces,
		"exec_helper_read_ro":      allowed,
		"exec_helper_read_outside": eacces, // the helper inherits the sandbox
		"exec_outside":             eacces,
		"thread_exec_outside":      eacces,
	}
	if abi >= 4 {
		want["bind_denied"] = eacces
	} else {
		want["bind_denied"] = allowed
	}
	if abi >= 6 {
		want["abstract_unix_outside"] = eperm
	} else {
		want["abstract_unix_outside"] = allowed
	}
	expect(t, got, want)
}

func TestLandlockAndSeccomp(t *testing.T) {
	t.Parallel()
	landlockABI(t)

	s := newSpec(t, &Policy{Landlock: true, Seccomp: true})
	s.Policy.RODirs = append(s.Policy.RODirs, "/proc/self")
	got := runChild(t, s)
	expect(t, got, map[string][]string{
		"write_outside":            eacces,
		"read_outside":             eacces,
		"read_proc_self":           allowed,
		"signal_parent":            allowed,
		"socket_mptcp":             eperm,
		"io_uring":                 eperm,
		"listen_unbound":           eperm,
		"exec_helper_read_ro":      allowed,
		"exec_helper_read_outside": eacces,
		"exec_outside":             eacces,
	})
}

func TestProcessCwd(t *testing.T) {
	t.Parallel()
	want, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err := processCwd(os.Getpid())
	if err != nil || got != want {
		t.Errorf("processCwd(self) = %q %v, want %q", got, err, want)
	}
}

func TestApplySeccompErrors(t *testing.T) {
	t.Parallel()
	if _, ok := auditArchs[runtime.GOARCH]; !ok {
		t.Skip("no seccomp filter on", runtime.GOARCH)
	}
	log := slog.New(slog.DiscardHandler)
	errInstall := errors.New("install failed")

	ok, err := applySeccomp(log, seccompKernel{available: func() error { return unix.EINVAL }})
	if ok || err != nil {
		t.Errorf("unavailable: %v %v, want a skip", ok, err)
	}
	ok, err = applySeccomp(log, seccompKernel{
		available: func() error { return nil },
		install:   func(*unix.SockFprog) (uintptr, error) { return 0, errInstall },
	})
	if ok || !errors.Is(err, errInstall) {
		t.Errorf("install error: %v %v", ok, err)
	}
	ok, err = applySeccomp(log, seccompKernel{
		available: func() error { return nil },
		install:   func(*unix.SockFprog) (uintptr, error) { return 42, nil },
	})
	if ok || !errors.Is(err, errThreadSync) {
		t.Errorf("TSYNC failure: %v %v", ok, err)
	}
	ok, err = applySeccomp(log, seccompKernel{
		available: func() error { return nil },
		install: func(prog *unix.SockFprog) (uintptr, error) {
			if prog.Len == 0 {
				return 0, errInstall
			}

			return 0, nil //nolint:nilnil // tid 0: every thread synchronised
		},
	})
	if !ok || err != nil {
		t.Errorf("success: %v %v", ok, err)
	}
}
