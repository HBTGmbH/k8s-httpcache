// Package sandbox is the sandbox the controller applies to itself once
// varnishd is running, on Linux:
//
//   - Landlock (best effort): file access only to the paths the effective
//     configuration needs; execution only of varnishadm, varnishstat and
//     varnishncsa (and their ELF interpreter); on kernels with Landlock
//     ABI >= 4 TCP bind only to the metrics and broadcast ports; with
//     ABI >= 6 no abstract unix socket connections outside the sandbox.
//   - seccomp: listen, Multipath TCP sockets, io_uring and syscalls of a
//     foreign ABI fail with EPERM.
//
// varnishd (and the VCL compiler it runs) is started before the sandbox, so
// neither restricts it. The varnishadm, varnishstat and varnishncsa
// processes the controller starts afterwards inherit both layers, so the
// policy covers what they open too. Signals are not scoped: the controller
// must keep signalling varnishd, which is outside the sandbox.
//
// Neither layer can be undone, so only main applies them, never a test
// process. README "Process sandbox" has the rule list; keep it, and
// FromConfig, in step when the controller or a helper opens a new file
// after startup.
package sandbox

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/HBTGmbH/k8s-httpcache/internal/config"
)

// Policy is what the sandbox allows. Paths are absolute. Read-only paths
// and executables that do not exist are skipped; read-write ones must
// exist.
type Policy struct {
	// RWDirs: read, write, create, truncate and delete files and
	// directories beneath (renames only within one directory).
	RWDirs []string `json:"rwDirs"`
	// RODirs: read files and list directories beneath.
	RODirs []string `json:"roDirs"`
	// ROFiles: read these files.
	ROFiles []string `json:"roFiles"`
	// RWFiles: read and write (but not create) these files.
	RWFiles []string `json:"rwFiles"`
	// ExecFiles: read and execute these files.
	ExecFiles []string `json:"execFiles"`
	// BindTCP: the TCP ports that may be bound (the listeners'). Landlock
	// ABI >= 4.
	BindTCP []uint16 `json:"bindTcp"`

	// Warnings about the configuration found while deriving the policy;
	// Apply logs them.
	Warnings []string `json:"-"`

	Landlock bool `json:"landlock"` // apply Landlock
	Seccomp  bool `json:"seccomp"`  // apply the seccomp filter
}

// Result says which layers are in force.
type Result struct {
	// LandlockABI is the Landlock ABI version enforced (the kernel's, or 5
	// when the kernel lacks the signal-scoping fix), else 0.
	LandlockABI int
	Seccomp     bool
}

// String is the sandbox log value: "landlock:v6+seccomp", "landlock:v6",
// "seccomp" or "off".
func (r Result) String() string {
	var parts []string
	if r.LandlockABI > 0 {
		parts = append(parts, fmt.Sprintf("landlock:v%d", r.LandlockABI))
	}
	if r.Seccomp {
		parts = append(parts, "seccomp")
	}
	if len(parts) == 0 {
		return "off"
	}

	return strings.Join(parts, "+")
}

// Apply enforces p on the whole process (every thread, and every process
// started later): Landlock first, then seccomp. A layer the kernel lacks is
// logged as a warning and skipped; any other failure is returned (the
// caller should not serve). It is a no-op, logged at Debug, outside Linux.
func Apply(p *Policy, log *slog.Logger) (Result, error) {
	if !p.Landlock {
		log.Warn("--landlock=false: a hardening layer is disabled (file system, execute and bind restrictions)")
	}
	if !p.Seccomp {
		log.Warn("--seccomp=false: a hardening layer is disabled (listen, MPTCP, io_uring and foreign-ABI syscalls)")
	}
	if !p.Landlock && !p.Seccomp {
		return Result{}, nil
	}
	for _, w := range p.Warnings {
		log.Warn("sandbox: " + w) //nolint:sloglint // the warnings are fixed sentences built from configuration values
	}

	return apply(p, log)
}

// serviceAccountDir is the Kubernetes service account mount. client-go
// re-reads its token (a projected, rotating volume) for the life of the
// process.
const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// defaultWorkDirs hold varnishd's working directory (VSM files and the
// admin secret, read by varnishadm, varnishstat and varnishncsa) when -n is
// absent or a relative name: /var/lib/varnish (6.0) or
// /var/lib/varnish/varnishd (7+), and Vinyl Cache's /var/lib/vinyl-cache
// (images that package Vinyl with Varnish's state directory use
// /var/lib/varnish/vinyld).
var defaultWorkDirs = []string{"/var/lib/varnish", "/var/lib/vinyl-cache"}

