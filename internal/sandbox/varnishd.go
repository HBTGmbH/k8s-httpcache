package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// varnishd runs untrusted input (HTTP traffic) and has to stay free to do
// what a VCL may ask of it: run the C compiler on every VCL load, read files
// (std.fileread, include, vmods), write its working directory and storage.
// So its policy is the complement of a deny list: everything except the
// controller's credentials (the service account token, a kubeconfig). An
// attacker with code execution in varnishd can no longer take the
// controller's Kubernetes identity. Landlock also stops a process from
// ptracing (and reading /proc/<pid>/mem, environ, fd of) a process outside
// its domain, so the token can't be lifted from the controller's memory
// either.
//
// The controller starts varnishd through its own binary: the launcher
// (RunLauncher, selected by LauncherArg) restricts itself and then
// executes varnishd, which keeps the Landlock domain across execve.

// LauncherArg is the first argument that makes the binary the varnishd
// launcher (see RunLauncher) instead of the controller.
const LauncherArg = "__k8s-httpcache-exec-confined"

// LauncherConfig is the launcher's configuration, passed as JSON in its
// second argument.
type LauncherConfig struct {
	// Deny: paths (and everything beneath) the launched process may not
	// access at all. Missing paths are skipped.
	Deny []string `json:"deny"`
	// Exec: the only files the launched process (and everything it starts)
	// may execute.
	Exec []string `json:"exec"`
	// LogJSON selects JSON instead of text log lines on stderr.
	LogJSON bool `json:"logJson,omitempty"`
}

// VarnishdDenyPaths are the paths varnishd must not reach: the controller's
// Kubernetes credentials.
func VarnishdDenyPaths() []string {
	deny := []string{serviceAccountDir}
	if kc := kubeconfigPath(); kc != "" {
		deny = append(deny, kc)
	}

	return deny
}

// varnishdTools are the programs varnishd itself executes (measured with
// strace on Varnish 6.0 to 9.1 and Vinyl Cache 9.1): every VCL compile runs
// "/bin/sh -c <cc_command>", and varnishd cleans its working directory with
// system("rm -rf ..."). Compiler drivers are probed separately.
var varnishdTools = []string{"/bin/sh", "sh", "rm"} //nolint:gochecknoglobals // a constant list

// compilerDrivers are the C compiler drivers a default cc_command names
// (the build fills in $CC: "gcc" on Debian, "cc" on Alpine).
var compilerDrivers = []string{"cc", "gcc", "clang"} //nolint:gochecknoglobals // a constant list

// toolchainPrograms are the programs a driver runs to compile and link the
// VCL into a shared object, as -print-prog-name names them.
var toolchainPrograms = []string{"cc1", "collect2", "as", "ld"} //nolint:gochecknoglobals // a constant list

// VarnishdLauncherConfig is the launcher configuration for varnishd at
// varnishdPath with the extra arguments extraArgs: deny the controller's
// credentials (VarnishdDenyPaths), allow executing varnishd, the shell and
// rm, and the C toolchain of every compiler driver found (the defaults and
// any program a -p cc_command names). The strings are warnings.
func VarnishdLauncherConfig(varnishdPath string, extraArgs []string, logJSON bool) (LauncherConfig, []string) {
	cfg := LauncherConfig{Deny: VarnishdDenyPaths(), LogJSON: logJSON}
	r := &pathResolver{}
	var warnings []string
	add := func(name string) bool {
		files, _, warn := executables(r, name)
		cfg.Exec = append(cfg.Exec, files...)

		return warn == ""
	}
	if !add(varnishdPath) {
		warnings = append(warnings, fmt.Sprintf("varnishd sandbox: %s not found on PATH; Landlock would not let it start", varnishdPath))
	}
	for _, t := range varnishdTools {
		add(t)
	}
	drivers := slices.Clone(compilerDrivers)
	for _, w := range ccCommandWords(extraArgs) {
		if !add(w) {
			warnings = append(warnings, fmt.Sprintf("varnishd sandbox: %q from -p cc_command not found on PATH; Landlock does not allow executing it", w))
		}
		drivers = append(drivers, w)
	}
	for _, d := range drivers {
		if !add(d) {
			continue // not installed
		}
		for _, prog := range toolchainPrograms {
			if p := printProgName(d, prog); p != "" {
				add(p)
			}
		}
	}
	slices.Sort(cfg.Exec)
	cfg.Exec = slices.Compact(cfg.Exec)
	for _, e := range r.errs {
		warnings = append(warnings, "varnishd sandbox: "+e.Error())
	}

	return cfg, warnings
}

// ccCommandWords are the words of varnishd's cc_command parameter in args
// ("-p cc_command=..." or "-pcc_command=...", the last one wins) that can
// name a program: not "exec", options, %-placeholders or $variables.
func ccCommandWords(args []string) []string {
	cmd := ""
	for i := 0; i < len(args); i++ {
		v := ""
		switch a := args[i]; {
		case a == "-p" && i+1 < len(args):
			i++
			v = args[i]
		case strings.HasPrefix(a, "-p") && len(a) > 2:
			v = a[2:]
		}
		if c, ok := strings.CutPrefix(v, "cc_command="); ok {
			cmd = c
		}
	}
	var words []string
	for w := range strings.FieldsSeq(cmd) {
		w = strings.Trim(w, `"'`)
		if w == "" || w == "exec" || strings.ContainsAny(w[:1], "-%$&|;<>(") || strings.Contains(w, "=") {
			continue
		}
		words = append(words, w)
	}

	return words
}

