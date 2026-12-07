package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestComplementNothingToDeny(t *testing.T) {
	t.Parallel()
	// No deny path exists (automountServiceAccountToken: false): everything
	// stays accessible. An empty rule set would deny everything instead.
	for _, deny := range [][]string{nil, {filepath.Join(t.TempDir(), "missing")}} {
		rules, err := complement(deny)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(rules.Dirs, []string{"/"}) || len(rules.Files) != 0 || len(rules.Ancestors) != 0 {
			t.Errorf("complement(%q) = %+v, want only / allowed", deny, rules)
		}
	}
}

func TestComplement(t *testing.T) {
	t.Parallel()
	root := realPath(t, t.TempDir())
	// root/run/secrets/sa/token is denied; root/var/run -> ../run.
	mkdir(t, filepath.Join(root, "run", "secrets", "sa"))
	mkdir(t, filepath.Join(root, "run", "lock"))
	mkdir(t, filepath.Join(root, "var"))
	writeFile(t, filepath.Join(root, "run", "secrets", "sa", "token"), "t", 0o600)
	writeFile(t, filepath.Join(root, "run", "secrets", "other"), "o", 0o600)
	writeFile(t, filepath.Join(root, "run", "file"), "f", 0o600)
	err := os.Symlink("../run", filepath.Join(root, "var", "run"))
	if err != nil {
		t.Fatal(err)
	}
	// Denied through the symlink: resolved to root/run/secrets/sa.
	rules, err := complement([]string{filepath.Join(root, "var", "run", "secrets", "sa"), filepath.Join(root, "missing")})
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, "Dirs", rules.Dirs, filepath.Join(root, "var"), filepath.Join(root, "run", "lock"))
	wantContains(t, "Files", rules.Files, filepath.Join(root, "run", "file"), filepath.Join(root, "run", "secrets", "other"))
	wantMissing(t, "Dirs", rules.Dirs, filepath.Join(root, "run"), filepath.Join(root, "run", "secrets"),
		filepath.Join(root, "run", "secrets", "sa"), "/")
	wantContains(t, "Ancestors", rules.Ancestors, "/", root, filepath.Join(root, "run"), filepath.Join(root, "run", "secrets"))
	wantMissing(t, "Ancestors", rules.Ancestors, filepath.Join(root, "run", "secrets", "sa"))
	// The ancestors' other entries, up to /, are allowed (here: the
	// temp directory's siblings).
	if len(rules.Dirs) < 3 {
		t.Errorf("Dirs = %q, want the siblings along the whole path", rules.Dirs)
	}
}

func TestComplementSymlinkEntriesSkipped(t *testing.T) {
	t.Parallel()
	root := realPath(t, t.TempDir())
	mkdir(t, filepath.Join(root, "real", "secret"))
	// A symlinked sibling would grant its target: root/alias -> real.
	err := os.Symlink("real", filepath.Join(root, "alias"))
	if err != nil {
		t.Fatal(err)
	}
	rules, err := complement([]string{filepath.Join(root, "real", "secret")})
	if err != nil {
		t.Fatal(err)
	}
	wantMissing(t, "Dirs", rules.Dirs, filepath.Join(root, "alias"))
	wantMissing(t, "Files", rules.Files, filepath.Join(root, "alias"))
}

func TestComplementNestedDeny(t *testing.T) {
	t.Parallel()
	root := realPath(t, t.TempDir())
	mkdir(t, filepath.Join(root, "a", "b"))
	mkdir(t, filepath.Join(root, "c"))
	rules, err := complement([]string{filepath.Join(root, "a"), filepath.Join(root, "a", "b")})
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, "Dirs", rules.Dirs, filepath.Join(root, "c"))
	wantMissing(t, "Dirs", rules.Dirs, filepath.Join(root, "a"), filepath.Join(root, "a", "b"))
	wantMissing(t, "Ancestors", rules.Ancestors, filepath.Join(root, "a"))
}

