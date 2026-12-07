package sandbox

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/bpf"

	"github.com/HBTGmbH/k8s-httpcache/internal/config"
)

func TestResultString(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		r    Result
		want string
	}{
		{Result{}, "off"},
		{Result{Seccomp: true}, "seccomp"},
		{Result{LandlockABI: 6}, "landlock:v6"},
		{Result{LandlockABI: 4, Seccomp: true}, "landlock:v4+seccomp"},
	} {
		if got := tc.r.String(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.r, got, tc.want)
		}
	}
}

func mkdir(t *testing.T, d string) {
	t.Helper()
	err := os.MkdirAll(d, 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	err := os.WriteFile(path, []byte(content), mode)
	if err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err != nil {
		t.Fatal(err)
	}
}

func realPath(t *testing.T, path string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

func wantContains(t *testing.T, field string, list []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(list, w) {
			t.Errorf("%s = %q, want it to contain %q", field, list, w)
		}
	}
}

func wantMissing(t *testing.T, field string, list []string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if slices.Contains(list, u) {
			t.Errorf("%s = %q, want it not to contain %q", field, list, u)
		}
	}
}

// configMapVolume lays out dir the way the kubelet mounts a ConfigMap: each
// key a symlink through ..data into a timestamped directory.
func configMapVolume(t *testing.T, dir string, files ...string) {
	t.Helper()
	ts := filepath.Join(dir, "..2026_12_07_10_00_00.1")
	mkdir(t, ts)
	symlink(t, filepath.Base(ts), filepath.Join(dir, "..data"))
	for _, f := range files {
		writeFile(t, filepath.Join(ts, f), "x", 0o644)
		symlink(t, filepath.Join("..data", f), filepath.Join(dir, f))
	}
}

func TestFromConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tmplVol := filepath.Join(root, "vcl")
	mkdir(t, tmplVol)
	configMapVolume(t, tmplVol, "vcl.tmpl")
	values := filepath.Join(root, "values")
	mkdir(t, values)
	logs := filepath.Join(root, "logs")
	mkdir(t, logs)
	bin := filepath.Join(root, "bin")
	mkdir(t, bin)
	adm := filepath.Join(bin, "varnishadm")
	writeFile(t, adm, "#!/bin/sh\nexit 0\n", 0o755)
	stat := filepath.Join(bin, "varnishstat")
	writeFile(t, stat, "", 0o755)
	ncsa := filepath.Join(bin, "varnishncsa")
	writeFile(t, ncsa, "", 0o755)
	// A symlinked helper: the rule belongs on the real file.
	link := filepath.Join(root, "varnishstat-link")
	symlink(t, stat, link)
	work := filepath.Join(root, "work")
	mkdir(t, work)
	secrets := filepath.Join(root, "secret-vol")
	mkdir(t, secrets)
	configMapVolume(t, secrets, "secret")

	cfg := &config.Config{
		Landlock:           true,
		Seccomp:            true,
		VCLTemplate:        filepath.Join(tmplVol, "vcl.tmpl"),
		ValuesDirs:         []config.ValuesDirSpec{{Name: "v", Path: values}},
		VarnishadmPath:     adm,
		VarnishstatPath:    link,
		VarnishncsaPath:    ncsa,
		VarnishncsaEnabled: true,
		VarnishncsaOutput:  filepath.Join(logs, "access.log"),
		// -n names another directory: varnishd's current directory wins.
		ExtraVarnishd: []string{"-n", "/elsewhere", "-S", filepath.Join(secrets, "secret")},
	}
	cwd := func() (string, error) { return work, nil }
	p, err := fromConfig(cfg, cwd,
		&net.TCPAddr{Port: 9101}, &net.TCPAddr{Port: 8088}, &net.TCPAddr{Port: 9101}, &net.UnixAddr{Name: "/x"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Landlock || !p.Seccomp {
		t.Errorf("layers %v %v, want both", p.Landlock, p.Seccomp)
	}
	// varnishadm is a "#!/bin/sh" script: it and /bin/sh may run (below),
	// nothing else, with a warning naming it.
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], adm) || !strings.Contains(p.Warnings[0], "is a script") {
		t.Errorf("warnings %q, want one about the varnishadm script", p.Warnings)
	}
	wantContains(t, "RWDirs", p.RWDirs, realPath(t, os.TempDir()), realPath(t, logs)) //nolint:usetesting // FromConfig grants os.TempDir itself
	wantContains(t, "RWFiles", p.RWFiles, os.DevNull)
	// The template's volume root, not the timestamped directory it resolves
	// into: the kubelet replaces that on every update.
	wantContains(t, "RODirs", p.RODirs, realPath(t, tmplVol), realPath(t, values), realPath(t, work), realPath(t, secrets), "/proc/self")
	wantMissing(t, "RODirs", p.RODirs, realPath(t, filepath.Join(tmplVol, "..data")), "/elsewhere")
	wantMissing(t, "RODirs", p.RODirs, defaultWorkDirs...)
	wantContains(t, "ROFiles", p.ROFiles, "/etc/hosts", "/etc/resolv.conf", "/proc/stat", "/etc/ld.so.cache")
	wantContains(t, "ExecFiles", p.ExecFiles, realPath(t, adm), realPath(t, stat), realPath(t, ncsa), realPath(t, "/bin/sh"))
	wantMissing(t, "ExecFiles", p.ExecFiles, link)
	if !slices.Equal(p.BindTCP, []uint16{8088, 9101}) {
		t.Errorf("BindTCP = %v, want [8088 9101]", p.BindTCP)
	}
	for name, l := range map[string][]string{"RWDirs": p.RWDirs, "RODirs": p.RODirs, "ROFiles": p.ROFiles, "ExecFiles": p.ExecFiles} {
		if !slices.IsSorted(l) || len(slices.Compact(slices.Clone(l))) != len(l) {
			t.Errorf("%s = %q, want sorted and without duplicates", name, l)
		}
	}
}