// The dynamic loader reads these to start varnishadm, varnishstat and
// varnishncsa: shared libraries (glibc, musl, merged-/usr or not), the
// loader cache and musl's search path file, and the local time zone they
// print timestamps in. Missing ones are skipped.
var (
	libDirs     = []string{"/lib", "/lib64", "/usr/lib", "/usr/lib64", "/usr/local/lib", "/usr/share/zoneinfo"}
	loaderFiles = []string{"/etc/ld.so.cache", "/etc/localtime"}
	muslPaths   = "/etc/ld-musl-*.path"
)

// resolverFiles are what Go's pure-Go resolver reads, at the first lookup
// and again when they change (net/dnsclient_unix.go, hosts.go, nss.go,
// port_unix.go, lookup_unix.go): /readyz dials "localhost" on every probe.
var resolverFiles = []string{"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/services", "/etc/protocols"}

// resolverRules grants read on each of files and, when one is a symlink
// into another directory (/etc/resolv.conf -> /run/systemd/resolve/...),
// on that directory too: resolved and NetworkManager replace the file by
// rename, and a Landlock rule belongs to the replaced file. Not when the
// target's directory is "/" or a top-level one (/run would include
// /run/secrets).
func resolverRules(files []string) ([]string, []string) {
	var roFiles, roDirs []string
	for _, f := range files {
		roFiles = append(roFiles, f)
		target, err := filepath.EvalSymlinks(f)
		if err != nil {
			continue
		}
		d := filepath.Dir(target)
		if d != filepath.Dir(f) && strings.Count(d, "/") >= 2 {
			roDirs = append(roDirs, d)
		}
	}

	return roFiles, roDirs
}

// pathResolver turns configured paths into the real paths Landlock checks,
// collecting errors.
type pathResolver struct {
	errs []error
}

func (r *pathResolver) abs(path string) string {
	a, err := filepath.Abs(path)
	if err != nil {
		r.errs = append(r.errs, err)
	}

	return a
}

// resolve is abs with every symlink followed: Landlock checks the real
// path, so a rule on a link's directory would not cover its target. A
// missing file: its directory resolved.
func (r *pathResolver) resolve(path string) string {
	a := r.abs(path)
	resolved, err := filepath.EvalSymlinks(a)
	if err == nil {
		return resolved
	}
	resolved, err = filepath.EvalSymlinks(filepath.Dir(a))
	if err == nil {
		return filepath.Join(resolved, filepath.Base(a))
	}

	return a
}

// dirOf is the resolved directory that holds path, taken before path's own
// symlink is followed: a ConfigMap or Secret volume serves each key as a
// symlink through ..data into a timestamped directory that every update
// replaces, so the rule must sit on the volume's root, not on today's
// timestamped directory.
func (r *pathResolver) dirOf(path string) string {
	return r.resolve(filepath.Dir(r.abs(path)))
}

// FromConfig derives the policy from the effective configuration, the
// running varnishd's process ID (0 if unknown) and the bound listeners'
// addresses. Paths are resolved (symlinks followed) as they are now, after
// varnishd created its working directory.
func FromConfig(cfg *config.Config, varnishdPID int, listeners ...net.Addr) (Policy, error) {
	return fromConfig(cfg, func() (string, error) { return processCwd(varnishdPID) }, listeners...)
}

// processCwd is the current directory of process pid (Linux /proc).
func processCwd(pid int) (string, error) {
	if pid <= 0 {
		return "", errNoPID
	}

	return os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd") //nolint:wrapcheck // only success matters: workDirs falls back
}

var errNoPID = errors.New("no varnishd process")