// printProgName asks the compiler driver which program it runs for prog
// ("" if it can't say). Drivers print a bare name (searched on PATH, like
// the driver does) for programs they don't ship, such as Debian's "as".
func printProgName(driver, prog string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, driver, "-print-prog-name="+prog).Output()
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(out))
	if p == "" || p == prog && !hasPath(prog) {
		return ""
	}

	return p
}

// hasPath reports whether name is found on PATH.
func hasPath(name string) bool {
	_, err := exec.LookPath(name)

	return err == nil
}

// Launcher returns the function that rewrites a command line (path, args)
// to run it under cfg: self (this binary) with LauncherArg, the JSON config,
// path and args. The config is encoded once, here.
func Launcher(self string, cfg LauncherConfig) func(path string, args []string) (string, []string) {
	raw, _ := json.Marshal(cfg) // strings and a bool: can't fail

	return func(path string, args []string) (string, []string) {
		return self, append([]string{LauncherArg, string(raw), path}, args...)
	}
}

var errLauncherArgs = errors.New("usage: " + LauncherArg + " <config JSON> <path> [args...]")

// parseLauncherArgs splits the launcher's arguments (after LauncherArg).
func parseLauncherArgs(args []string) (LauncherConfig, string, []string, error) {
	var cfg LauncherConfig
	if len(args) < 2 || args[1] == "" {
		return cfg, "", nil, errLauncherArgs
	}
	err := json.Unmarshal([]byte(args[0]), &cfg)
	if err != nil {
		return cfg, "", nil, fmt.Errorf("decoding the launcher config: %w", err)
	}

	return cfg, args[1], args[2:], nil
}

// complementRules are Landlock rules that allow everything but a deny list
// (Landlock rules only grant).
type complementRules struct {
	// Dirs: every directory entry along a denied path's ancestors that is
	// neither denied nor itself such an ancestor; full access beneath.
	Dirs []string
	// Files: the same for entries that are not directories (regular files,
	// devices, sockets), which only take file rights.
	Files []string
	// Ancestors: the denied paths' ancestors themselves; listing only, since
	// any file right on them would reach the denied paths too.
	Ancestors []string
}

// complement turns a deny list into complementRules.
//
// Denied paths are resolved (symlinks followed): a rule belongs to the inode
// the path names, so a denied file is denied under every name. Symlinked
// entries are skipped, as a rule on one would land on its target (a rule on
// /var/run would grant /run and the token beneath it); their targets have
// rules where they really are. Missing denied paths are skipped.
//
// Not covered: files created later directly in an ancestor directory (for
// example a new file in /, /run or /run/secrets). With nothing to deny,
// everything is allowed (a rule on /).
func complement(deny []string) (complementRules, error) {
	var rules complementRules
	denied := map[string]bool{}
	for _, d := range deny {
		resolved, err := filepath.EvalSymlinks(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return rules, fmt.Errorf("resolving %s: %w", d, err)
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return rules, fmt.Errorf("resolving %s: %w", d, err)
		}
		denied[resolved] = true
	}
	if len(denied) == 0 {
		// Nothing to deny (no service account token mounted, say): allow
		// everything. No rules at all would deny everything.
		rules.Dirs = []string{"/"}

		return rules, nil
	}
	ancestors := map[string]bool{}
	for d := range denied {
		for a := filepath.Dir(d); ; a = filepath.Dir(a) {
			ancestors[a] = true
			if a == filepath.Dir(a) {
				break
			}
		}
	}
	for a := range ancestors {
		if denied[a] {
			continue // a denied path beneath a denied path: nothing to grant
		}
		entries, err := os.ReadDir(a)
		if err != nil {
			return rules, fmt.Errorf("listing %s: %w", a, err)
		}
		for _, e := range entries {
			p := filepath.Join(a, e.Name())
			switch {
			case denied[p] || ancestors[p] || e.Type()&fs.ModeSymlink != 0:
			case e.IsDir():
				rules.Dirs = append(rules.Dirs, p)
			default:
				rules.Files = append(rules.Files, p)
			}
		}
	}
	for a := range ancestors {
		if !denied[a] && !underAny(a, denied) {
			rules.Ancestors = append(rules.Ancestors, a)
		}
	}
	slices.Sort(rules.Dirs)
	slices.Sort(rules.Files)
	slices.Sort(rules.Ancestors)

	return rules, nil
}

// underAny reports whether path is beneath one of dirs.
func underAny(path string, dirs map[string]bool) bool {
	for d := range dirs {
		if strings.HasPrefix(path, d+string(filepath.Separator)) || (d == "/" && path != "/") {
			return true
		}
	}

	return false
}