func TestFromConfigMinimal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "vcl.tmpl")
	writeFile(t, tmpl, "x", 0o644)
	bin := filepath.Join(dir, "bin")
	mkdir(t, bin)
	for _, b := range []string{"varnishadm", "varnishstat", "varnishncsa"} {
		writeFile(t, filepath.Join(bin, b), "", 0o755)
	}
	cfg := &config.Config{
		VCLTemplate:     tmpl,
		VarnishadmPath:  filepath.Join(bin, "varnishadm"),
		VarnishstatPath: filepath.Join(bin, "varnishstat"),
		VarnishncsaPath: filepath.Join(bin, "varnishncsa"),
		// Output without access logging enabled: no rule.
		VarnishncsaOutput: filepath.Join(dir, "logs", "x.log"),
	}
	p, err := FromConfig(cfg, 0) // no varnishd process: the defaults
	if err != nil {
		t.Fatal(err)
	}
	if p.Landlock || p.Seccomp {
		t.Errorf("layers %v %v, want neither", p.Landlock, p.Seccomp)
	}
	// varnishncsa is not executed without --varnishncsa-enabled.
	wantMissing(t, "ExecFiles", p.ExecFiles, realPath(t, filepath.Join(bin, "varnishncsa")))
	if len(p.Warnings) != 0 {
		t.Errorf("warnings %q, want none without a script helper", p.Warnings)
	}
	wantMissing(t, "RWDirs", p.RWDirs, realPath(t, dir)+"/logs")
	// No -n: the default working directories.
	wantContains(t, "RODirs", p.RODirs, defaultWorkDirs...)
	if len(p.BindTCP) != 0 {
		t.Errorf("BindTCP = %v, want none", p.BindTCP)
	}
}