// fromConfig is FromConfig with varnishd's current directory from
// varnishdCwd (tests replace it).
func fromConfig(cfg *config.Config, varnishdCwd func() (string, error), listeners ...net.Addr) (Policy, error) {
	p := Policy{Landlock: cfg.Landlock, Seccomp: cfg.Seccomp}
	r := &pathResolver{}

	// Read-write: the temp directory (rendered VCL files varnishd loads,
	// the TLS certificate directory) and varnishncsa's -w file's
	// directory (it creates the file, and reopens it after rotation).
	tmp := r.resolve(os.TempDir())
	if tmp == "/" {
		p.Warnings = append(p.Warnings, "the temp directory ($TMPDIR) is /, so Landlock grants read-write on the whole file system")
	}
	p.RWDirs = append(p.RWDirs, tmp)
	if out := cfg.VarnishncsaOutput; cfg.VarnishncsaEnabled && out != "" {
		// /dev/stdout, /dev/fd/N, /proc/self/fd/N: a stream, not a file
		// in a directory.
		dir := r.dirOf(out)
		if dir == "/" {
			p.Warnings = append(p.Warnings, fmt.Sprintf("--varnishncsa-output %q is directly under /, so Landlock grants read-write on the whole file system; "+
				"put it in a directory of its own", out))
		}
		if dir != "/dev" && dir != "/proc" && !strings.HasPrefix(dir, "/proc/") {
			p.RWDirs = append(p.RWDirs, dir)
		}
	}
	// os/exec opens /dev/null for the helpers' standard input.
	p.RWFiles = append(p.RWFiles, os.DevNull)

	// Read-only: the VCL template (re-read on every render, watched with
	// --file-watch) and the --values-dir directories, as the directories
	// that hold them.
	tmplDir := r.dirOf(cfg.VCLTemplate)
	if tmplDir == "/" {
		p.Warnings = append(p.Warnings, fmt.Sprintf("--vcl-template %q is directly under /, so Landlock grants read on the whole file system; "+
			"put it in a directory of its own", cfg.VCLTemplate))
	}
	p.RODirs = append(p.RODirs, tmplDir)
	for _, vd := range cfg.ValuesDirs {
		p.RODirs = append(p.RODirs, r.resolve(vd.Path))
	}
	p.RODirs = append(p.RODirs, workDirs(r, varnishdCwd, varnishdOpt(cfg.ExtraVarnishd, 'n'))...)
	// varnishd's -S secret file: varnishadm reads it at the path varnishd
	// was given. Its directory, like the template's: a Secret volume
	// replaces the file on every update.
	if secret := varnishdOpt(cfg.ExtraVarnishd, 'S'); secret != "" && secret != "none" {
		dir := r.dirOf(secret)
		if dir == "/" {
			p.Warnings = append(p.Warnings, fmt.Sprintf("varnishd -S %q is directly under /, so Landlock grants read on the whole file system; "+
				"put it in a directory of its own", secret))
		}
		p.RODirs = append(p.RODirs, dir)
	}
	p.RODirs = append(p.RODirs, r.resolve(serviceAccountDir))
	if kc := kubeconfigPath(); kc != "" {
		p.ROFiles = append(p.ROFiles, r.resolve(kc))
	}
	files, dirs := resolverRules(resolverFiles)
	p.ROFiles, p.RODirs = append(p.ROFiles, files...), append(p.RODirs, dirs...)
	// The Prometheus process collector reads /proc/<pid>/{stat,limits,fd/,
	// net/netstat} and /proc/stat (boot time) on every scrape.
	p.RODirs = append(p.RODirs, "/proc/self")
	p.ROFiles = append(p.ROFiles, "/proc/stat")

	// The helpers, and what the dynamic loader opens to start them.
	helpers := []string{cfg.VarnishadmPath, cfg.VarnishstatPath}
	if cfg.VarnishncsaEnabled {
		helpers = append(helpers, cfg.VarnishncsaPath)
	}
	for _, h := range helpers {
		exe, script, warn := executables(r, h)
		p.ExecFiles = append(p.ExecFiles, exe...)
		if warn != "" {
			p.Warnings = append(p.Warnings, warn)
		}
		if script {
			// A wrapper script, such as the varnish:6.0 image's varnishadm
			// (it runs basename, then /usr/bin/varnishadm): Landlock lets
			// it run, but not the programs it starts.
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s (%s) is a script; Landlock does not allow the programs it runs. "+
				"Point the --*-path flag at the binary itself (Varnish 6: --varnishadm-path=/usr/bin/varnishadm, "+
				"--varnishstat-path=/usr/bin/varnishstat, --varnishncsa-path=/usr/bin/varnishncsa)", h, exe[0]))
		}
	}
	files, dirs = loaderRules(r, p.ExecFiles)
	p.ROFiles, p.RODirs = append(p.ROFiles, files...), append(p.RODirs, dirs...)

	for _, a := range listeners {
		if ta, ok := a.(*net.TCPAddr); ok && ta.Port > 0 && ta.Port <= 65535 {
			p.BindTCP = append(p.BindTCP, uint16(ta.Port))
		}
	}

	for _, l := range []*[]string{&p.RWDirs, &p.RODirs, &p.ROFiles, &p.RWFiles, &p.ExecFiles} {
		slices.Sort(*l)
		*l = slices.Compact(*l)
	}
	slices.Sort(p.BindTCP)
	p.BindTCP = slices.Compact(p.BindTCP)

	return p, errors.Join(r.errs...)
}

