//go:build linux

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// launchProbeEnv makes the test binary (executed by the launcher, so
// confined like varnishd) run launchProbes with the JSON launchSpec.
const launchProbeEnv = "K8S_HTTPCACHE_SANDBOX_TEST_LAUNCH_PROBE"

type launchSpec struct {
	Denied  string `json:"denied"`  // a file in a denied directory
	Allowed string `json:"allowed"` // anywhere else
	Dir     string `json:"dir"`     // a writable directory
	Other   string `json:"other"`   // a copy of the test binary, not in Exec
}

// launchProbes runs what varnishd must and must not be able to do.
func launchProbes(raw string) int {
	var s launchSpec
	err := json.Unmarshal([]byte(raw), &s)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		return 2
	}
	self, err := os.Executable()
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
	report("read_secret", readFile(s.Denied))
	report("read_allowed", readFile(s.Allowed))
	report("write_dir", os.WriteFile(filepath.Join(s.Dir, "f"), []byte("x"), 0o600))
	report("exec_allowed", runHelper(self, s.Allowed))
	report("exec_other", runHelper(s.Other, s.Allowed))
	// The parent (the go test process) is outside the domain: its memory,
	// environment and descriptors are out of reach (Landlock's ptrace rule).
	report("read_parent_environ", readFile("/proc/"+strconv.Itoa(os.Getppid())+"/environ"))

	return 0
}

// runLaunched runs the probes in the test binary, through the launcher
// with cfg unless cfg is nil (the control run).
func runLaunched(t *testing.T, cfg *LauncherConfig, s launchSpec) map[string]string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^$"}
	if cfg != nil {
		_, args = Launcher(self, *cfg)(self, args)
	}
	raw, _ := json.Marshal(s) // plain strings
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, args...)
	cmd.Env = append(os.Environ(), launchProbeEnv+"="+string(raw))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("launched: %v\nstderr:\n%s", err, stderr.String())
	}
	t.Logf("stderr:\n%s", stderr.String())
	got := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	for sc.Scan() {
		var r probeResult
		err := json.Unmarshal(sc.Bytes(), &r)
		if err != nil {
			t.Fatalf("output %q: %v", sc.Text(), err)
		}
		got[r.Probe] = r.Errno
	}

	return got
}

func newLaunchSpec(t *testing.T) (launchSpec, string, []string) {
	t.Helper()
	base := t.TempDir()
	secretDir := filepath.Join(base, "secrets")
	s := launchSpec{
		Denied: filepath.Join(secretDir, "token"), Allowed: filepath.Join(base, "allowed"),
		Dir: filepath.Join(base, "rw"), Other: filepath.Join(base, "other"),
	}
	mkdir(t, secretDir)
	mkdir(t, s.Dir)
	writeFile(t, s.Denied, "token", 0o600)
	writeFile(t, s.Allowed, "data", 0o600)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyFile(t, self, s.Other)
	exe, _, warn := executables(&pathResolver{}, self)
	if warn != "" {
		t.Fatal(warn)
	}

	return s, secretDir, exe
}

func TestLauncherConfines(t *testing.T) {
	t.Parallel()
	landlockABI(t)
	s, secretDir, exe := newLaunchSpec(t)

	got := runLaunched(t, &LauncherConfig{Deny: []string{secretDir}, Exec: exe}, s)
	expect(t, got, map[string][]string{
		"read_secret": eacces, "read_allowed": allowed, "write_dir": allowed,
		"exec_allowed": allowed, "exec_other": eacces, "read_parent_environ": eacces,
	})

	// Control: the same probes unconfined all succeed, so the denials above
	// come from the launcher's Landlock domain.
	got = runLaunched(t, nil, s)
	expect(t, got, map[string][]string{
		"read_secret": allowed, "read_allowed": allowed, "write_dir": allowed,
		"exec_allowed": allowed, "exec_other": allowed, "read_parent_environ": allowed,
	})
}

func TestLauncherNothingToDeny(t *testing.T) {
	t.Parallel()
	landlockABI(t)
	s, secretDir, exe := newLaunchSpec(t)

	// No deny path exists (automountServiceAccountToken: false): file
	// access stays open; executing stays limited.
	got := runLaunched(t, &LauncherConfig{Deny: []string{filepath.Join(secretDir, "missing")}, Exec: exe}, s)
	expect(t, got, map[string][]string{
		"read_secret": allowed, "read_allowed": allowed, "write_dir": allowed,
		"exec_allowed": allowed, "exec_other": eacces,
	})
}

func TestRunLauncherErrors(t *testing.T) {
	t.Parallel()
	if code := RunLauncher(nil); code != 2 {
		t.Errorf("RunLauncher(nil) = %d, want 2", code)
	}
	if code := RunLauncher([]string{"{}", "no-such-program-k8s-httpcache"}); code != 1 {
		t.Errorf("RunLauncher(missing program) = %d, want 1", code)
	}
}