func TestFromConfigWarnings(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		VCLTemplate:        "/k8s-httpcache-test-template.vcl", // directly under /
		VarnishadmPath:     "k8s-httpcache-test-no-such-varnishadm",
		VarnishstatPath:    "k8s-httpcache-test-no-such-varnishstat",
		VarnishncsaEnabled: true,
		VarnishncsaPath:    "k8s-httpcache-test-no-such-varnishncsa",
		VarnishncsaOutput:  "/dev/stdout",          // a stream: no rule
		ExtraVarnishd:      []string{"-S", "none"}, // no secret file
	}
	p, err := FromConfig(cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) != 4 {
		t.Fatalf("warnings %q, want 4", p.Warnings)
	}
	if !strings.Contains(p.Warnings[0], "directly under /") {
		t.Errorf("warning %q", p.Warnings[0])
	}
	for _, w := range p.Warnings[1:] {
		if !strings.Contains(w, "does not allow executing it") {
			t.Errorf("warning %q", w)
		}
	}
	if len(p.ExecFiles) != 0 {
		t.Errorf("ExecFiles = %q, want none", p.ExecFiles)
	}
	wantMissing(t, "RWDirs", p.RWDirs, "/dev")
}

func TestFromConfigNCSAOutputUnderRoot(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		VCLTemplate:        filepath.Join(t.TempDir(), "vcl.tmpl"),
		VarnishncsaEnabled: true,
		VarnishncsaOutput:  "/k8s-httpcache-test-access.log",
		ExtraVarnishd:      []string{"-S/k8s-httpcache-test-secret"},
	}
	p, err := FromConfig(cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--varnishncsa-output", "varnishd -S"} {
		if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
			t.Errorf("warnings %q, want one about %s", p.Warnings, want)
		}
	}
	wantContains(t, "RWDirs", p.RWDirs, "/")
}

func noCwd() (string, error) { return "", errNoPID }

func TestWorkDirs(t *testing.T) {
	t.Parallel()
	r := &pathResolver{}
	dir := t.TempDir()
	cwd := t.TempDir()
	if got := workDirs(r, func() (string, error) { return cwd, nil }, dir); !slices.Equal(got, []string{realPath(t, cwd)}) {
		t.Errorf("varnishd's cwd: %q, want only it", got)
	}
	if got := workDirs(r, noCwd, dir); !slices.Equal(got, []string{realPath(t, dir)}) {
		t.Errorf("absolute -n: %q", got)
	}
	// A relative -n names a directory beneath the default.
	if got := workDirs(r, noCwd, "myinst"); !slices.Equal(got[:len(defaultWorkDirs)], defaultWorkDirs) {
		t.Errorf("relative -n: %q", got)
	}
	_, err := processCwd(0)
	if err == nil {
		t.Error("processCwd(0): no error")
	}
}

func TestVarnishdOpt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"-S", "/s"}, "/s"},
		{[]string{"-S/s"}, "/s"},
		{[]string{"-p", "x=1", "-S", "/a", "-S", "/b"}, "/b"}, // the last one wins
		{[]string{"-S"}, ""},              // no value
		{[]string{"-s", "malloc,1m"}, ""}, // case matters
	} {
		if got := varnishdOpt(tc.args, 'S'); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestLdSoConfDirs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	confD := filepath.Join(dir, "ld.so.conf.d")
	mkdir(t, confD)
	writeFile(t, filepath.Join(dir, "ld.so.conf"), "# comment\n/opt/a/lib\ninclude ld.so.conf.d/*.conf\nrelative/lib\n", 0o644)
	writeFile(t, filepath.Join(confD, "varnish.conf"), "/opt/varnish/lib  # trailing\n/opt/x:/opt/y\ninclude "+filepath.Join(dir, "ld.so.conf")+"\n", 0o644)
	got := ldSoConfDirs(filepath.Join(dir, "ld.so.conf"), 0)
	// The self-include recurses until the depth limit; every level lists
	// the same directories.
	got = slices.Compact(slices.Sorted(slices.Values(got)))
	if want := []string{"/opt/a/lib", "/opt/varnish/lib", "/opt/x", "/opt/y"}; !slices.Equal(got, want) {
		t.Errorf("ldSoConfDirs = %q, want %q", got, want)
	}
	if got := ldSoConfDirs(filepath.Join(dir, "missing"), 0); got != nil {
		t.Errorf("missing file: %q", got)
	}
}