// workDirs are the directories that hold varnishd's working directory
// (VSM files and the admin secret). varnishd changes into it, so its
// current directory is the answer whatever set it: -n, VARNISH_DEFAULT_N,
// or the state directory varnishd was built with. Without it (no /proc):
// -n when it is a path, else the defaults (a relative -n names a directory
// beneath them), plus VARNISH_DEFAULT_N (Varnish 7.5+) and VINYL_DEFAULT_N
// (Vinyl Cache), which replace the default.
func workDirs(r *pathResolver, varnishdCwd func() (string, error), workDir string) []string {
	cwd, err := varnishdCwd()
	if err == nil && filepath.IsAbs(cwd) {
		return []string{r.resolve(cwd)}
	}
	if filepath.IsAbs(workDir) {
		return []string{r.resolve(workDir)}
	}
	dirs := slices.Clone(defaultWorkDirs)
	for _, env := range []string{"VARNISH_DEFAULT_N", "VINYL_DEFAULT_N"} {
		if d := os.Getenv(env); filepath.IsAbs(d) {
			dirs = append(dirs, r.resolve(d))
		}
	}

	return dirs
}

// varnishdOpt returns the value of varnishd's single-letter option -flag
// in args ("-S value" or "-Svalue"; the last one wins, as in varnishd), or
// "".
func varnishdOpt(args []string, flag byte) string {
	opt := "-" + string(flag)
	val := ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == opt && i+1 < len(args):
			i++
			val = args[i]
		case strings.HasPrefix(a, opt) && len(a) > len(opt):
			val = a[len(opt):]
		}
	}

	return val
}

// loaderRules are the files and directories the dynamic loader reads to
// start the executables: the standard library directories, the loader
// cache and the local time zone (libDirs, loaderFiles), and every place a
// non-standard installation (a Varnish under /opt, say) puts libraries:
// LD_LIBRARY_PATH, each executable's RPATH and RUNPATH, the directories
// listed in /etc/ld.so.conf (glibc) and /etc/ld-musl-*.path (musl). TZ and
// TZDIR when they name a file or directory.
func loaderRules(r *pathResolver, execFiles []string) ([]string, []string) {
	files := slices.Clone(loaderFiles)
	dirs := slices.Clone(libDirs)
	dirs = append(dirs, absPathList(os.Getenv("LD_LIBRARY_PATH"))...)
	for _, exe := range execFiles {
		dirs = append(dirs, elfRunPaths(exe)...)
	}
	dirs = append(dirs, ldSoConfDirs(ldSoConf, 0)...)
	musl, _ := filepath.Glob(muslPaths) // the pattern is valid
	for _, m := range musl {
		files = append(files, m)
		raw, err := os.ReadFile(m)
		if err == nil {
			dirs = append(dirs, absPathList(strings.ReplaceAll(string(raw), "\n", ":"))...)
		}
	}
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); filepath.IsAbs(tz) {
		files = append(files, r.resolve(tz))
	}
	if tzdir := os.Getenv("TZDIR"); filepath.IsAbs(tzdir) {
		dirs = append(dirs, r.resolve(tzdir))
	}
	for i, d := range dirs {
		dirs[i] = r.resolve(d)
	}

	return files, dirs
}

// absPathList splits a ':'-separated list, keeping absolute entries (an
// empty or relative entry means the current directory to the loader, which
// no rule should grant).
func absPathList(list string) []string {
	var out []string
	for e := range strings.SplitSeq(list, ":") {
		if e = strings.TrimSpace(e); filepath.IsAbs(e) {
			out = append(out, e)
		}
	}

	return out
}