func TestLauncherArgsRoundTrip(t *testing.T) {
	t.Parallel()
	in := LauncherConfig{Deny: []string{"/d"}, Exec: []string{"/x"}, LogJSON: true}
	self, args := Launcher("/self", in)("/usr/sbin/varnishd", []string{"-F", "-n", "/w"})
	if self != "/self" || args[0] != LauncherArg {
		t.Fatalf("LauncherCommand = %q %q", self, args)
	}
	cfg, path, rest, err := parseLauncherArgs(args[1:])
	if err != nil {
		t.Fatal(err)
	}
	if path != "/usr/sbin/varnishd" || !slices.Equal(rest, []string{"-F", "-n", "/w"}) ||
		!slices.Equal(cfg.Deny, in.Deny) || !slices.Equal(cfg.Exec, in.Exec) || !cfg.LogJSON {
		t.Errorf("parsed %+v %q %q", cfg, path, rest)
	}
	for _, bad := range [][]string{nil, {"{}"}, {"{}", ""}, {"not json", "/x"}} {
		_, _, _, err := parseLauncherArgs(bad)
		if err == nil {
			t.Errorf("parseLauncherArgs(%q): no error", bad)
		}
	}
}

func TestCCCommandWords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"-p", "default_ttl=10"}, nil},
		{[]string{"-p", "cc_command=exec clang -O2 %w -shared -o %o %s"}, []string{"clang"}},
		{[]string{"-pcc_command=exec ccache gcc -o %o %s"}, []string{"ccache", "gcc"}},
		{[]string{"-p", "cc_command=exec gcc %s", "-p", "cc_command=exec $CC CFLAGS=-O2 tcc %s"}, []string{"tcc"}}, // the last one wins
	} {
		if got := ccCommandWords(tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestVarnishdLauncherConfig(t *testing.T) {
	bin := realPath(t, t.TempDir())
	for _, f := range []string{"varnishd", "rm", "cc1", "as", "mycc"} {
		writeFile(t, filepath.Join(bin, f), "", 0o755)
	}
	// gcc answers -print-prog-name like the real drivers: a full path for
	// what it ships (cc1), a bare name for what it finds on PATH (as, like
	// Debian's), and a bare name for what doesn't exist (collect2 here).
	writeFile(t, filepath.Join(bin, "gcc"), `#!/bin/sh
case "$1" in
-print-prog-name=cc1) echo `+filepath.Join(bin, "cc1")+` ;;
*) echo "${1#-print-prog-name=}" ;;
esac
`, 0o755)
	t.Setenv("PATH", bin)
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1") // in cluster: no kubeconfig to deny

	cfg, warnings := VarnishdLauncherConfig("varnishd",
		[]string{"-p", "cc_command=exec mycc -o %o %s", "-p", "default_ttl=1", "-pcc_command=exec mycc missingcc %s"}, true)
	if !cfg.LogJSON || !slices.Equal(cfg.Deny, []string{serviceAccountDir}) {
		t.Errorf("Deny = %q LogJSON = %v, want only the service account dir, JSON", cfg.Deny, cfg.LogJSON)
	}
	wantContains(t, "Exec", cfg.Exec, filepath.Join(bin, "varnishd"), filepath.Join(bin, "rm"), filepath.Join(bin, "gcc"),
		filepath.Join(bin, "cc1"), filepath.Join(bin, "as"), filepath.Join(bin, "mycc"), realPath(t, "/bin/sh"))
	wantMissing(t, "Exec", cfg.Exec, filepath.Join(bin, "collect2"), "collect2", "cc", "clang")
	if len(warnings) != 1 || !strings.Contains(warnings[0], "missingcc") {
		t.Errorf("warnings %q, want one about missingcc from cc_command", warnings)
	}

	// varnishd not found: a warning (it could not start confined).
	_, warnings = VarnishdLauncherConfig("no-such-varnishd", nil, false)
	if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "no-such-varnishd") }) {
		t.Errorf("warnings %q, want one about the missing varnishd", warnings)
	}
}

func TestVarnishdDenyPathsOutsideCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "/home/me/kubeconfig")
	if got := VarnishdDenyPaths(); !slices.Equal(got, []string{serviceAccountDir, "/home/me/kubeconfig"}) {
		t.Errorf("VarnishdDenyPaths() = %q, want the service account dir and the kubeconfig", got)
	}
}