func TestLoaderRulesEnv(t *testing.T) {
	dir := realPath(t, t.TempDir())
	zone := filepath.Join(dir, "zone")
	writeFile(t, zone, "", 0o644)
	t.Setenv("LD_LIBRARY_PATH", "/opt/lib1::relative:/opt/lib2")
	t.Setenv("TZ", ":"+zone)
	t.Setenv("TZDIR", dir)
	files, dirs := loaderRules(&pathResolver{}, nil)
	wantContains(t, "dirs", dirs, "/opt/lib1", "/opt/lib2", dir, "/usr/lib")
	wantMissing(t, "dirs", dirs, "relative")
	wantContains(t, "files", files, zone, "/etc/ld.so.cache")
	t.Setenv("TZ", "Europe/Berlin") // a zone name: beneath /usr/share/zoneinfo or TZDIR
	files, _ = loaderRules(&pathResolver{}, nil)
	wantMissing(t, "files", files, "Europe/Berlin")
}

func TestWorkDirsDefaultEnv(t *testing.T) {
	dir := t.TempDir()
	vinyl := t.TempDir()
	t.Setenv("VARNISH_DEFAULT_N", dir)
	t.Setenv("VINYL_DEFAULT_N", vinyl)
	got := workDirs(&pathResolver{}, noCwd, "")
	if want := append(slices.Clone(defaultWorkDirs), realPath(t, dir), realPath(t, vinyl)); !slices.Equal(got, want) {
		t.Errorf("workDirs = %q, want %q", got, want)
	}
	t.Setenv("VARNISH_DEFAULT_N", "relative") // a name: beneath the defaults
	t.Setenv("VINYL_DEFAULT_N", "")
	if got := workDirs(&pathResolver{}, noCwd, ""); !slices.Equal(got, defaultWorkDirs) {
		t.Errorf("workDirs = %q, want %q", got, defaultWorkDirs)
	}
}

func TestKubeconfigPath(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	if got := kubeconfigPath(); got != "" {
		t.Errorf("in cluster: %q, want none", got)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "/x/config")
	if got := kubeconfigPath(); got != "/x/config" {
		t.Errorf("KUBECONFIG: %q", got)
	}
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", "/home/u")
	if got := kubeconfigPath(); got != "/home/u/.kube/config" {
		t.Errorf("default: %q", got)
	}
}

func TestResolverRules(t *testing.T) {
	t.Parallel()
	dir := realPath(t, t.TempDir()) // macOS: /var -> /private/var
	etc := filepath.Join(dir, "etc")
	runDir := filepath.Join(dir, "run", "resolve")
	mkdir(t, etc)
	mkdir(t, runDir)
	writeFile(t, filepath.Join(runDir, "resolv.conf"), "x", 0o644)
	symlink(t, filepath.Join(runDir, "resolv.conf"), filepath.Join(etc, "resolv.conf"))
	writeFile(t, filepath.Join(etc, "hosts"), "x", 0o644)
	files, dirs := resolverRules([]string{filepath.Join(etc, "resolv.conf"), filepath.Join(etc, "hosts"), filepath.Join(etc, "missing")})
	if len(files) != 3 {
		t.Errorf("files %q", files)
	}
	if !slices.Equal(dirs, []string{realPath(t, runDir)}) {
		t.Errorf("dirs %q, want the symlink target's directory", dirs)
	}
	// A target in a top-level directory is not granted.
	_, dirs = resolverRules([]string{"/k8s-httpcache-test-missing"})
	if len(dirs) != 0 {
		t.Errorf("dirs %q", dirs)
	}
}