// elfRunPaths returns the directories in the DT_RPATH and DT_RUNPATH of the
// ELF file at path, with $ORIGIN expanded to the file's directory.
func elfRunPaths(path string) []string {
	f, err := elf.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []string
	for _, tag := range []elf.DynTag{elf.DT_RPATH, elf.DT_RUNPATH} {
		vals, _ := f.DynString(tag)
		for _, v := range vals {
			v = strings.ReplaceAll(strings.ReplaceAll(v, "${ORIGIN}", "$ORIGIN"), "$ORIGIN", filepath.Dir(path))
			out = append(out, absPathList(v)...)
		}
	}

	return out
}

// ldSoConf is glibc's loader configuration.
const ldSoConf = "/etc/ld.so.conf"

// maxIncludeDepth bounds nested "include" lines in ld.so.conf.
const maxIncludeDepth = 4

// ldSoConfDirs returns the library directories an ld.so.conf file lists,
// following "include <glob>" lines (relative to the file's directory).
func ldSoConfDirs(path string, depth int) []string {
	raw, err := os.ReadFile(path)
	if err != nil || depth > maxIncludeDepth {
		return nil
	}
	var out []string
	for line := range strings.Lines(string(raw)) {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.FieldsFunc(line, func(c rune) bool { return c == ' ' || c == '\t' || c == ',' || c == ':' || c == '\n' || c == '\r' })
		if len(fields) == 0 {
			continue
		}
		if fields[0] != "include" {
			out = append(out, absPathList(strings.Join(fields, ":"))...)

			continue
		}
		for _, pattern := range fields[1:] {
			if !filepath.IsAbs(pattern) {
				pattern = filepath.Join(filepath.Dir(path), pattern)
			}
			matches, _ := filepath.Glob(pattern) // a bad pattern includes nothing, as in ldconfig
			for _, m := range matches {
				out = append(out, ldSoConfDirs(m, depth+1)...)
			}
		}
	}

	return out
}

// kubeconfigPath is the kubeconfig file buildClientset falls back to
// outside a cluster, or "" in a cluster.
func kubeconfigPath() string {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return ""
	}
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		return kc
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, ".kube", "config")
}

// maxShebang bounds the "#!interpreter" line read from a script.
const maxShebang = 256

// executables are the files executing name needs execute access to: the
// file itself (found on PATH like os/exec does, symlinks resolved), its ELF
// interpreter (the dynamic loader) and, for a "#!" script, the interpreter
// and its loader. The bool reports a script; the string is a warning when
// name is not found.
func executables(r *pathResolver, name string) ([]string, bool, string) {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, false, fmt.Sprintf("%s: %v; Landlock does not allow executing it", name, err)
	}
	exe := r.resolve(path)
	files := []string{exe}
	script := false
	if interp := elfInterpreter(exe); interp != "" {
		files = append(files, r.resolve(interp))
	} else if interp := shebang(exe); interp != "" {
		script = true
		// One level: an interpreter that is itself a script is not followed.
		interp = r.resolve(interp)
		files = append(files, interp)
		if loader := elfInterpreter(interp); loader != "" {
			files = append(files, r.resolve(loader))
		}
	}

	return files, script, ""
}

// elfInterpreter returns the PT_INTERP path of the ELF file at path, or ""
// (a static binary, or not ELF).
func elfInterpreter(path string) string {
	f, err := elf.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	for _, prog := range f.Progs {
		if prog.Type != elf.PT_INTERP {
			continue
		}
		b, err := io.ReadAll(prog.Open())
		if err != nil {
			return ""
		}

		return string(bytes.TrimRight(b, "\x00"))
	}

	return ""
}

// shebang returns the interpreter path of a "#!" script, or "".
func shebang(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, maxShebang)
	n, _ := io.ReadFull(f, buf)
	line, _, _ := bytes.Cut(buf[:n], []byte("\n"))
	rest, ok := bytes.CutPrefix(line, []byte("#!"))
	if !ok {
		return ""
	}
	fields := strings.Fields(string(rest))
	if len(fields) == 0 || !filepath.IsAbs(fields[0]) {
		return ""
	}

	return fields[0]
}