// minimalELF is a 64-bit little-endian ELF file with one PT_INTERP program
// header naming interp (or none when interp is "").
func minimalELF(interp string) []byte {
	const ehdrSize, phdrSize = 64, 56
	var b bytes.Buffer
	le := binary.LittleEndian
	ident := [16]byte{0x7f, 'E', 'L', 'F', 2 /* 64-bit */, 1 /* LE */, 1 /* version */}
	_, _ = b.Write(ident[:])
	phnum := uint16(0)
	if interp != "" {
		phnum = 1
	}
	_ = binary.Write(&b, le, struct {
		Type, Machine                       uint16
		Version                             uint32
		Entry, Phoff, Shoff                 uint64
		Flags                               uint32
		Ehsize, Phentsize, Phnum, Shentsize uint16
		Shnum, Shstrndx                     uint16
	}{2, 62, 1, 0, ehdrSize, 0, 0, ehdrSize, phdrSize, phnum, 64, 0, 0})
	if interp != "" {
		data := append([]byte(interp), 0)
		_ = binary.Write(&b, le, struct {
			Type, Flags                             uint32
			Off, Vaddr, Paddr, Filesz, Memsz, Align uint64
		}{3 /* PT_INTERP */, 4, ehdrSize + phdrSize, 0, 0, uint64(len(data)), uint64(len(data)), 1})
		_, _ = b.Write(data)
	}

	return b.Bytes()
}

// runpathELF is a 64-bit little-endian ELF file whose dynamic section has
// a DT_RUNPATH of runpath (sections only, no program headers).
func runpathELF(runpath string) []byte {
	const ehdrSize, shdrSize = 64, 64
	le := binary.LittleEndian
	dynstr := append(append([]byte{0}, runpath...), 0)
	dynOff := ehdrSize + (len(dynstr)+7)/8*8
	dynamic := make([]byte, 32) // {DT_RUNPATH, 1}, {DT_NULL, 0}
	le.PutUint64(dynamic[0:], uint64(elf.DT_RUNPATH))
	le.PutUint64(dynamic[8:], 1)
	shOff := dynOff + len(dynamic)

	var b bytes.Buffer
	ident := [16]byte{0x7f, 'E', 'L', 'F', 2, 1, 1}
	_, _ = b.Write(ident[:])
	_ = binary.Write(&b, le, struct {
		Type, Machine                       uint16
		Version                             uint32
		Entry, Phoff, Shoff                 uint64
		Flags                               uint32
		Ehsize, Phentsize, Phnum, Shentsize uint16
		Shnum, Shstrndx                     uint16
	}{3, 62, 1, 0, 0, uint64(shOff), 0, ehdrSize, 56, 0, shdrSize, 3, 0})
	_, _ = b.Write(dynstr)
	_, _ = b.Write(make([]byte, dynOff-b.Len()))
	_, _ = b.Write(dynamic)
	type shdr struct {
		Name, Type             uint32
		Flags, Addr, Off, Size uint64
		Link, Info             uint32
		Addralign, Entsize     uint64
	}
	for _, sh := range []shdr{
		{},
		{Type: uint32(elf.SHT_STRTAB), Off: ehdrSize, Size: uint64(len(dynstr)), Addralign: 1},
		{Type: uint32(elf.SHT_DYNAMIC), Off: uint64(dynOff), Size: uint64(len(dynamic)), Link: 1, Addralign: 8, Entsize: 16},
	} {
		_ = binary.Write(&b, le, sh)
	}

	return b.Bytes()
}

func TestElfRunPaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "varnishadm")
	writeFile(t, exe, string(runpathELF("$ORIGIN/../lib:/opt/varnish/lib:relative:${ORIGIN}")), 0o755)
	got := elfRunPaths(exe)
	if want := []string{dir + "/../lib", "/opt/varnish/lib", dir}; !slices.Equal(got, want) {
		t.Errorf("elfRunPaths = %q, want %q", got, want)
	}
	// Through loaderRules: resolved.
	_, dirs := loaderRules(&pathResolver{}, []string{exe})
	wantContains(t, "dirs", dirs, filepath.Join(realPath(t, dir), "..", "lib"), "/opt/varnish/lib")
	if got := elfRunPaths(filepath.Join(dir, "missing")); got != nil {
		t.Errorf("missing file: %q", got)
	}
}

func TestExecutables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	loader := filepath.Join(dir, "ld.so")
	writeFile(t, loader, "", 0o755)
	dynamic := filepath.Join(dir, "dynamic")
	err := os.WriteFile(dynamic, minimalELF(loader), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	static := filepath.Join(dir, "static")
	err = os.WriteFile(static, minimalELF(""), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	// A script whose interpreter is the dynamic ELF: both, and its loader.
	script := filepath.Join(dir, "script")
	writeFile(t, script, "#! "+dynamic+" -x\n", 0o755)
	relScript := filepath.Join(dir, "rel")
	writeFile(t, relScript, "#!sh\n", 0o755)

	r := &pathResolver{}
	for _, tc := range []struct {
		name   string
		want   []string
		script bool
	}{
		{dynamic, []string{dynamic, loader}, false},
		{static, []string{static}, false},
		{script, []string{script, dynamic, loader}, true},
		{relScript, []string{relScript}, false}, // not a valid "#!" line for the kernel
	} {
		got, isScript, warn := executables(r, tc.name)
		want := make([]string, len(tc.want))
		for i, w := range tc.want {
			want[i] = realPath(t, w)
		}
		if warn != "" || !slices.Equal(got, want) || isScript != tc.script {
			t.Errorf("%s: %q %v %q, want %q %v", filepath.Base(tc.name), got, isScript, warn, want, tc.script)
		}
	}
	got, _, warn := executables(r, filepath.Join(dir, "missing"))
	if got != nil || warn == "" {
		t.Errorf("missing: %q %q", got, warn)
	}
}

func TestApplyOff(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	r, err := Apply(&Policy{Warnings: []string{"not logged"}}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil || r != (Result{}) {
		t.Fatalf("%+v %v", r, err)
	}
	for _, want := range []string{"--landlock=false", "--seccomp=false"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log %q, want %q", logs.String(), want)
		}
	}
	if strings.Contains(logs.String(), "not logged") {
		t.Errorf("log %q: policy warnings logged with both layers off", logs.String())
	}
}

// The seccomp program, run in x/net/bpf's VM for both release
// architectures. The VM loads words big-endian (the kernel: native order),
// so the test encodes seccomp_data's 32-bit words big-endian.
func TestSandboxFilter(t *testing.T) {
	t.Parallel()

	const (
		archX86_64  = 0xc000003e // AUDIT_ARCH_X86_64
		archAArch64 = 0xc00000b7 // AUDIT_ARCH_AARCH64
		archI386    = 0x40000003 // AUDIT_ARCH_I386
		archARM     = 0x40000028 // AUDIT_ARCH_ARM
		deny        = seccompRetErrno | errnoEPERM
		allow       = seccompRetAllow
		tcp, udp    = 6, 17 // IPPROTO_TCP, IPPROTO_UDP
	)
	type call struct {
		arch, nr, proto uint32 // proto: args[2]
		want            int
	}
	amd64 := syscalls{auditArch: archX86_64, listen: 50, socket: 41, socketpair: 53, ioUringSetup: 425, denyX32: true}
	arm64 := syscalls{auditArch: archAArch64, listen: 201, socket: 198, socketpair: 199, ioUringSetup: 425}
	for _, tc := range []struct {
		name  string
		s     syscalls
		calls []call
	}{
		{"amd64", amd64, []call{
			{archX86_64, 59, 0, allow},                  // execve: the helpers
			{archX86_64, 322, 0, allow},                 // execveat
			{archX86_64, 50, 0, deny},                   // listen
			{archX86_64, 49, 0, allow},                  // bind
			{archX86_64, 43, 0, allow},                  // accept
			{archX86_64, 288, 0, allow},                 // accept4
			{archX86_64, 42, 0, allow},                  // connect
			{archX86_64, 0, ipprotoMPTCP, allow},        // read (args[2] is only checked for sockets)
			{archX86_64, 57, 0, allow},                  // fork
			{archX86_64, 62, 0, allow},                  // kill: signals to varnishd
			{archX86_64, 41, ipprotoMPTCP, deny},        // socket(AF_INET*, SOCK_STREAM, IPPROTO_MPTCP)
			{archX86_64, 53, ipprotoMPTCP, deny},        // socketpair(..., IPPROTO_MPTCP)
			{archX86_64, 41, tcp, allow},                // socket(..., IPPROTO_TCP)
			{archX86_64, 41, 0, allow},                  // socket(..., 0): TCP, UDP or unix
			{archX86_64, 41, udp, allow},                // socket(..., IPPROTO_UDP)
			{archX86_64, 53, 0, allow},                  // socketpair(AF_UNIX, ...)
			{archX86_64, 425, 0, deny},                  // io_uring_setup
			{archX86_64, x32SyscallBit | 59, 0, deny},   // x32 execve
			{archX86_64, x32SyscallBit | 41, tcp, deny}, // x32 socket: the whole ABI
			{archX86_64, x32SyscallBit, 0, deny},        // x32 read (0)
			{archI386, 11, 0, deny},                     // i386 execve via int 0x80
			{archI386, 102, 0, deny},                    // i386 socketcall: the whole ABI
			{archAArch64, 59, 0, deny},                  // any foreign arch
		}},
		{"arm64", arm64, []call{
			{archAArch64, 221, 0, allow},                // execve: the helpers
			{archAArch64, 201, 0, deny},                 // listen
			{archAArch64, 200, 0, allow},                // bind
			{archAArch64, 242, 0, allow},                // accept4
			{archAArch64, 203, 0, allow},                // connect
			{archAArch64, 50, 0, allow},                 // fchdir (amd64's listen number)
			{archAArch64, 41, ipprotoMPTCP, allow},      // amd64's socket number: something else here
			{archAArch64, 198, ipprotoMPTCP, deny},      // socket(..., IPPROTO_MPTCP)
			{archAArch64, 199, ipprotoMPTCP, deny},      // socketpair(..., IPPROTO_MPTCP)
			{archAArch64, 198, tcp, allow},              // socket(..., IPPROTO_TCP)
			{archAArch64, 198, 0, allow},                // socket(..., 0)
			{archAArch64, 425, 0, deny},                 // io_uring_setup
			{archAArch64, x32SyscallBit | 63, 0, allow}, // no x32 ABI on arm64: an unknown number, the kernel's ENOSYS
			{archARM, 11, 0, deny},                      // AArch32 compat execve
			{archARM, 281, ipprotoMPTCP, deny},          // AArch32 compat socket: the whole ABI
		}},
	} {
		prog := sandboxFilter(tc.s)
		_, err := bpf.Assemble(prog)
		if err != nil {
			t.Fatalf("%s: assemble: %v", tc.name, err)
		}
		vm, err := bpf.NewVM(prog)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for _, c := range tc.calls {
			data := make([]byte, 64) // struct seccomp_data: nr, arch, ip, args[6]
			binary.BigEndian.PutUint32(data[offNr:], c.nr)
			binary.BigEndian.PutUint32(data[offArch:], c.arch)
			binary.BigEndian.PutUint32(data[offArg2Low:], c.proto)
			got, err := vm.Run(data)
			if err != nil || got != c.want {
				t.Errorf("%s: arch %#x nr %#x proto %d: %#x %v, want %#x", tc.name, c.arch, c.nr, c.proto, got, err, c.want)
			}
		}
	}
}
