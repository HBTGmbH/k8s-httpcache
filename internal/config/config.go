// Package config parses and validates command-line flags for k8s-httpcache.
package config

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cli "github.com/urfave/cli/v3"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
)

// DefaultDebounceLatencyBuckets are the default histogram bucket boundaries
// (in seconds) for the debounce_latency_seconds metric. Treat as immutable:
// it is package-level shared state, so callers must not sort, append to, or
// otherwise modify the slice.
var DefaultDebounceLatencyBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

const (
	// CLI flag category labels.
	catListen    = "Listen, backend, and values:"
	catPaths     = "Cache binary paths:"
	catBroadcast = "Broadcast:"
	catMetrics   = "Metrics:"
	catLogging   = "Access logging:"
	catDrain     = "Drain:"
	catTemplate  = "Template:"
	catTiming    = "Timing and logging:"
	catSandbox   = "Process sandbox:"

	// Default Varnish Cache binary names.
	binVarnishd    = "varnishd"
	binVarnishadm  = "varnishadm"
	binVarnishstat = "varnishstat"
	binVarnishncsa = "varnishncsa"

	// Vinyl Cache binary names (used when auto-detected).
	binVinyld    = "vinyld"
	binVinyladm  = "vinyladm"
	binVinylstat = "vinylstat"
	binVinylncsa = "vinylncsa"

	// Default listen-addr help text.
	defaultListenAddrText = "http=:8080,HTTP"

	// Log format and level values.
	logFormatText = "text"
	logFormatJSON = "json"
	logLevelInfo  = "INFO"

	// Template function library identifier.
	templateFuncsSprig = "sprig"

	// DefaultText values shared by the per-source debounce flags.
	defaultTextUsesDebounce    = "uses --debounce"
	defaultTextUsesDebounceMax = "uses --debounce-max"
)

var (
	errEmptyName           = errors.New("empty name")
	errInvalidFormat       = errors.New("invalid format")
	errInvalidPort         = errors.New("invalid port")
	errPortOutOfRange      = errors.New("port out of range")
	errEmptyField          = errors.New("empty required field")
	errEmptyServiceRef     = errors.New("empty service reference")
	errInvalidDNSLabel     = errors.New("invalid RFC 1123 DNS label")
	errInvalidDNSSubdomain = errors.New("invalid RFC 1123 DNS subdomain")
	errInvalidPortName     = errors.New("invalid port name")
	errEmptySelector       = errors.New("empty selector")
	errListenAddrNotFound  = errors.New("does not match any --listen-addr name")
	errListenAddrUDS       = errors.New("is a unix domain socket listener; the broadcast fan-out targets pods over TCP and needs a port")
	errListenAddrPROXY     = errors.New("is a PROXY-protocol listener; the broadcast fan-out speaks plain HTTP to sibling pods and varnishd drops sessions without a PROXY preamble - point --broadcast-target-listen-addr at an HTTP listener, or disable the broadcast server with --broadcast-addr=none")
	errListenAddrHTTPS     = errors.New("is an https (TLS) listener; the broadcast fan-out speaks plaintext HTTP to sibling pods and the TLS handshake would fail - point --broadcast-target-listen-addr at an HTTP listener, or disable the broadcast server with --broadcast-addr=none")
	errNoHTTPSListener     = errors.New("requires a --listen-addr with the 'https' protocol (e.g. --listen-addr=https=:8443,https)")
)

// hasHTTPSListener reports whether any listen address declares the "https"
// protocol token (e.g. "https=:8443,https"). varnishd needs an https listener
// before a TLS certificate can serve traffic.
func hasHTTPSListener(addrs []ListenAddrSpec) bool {
	for _, la := range addrs {
		if la.hasProto("https") {
			return true
		}
	}

	return false
}

// splitCommaList expands comma-separated values of a repeatable flag into
// individual tokens, trimming whitespace and dropping empty ones. The root
// command sets DisableSliceFlagSeparator so varnishd pass-through values survive
// verbatim, which means a flag documenting a comma-separated list has to split
// its own values: without this, "--varnishstat-export-filter=MAIN,SMA" would
// arrive as the single literal token "MAIN,SMA".
func splitCommaList(vals []string) []string {
	var out []string
	for _, v := range vals {
		for tok := range strings.SplitSeq(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok != "" {
				out = append(out, tok)
			}
		}
	}

	return out
}

// BackendSpec describes one upstream backend service to watch.
type BackendSpec struct {
	Name        string // template key (e.g. "api")
	ServiceName string // Kubernetes Service name
	Port        string // numeric port, named port, or "" = first EndpointSlice port
	Namespace   string // Kubernetes namespace (resolved from [namespace/]service or --namespace)
}

// ValuesSpec describes one ConfigMap to watch and expose as template values.
type ValuesSpec struct {
	Name          string // template key, accessible as .Values.<Name>.<key>
	ConfigMapName string // Kubernetes ConfigMap name
	Namespace     string // Kubernetes namespace (resolved from [namespace/]configmap or --namespace)
}

// SecretsSpec describes one Secret to watch and expose as template values.
type SecretsSpec struct {
	Name       string // template key, accessible as .Secrets.<Name>.<key>
	SecretName string // Kubernetes Secret name
	Namespace  string // Kubernetes namespace (resolved from [namespace/]secret or --namespace)
}

// TLSCertSpec describes one kubernetes.io/tls Secret to watch and install as a
// frontend TLS certificate.
type TLSCertSpec struct {
	Name       string // logical/SNI label (logging, metrics, dedup key)
	SecretName string // Kubernetes Secret name (kubernetes.io/tls)
	Namespace  string // Kubernetes namespace (resolved from [namespace/]secret or --namespace)
}

// ValuesDirSpec describes a filesystem directory to poll for YAML values.
type ValuesDirSpec struct {
	Name string // template key, accessible as .Values.<Name>.<key>
	Path string // filesystem directory path
}

// BackendSelectorSpec describes a label selector for automatic backend service discovery.
type BackendSelectorSpec struct {
	Selector      string // Kubernetes label selector (e.g. "app=myapp,tier=backend")
	Port          string // optional port override for all discovered services
	Namespace     string // resolved namespace (empty = all namespaces when AllNamespaces is true)
	AllNamespaces bool   // true = watch all namespaces
}

// ListenAddrSpec describes a Varnish listen address parsed from the
// varnishd -a flag format: [name=][bind-ip]:port[,proto[,proto...]].
type ListenAddrSpec struct {
	Name string // optional name (e.g. "http")
	Host string // bind IP (e.g. "0.0.0.0", "127.0.0.1", or "" for all interfaces); unset for UDS listeners
	Port int32  // numeric port extracted from the address; 0 for UDS listeners
	Raw  string // original flag value passed through to varnishd
	UDS  bool   // unix domain socket listener (absolute path or @abstract); Host/Port are unset

	// Sub-arguments following the address, in flag order: the protocol
	// (e.g. "HTTP", "PROXY", "https") plus any varnishd option sub-arguments
	// of a UDS listener (e.g. "user=vcache"). Needed to tell a listener the
	// broadcast fan-out can speak plain HTTP to from one it cannot.
	Protos []string
}

// hasProto reports whether the listen address declares the given varnishd
// protocol sub-argument, case-insensitively (varnishd itself accepts "proxy",
// "PROXY", ... interchangeably).
func (s *ListenAddrSpec) hasProto(proto string) bool {
	for _, p := range s.Protos {
		if strings.EqualFold(p, proto) {
			return true
		}
	}

	return false
}

// listenAddrFlags implements a parser for repeatable --listen-addr flags.
type listenAddrFlags []ListenAddrSpec

func (l *listenAddrFlags) String() string { return fmt.Sprintf("%v", *l) }

func (l *listenAddrFlags) Set(val string) error {
	spec := ListenAddrSpec{Raw: val}

	rest := val
	// A name= prefix is only a name when the part before '=' could be one:
	// varnishd option sub-arguments (user=/group=/mode=) always follow a
	// comma, and UDS paths contain '/' - cutting at the first '=' anywhere
	// would wrongly split "/run/varnish.sock,PROXY,user=vcache" (or a path
	// containing '=') and spuriously reject a valid unnamed listener.
	if name, after, ok := strings.Cut(val, "="); ok && !strings.ContainsAny(name, "/@:,") {
		spec.Name = name
		if spec.Name == "" {
			return fmt.Errorf("--listen-addr %q: %w", val, errEmptyName)
		}
		rest = after
	}

	// Strip protocol suffixes: ":8080,HTTP" → ":8080". The stripped
	// sub-arguments are retained on the spec so later validation can tell a
	// PROXY listener from a plain HTTP one.
	addr, subArgs, _ := strings.Cut(rest, ",")
	for p := range strings.SplitSeq(subArgs, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			spec.Protos = append(spec.Protos, p)
		}
	}

	// Unix domain socket listeners (varnishd accepts absolute paths and
	// @-prefixed abstract sockets) carry no host/port; the raw value is
	// passed through to varnishd unchanged. They cannot be the first listen
	// address or a broadcast target - both need a TCP port (validated in
	// Parse and resolveBroadcastTargetPort).
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "@") {
		if len(addr) < 2 {
			return fmt.Errorf("--listen-addr %q: %w", val, errInvalidFormat)
		}
		spec.UDS = true
		*l = append(*l, spec)

		return nil
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid address in --listen-addr %q: %w", val, err)
	}
	spec.Host = host
	p, err := strconv.ParseInt(portStr, 10, 32)
	if err != nil || p <= 0 || p > 65535 {
		return fmt.Errorf("--listen-addr %q: %w", val, errInvalidPort)
	}
	spec.Port = int32(p)

	*l = append(*l, spec)

	return nil
}

// valuesFlags implements a parser for repeatable --values flags.
type valuesFlags []ValuesSpec

func (v *valuesFlags) String() string { return fmt.Sprintf("%v", *v) }

func (v *valuesFlags) Set(val string) error {
	name, ref, ok := strings.Cut(val, ":")
	if !ok {
		return fmt.Errorf("--values %q: expected name:[namespace/]configmap: %w", val, errInvalidFormat)
	}
	if name == "" {
		return fmt.Errorf("--values %q: %w", val, errEmptyName)
	}
	if ref == "" {
		return fmt.Errorf("--values %q: empty configmap: %w", val, errEmptyField)
	}
	*v = append(*v, ValuesSpec{
		Name:          name,
		ConfigMapName: ref, // namespace resolution happens in Parse()
	})

	return nil
}

// secretsFlags implements a parser for repeatable --secrets flags.
type secretsFlags []SecretsSpec

func (s *secretsFlags) String() string { return fmt.Sprintf("%v", *s) }

func (s *secretsFlags) Set(val string) error {
	name, ref, ok := strings.Cut(val, ":")
	if !ok {
		return fmt.Errorf("--secrets %q: expected name:[namespace/]secret: %w", val, errInvalidFormat)
	}
	if name == "" {
		return fmt.Errorf("--secrets %q: %w", val, errEmptyName)
	}
	if ref == "" {
		return fmt.Errorf("--secrets %q: empty secret: %w", val, errEmptyField)
	}
	*s = append(*s, SecretsSpec{
		Name:       name,
		SecretName: ref, // namespace resolution happens in Parse()
	})

	return nil
}

// tlsCertFlags implements a parser for repeatable --tls-cert flags.
type tlsCertFlags []TLSCertSpec

func (t *tlsCertFlags) String() string { return fmt.Sprintf("%v", *t) }

func (t *tlsCertFlags) Set(val string) error {
	name, ref, ok := strings.Cut(val, ":")
	if !ok {
		return fmt.Errorf("--tls-cert %q: expected name:[namespace/]secret: %w", val, errInvalidFormat)
	}
	if name == "" {
		return fmt.Errorf("--tls-cert %q: %w", val, errEmptyName)
	}
	if ref == "" {
		return fmt.Errorf("--tls-cert %q: empty secret: %w", val, errEmptyField)
	}
	*t = append(*t, TLSCertSpec{
		Name:       name,
		SecretName: ref, // namespace resolution happens in Parse()
	})

	return nil
}

// valuesDirFlags implements a parser for repeatable --values-dir flags.
type valuesDirFlags []ValuesDirSpec

func (v *valuesDirFlags) String() string { return fmt.Sprintf("%v", *v) }

func (v *valuesDirFlags) Set(val string) error {
	name, path, ok := strings.Cut(val, ":")
	if !ok {
		return fmt.Errorf("--values-dir %q: expected name:/path/to/dir: %w", val, errInvalidFormat)
	}
	if name == "" {
		return fmt.Errorf("--values-dir %q: %w", val, errEmptyName)
	}
	if path == "" {
		return fmt.Errorf("--values-dir %q: empty path: %w", val, errEmptyField)
	}
	*v = append(*v, ValuesDirSpec{
		Name: name,
		Path: path,
	})

	return nil
}

// validatePortOverride validates a --backend / --backend-selector port
// override, which is either a port number or a Kubernetes port name. An
// all-digit string that overflows int32 must be rejected as out of range
// rather than falling through to the named-port path: it can never match a
// port name, so it would silently resolve every endpoint to port 0 at
// runtime. Non-numeric values are checked against the Kubernetes port-name
// rules (IANA_SVC_NAME) for the same reason - an impossible name like
// "my_port" could never match an EndpointSlice port.
func validatePortOverride(port string) error {
	p, parseErr := strconv.ParseInt(port, 10, 32)
	switch {
	case parseErr == nil:
		if p < 1 || p > 65535 {
			return errPortOutOfRange
		}
	case errors.Is(parseErr, strconv.ErrRange):
		return errPortOutOfRange
	default:
		if errs := validation.IsValidPortName(port); len(errs) > 0 {
			return fmt.Errorf("%q: %s: %w", port, strings.Join(errs, "; "), errInvalidPortName)
		}
	}

	return nil
}

// backendFlags implements a parser for repeatable --backend flags.
type backendFlags []BackendSpec

func (b *backendFlags) String() string { return fmt.Sprintf("%v", *b) }

func (b *backendFlags) Set(val string) error {
	parts := strings.SplitN(val, ":", 3)
	if len(parts) < 2 {
		return fmt.Errorf("--backend %q: expected name:service-name[:port]: %w", val, errInvalidFormat)
	}
	if parts[0] == "" {
		return fmt.Errorf("--backend %q: %w", val, errEmptyName)
	}
	if parts[1] == "" {
		return fmt.Errorf("--backend %q: empty service: %w", val, errEmptyField)
	}
	spec := BackendSpec{
		Name:        parts[0],
		ServiceName: parts[1],
	}
	if len(parts) == 3 {
		if parts[2] == "" {
			return fmt.Errorf("--backend %q: empty port: %w", val, errEmptyField)
		}
		err := validatePortOverride(parts[2])
		if err != nil {
			return fmt.Errorf("--backend %q: %w", val, err)
		}
		spec.Port = parts[2]
	}
	*b = append(*b, spec)

	return nil
}

// Config holds the parsed configuration for the k8s-httpcache process.
type Config struct {
	ServiceName                string
	ServiceNamespace           string // resolved namespace for the frontend service
	Namespace                  string
	VCLTemplate                string
	ListenAddrs                []ListenAddrSpec
	VarnishdPath               string
	VarnishadmPath             string
	BroadcastAddr              string
	BroadcastTargetListenAddr  string
	BroadcastTargetPort        int32 // resolved from BroadcastTargetListenAddr
	BroadcastDrainTimeout      time.Duration
	BroadcastShutdownTimeout   time.Duration
	BroadcastServerIdleTimeout time.Duration
	BroadcastReadHeaderTimeout time.Duration
	BroadcastReadTimeout       time.Duration
	BroadcastWriteTimeout      time.Duration
	BroadcastClientIdleTimeout time.Duration
	BroadcastClientTimeout     time.Duration
	Debounce                   time.Duration
	DebounceMax                time.Duration
	FrontendDebounce           time.Duration
	FrontendDebounceMax        time.Duration
	BackendDebounce            time.Duration
	BackendDebounceMax         time.Duration
	ShutdownTimeout            time.Duration
	StartupTimeout             time.Duration
	KubeAPITimeout             time.Duration
	Backends                   []BackendSpec
	BackendSelectors           []BackendSelectorSpec
	Values                     []ValuesSpec
	Secrets                    []SecretsSpec
	TLSCerts                   []TLSCertSpec
	TLSCertDebounce            time.Duration
	TLSCertDebounceMax         time.Duration
	ValuesDirs                 []ValuesDirSpec
	ValuesDirPollInterval      time.Duration
	MetricsAddr                string
	MetricsReadHeaderTimeout   time.Duration
	MetricsReadTimeout         time.Duration
	MetricsWriteTimeout        time.Duration
	MetricsIdleTimeout         time.Duration
	ExtraVarnishd              []string // Additional args passed to varnishd (after --)
	LogLevel                   slog.Level
	LogFormat                  string // "text" or "json"
	AdminTimeout               time.Duration
	Drain                      bool
	DrainDelay                 time.Duration
	DrainPollInterval          time.Duration
	DrainTimeout               time.Duration
	VCLTemplateWatchInterval   time.Duration
	FileWatch                  bool
	ValuesDirWatch             bool
	VarnishstatPath            string
	TemplateDelimLeft          string
	TemplateDelimRight         string
	TemplateFuncs              string
	VCLReloadRetries           int
	VCLReloadRetryInterval     time.Duration
	VCLKept                    int
	DebounceLatencyBuckets     []float64
	Zone                       string
	VarnishstatExport          bool
	VarnishstatExportFilter    []string
	VarnishncsaEnabled         bool
	VarnishncsaPath            string
	VarnishncsaFormat          string // -F format string
	VarnishncsaQuery           string // -q VSL query
	VarnishncsaBackend         bool   // -b backend mode (default: client)
	VarnishncsaOutput          string // -w file path (empty = stdout)
	VarnishncsaPrefix          string // line prefix for stdout output
	ExcludeAnnotations         []string
	// Landlock and Seccomp switch the process sandbox layers the
	// controller applies to itself once varnishd is running (see
	// internal/sandbox).
	Landlock         bool
	Seccomp          bool
	VarnishdLandlock bool
}

// isValidDNSLabel checks whether s is a valid RFC 1123 DNS label:
// 1-63 lowercase alphanumeric characters or hyphens, starting and ending
// with an alphanumeric character. Kubernetes uses this for Service and
// Namespace names.
func isValidDNSLabel(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i, c := range s {
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		isHyphen := c == '-'
		if !isAlnum && !isHyphen {
			return false
		}
		if isHyphen && (i == 0 || i == len(s)-1) {
			return false
		}
	}

	return true
}

// parseNamespacedService splits an optional "namespace/service" string into its
// components. When no "/" is present, defaultNS is used as the namespace.
// Both namespace and service must be valid RFC 1123 DNS labels.
func parseNamespacedService(s, defaultNS string) (string, string, error) {
	if s == "" {
		return "", "", errEmptyServiceRef
	}
	namespace, service, hasSep := strings.Cut(s, "/")
	if !hasSep {
		if !isValidDNSLabel(s) {
			return "", "", fmt.Errorf("service name %q: %w", s, errInvalidDNSLabel)
		}

		return defaultNS, s, nil
	}
	if namespace == "" {
		return "", "", fmt.Errorf("%q: empty namespace: %w", s, errEmptyField)
	}
	if service == "" {
		return "", "", fmt.Errorf("%q: empty service name: %w", s, errEmptyField)
	}
	if !isValidDNSLabel(namespace) {
		return "", "", fmt.Errorf("namespace %q in %q: %w", namespace, s, errInvalidDNSLabel)
	}
	if !isValidDNSLabel(service) {
		return "", "", fmt.Errorf("service name %q in %q: %w", service, s, errInvalidDNSLabel)
	}

	return namespace, service, nil
}

// parseNamespacedResource splits an optional "namespace/name" reference to a
// namespaced resource whose name follows the RFC 1123 DNS SUBDOMAIN rule that
// Kubernetes applies to ConfigMap and Secret names: dot-separated labels, up
// to 253 characters (e.g. cert-manager's "example.com-tls"). It must not be
// merged with parseNamespacedService, which keeps the stricter DNS-label rule
// that applies to Service names (no dots, 63 chars).
func parseNamespacedResource(s, defaultNS string) (string, string, error) {
	if s == "" {
		return "", "", errEmptyServiceRef
	}
	namespace, name, hasSep := strings.Cut(s, "/")
	if !hasSep {
		if len(validation.IsDNS1123Subdomain(s)) > 0 {
			return "", "", fmt.Errorf("resource name %q: %w", s, errInvalidDNSSubdomain)
		}

		return defaultNS, s, nil
	}
	if namespace == "" {
		return "", "", fmt.Errorf("%q: empty namespace: %w", s, errEmptyField)
	}
	if name == "" {
		return "", "", fmt.Errorf("%q: empty resource name: %w", s, errEmptyField)
	}
	if !isValidDNSLabel(namespace) {
		return "", "", fmt.Errorf("namespace %q in %q: %w", namespace, s, errInvalidDNSLabel)
	}
	if len(validation.IsDNS1123Subdomain(name)) > 0 {
		return "", "", fmt.Errorf("resource name %q in %q: %w", name, s, errInvalidDNSSubdomain)
	}

	return namespace, name, nil
}

// ErrHelp is returned by Parse when --help is shown. The caller should
// treat this as a successful exit (exit code 0).
var ErrHelp = errors.New("help requested")

// validationError is returned from the Action for validation failures.
// It prints the error message and help before Parse returns, so callers
// can rely on output already being written.
// Per-source debounce flag names, shared between the flag definitions and the
// negative-value validation.
const (
	flagFrontendDebounce    = "frontend-debounce"
	flagFrontendDebounceMax = "frontend-debounce-max"
	flagBackendDebounce     = "backend-debounce"
	flagBackendDebounceMax  = "backend-debounce-max"
	flagTLSCertDebounce     = "tls-cert-debounce"
	flagTLSCertDebounceMax  = "tls-cert-debounce-max"
)

func validationError(cmd *cli.Command, format string, args ...any) error {
	err := fmt.Errorf(format, args...) //nolint:err113 // dynamic validation messages; callers format context-specific user-facing text
	_, _ = fmt.Fprintf(cmd.Root().ErrWriter, "error: %v\n\n", err)
	_ = cli.ShowRootCommandHelp(cmd)

	return err
}

// resolveBroadcastTargetPort returns the port of the listen address matching
// targetName. When targetName is empty, the first listen address is used
// (validated in Parse to be a TCP listener). The target must be a listener the
// fan-out can reach with a plain HTTP request: a UDS listener has no port to
// dial, a PROXY-protocol listener drops any session that does not start
// with a PROXY preamble, and an https listener expects a TLS handshake. Each
// would fail every PURGE/BAN at the transport level while the broadcast
// endpoint still answered 200 OK.
func resolveBroadcastTargetPort(addrs []ListenAddrSpec, targetName string) (int32, error) {
	if targetName == "" {
		if addrs[0].hasProto("PROXY") {
			return 0, fmt.Errorf("the first --listen-addr %q %w", addrs[0].Raw, errListenAddrPROXY)
		}
		if addrs[0].hasProto("https") {
			return 0, fmt.Errorf("the first --listen-addr %q %w", addrs[0].Raw, errListenAddrHTTPS)
		}

		return addrs[0].Port, nil
	}
	for _, la := range addrs {
		if la.Name == targetName {
			if la.UDS {
				return 0, fmt.Errorf("--broadcast-target-listen-addr %q: %w", targetName, errListenAddrUDS)
			}
			if la.hasProto("PROXY") {
				return 0, fmt.Errorf("--broadcast-target-listen-addr %q: %w", targetName, errListenAddrPROXY)
			}
			if la.hasProto("https") {
				return 0, fmt.Errorf("--broadcast-target-listen-addr %q: %w", targetName, errListenAddrHTTPS)
			}

			return la.Port, nil
		}
	}

	return 0, fmt.Errorf("--broadcast-target-listen-addr %q: %w", targetName, errListenAddrNotFound)
}

// Parse parses command-line flags from args and returns a validated Config.
// The first element of args should be the program name (i.e. [os.Args]).
// Returns (nil, ErrHelp) when --help or --version is shown.
func Parse(version string, args []string) (*Config, error) {
	return parse(version, args, os.Stdout)
}

// parse is the internal implementation of Parse that accepts an [io.Writer] for
// output (used by --version). This allows tests to capture output without
// redirecting [os.Stdout].
var versionPrinterOnce sync.Once

func parse(version string, args []string, w io.Writer) (*Config, error) {
	versionPrinterOnce.Do(func() {
		cli.VersionPrinter = func(cmd *cli.Command) {
			_, _ = fmt.Fprintln(cmd.Root().Writer, cmd.Version)
		}
	})

	c := &Config{}

	var (
		rawBackends               []string
		rawBackendSelectors       []string
		rawListenAddrs            []string
		rawValues                 []string
		rawSecrets                []string
		rawTLSCerts               []string
		rawValuesDirs             []string
		templateDelims            string
		logLevel                  string
		rawFrontendDebounce       = time.Duration(-1)
		rawFrontendDebounceMax    = time.Duration(-1)
		rawBackendDebounce        = time.Duration(-1)
		rawBackendDebounceMax     = time.Duration(-1)
		rawTLSCertDebounce        = time.Duration(-1)
		rawTLSCertDebounceMax     = time.Duration(-1)
		rawDebounceLatencyBuckets string
		rawVinyldPath             string
		rawVinyladmPath           string
		rawVinylstatPath          string
		rawVinylncsaPath          string
		parsed                    bool
		actionErr                 error
	)

	cmd := &cli.Command{
		Name:                      "k8s-httpcache",
		Usage:                     "Kubernetes-native HTTP caching proxy built on Varnish",
		UsageText:                 "k8s-httpcache [flags] [-- varnishd-args...]",
		Version:                   version,
		Writer:                    w,
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			// Required
			&cli.StringFlag{
				Name:        "service-name",
				Aliases:     []string{"s"},
				Usage:       "Kubernetes Service to watch: [namespace/]service",
				Destination: &c.ServiceName,
			},
			&cli.StringFlag{
				Name:        "namespace",
				Aliases:     []string{"n"},
				Usage:       "Kubernetes namespace (used as default for services without a namespace/ prefix)",
				Destination: &c.Namespace,
			},
			&cli.StringFlag{
				Name:        "vcl-template",
				Aliases:     []string{"t"},
				Usage:       "Path to VCL Go template file",
				Destination: &c.VCLTemplate,
			},

			// Listen, backend, and values
			&cli.StringSliceFlag{
				Name:        "listen-addr",
				Aliases:     []string{"l"},
				Category:    catListen,
				Usage:       "Varnish listen address: [name=]address[,proto] (repeatable). Unix domain sockets ([name=]/path.sock[,proto] or @abstract) are passed through to varnishd but cannot be the first listen address or a broadcast target",
				DefaultText: defaultListenAddrText,
				Destination: &rawListenAddrs,
			},
			&cli.StringSliceFlag{
				Name:        "backend",
				Aliases:     []string{"b"},
				Category:    catListen,
				Usage:       "Backend service: name:[namespace/]service[:port|:port-name] (repeatable)",
				Destination: &rawBackends,
			},
			&cli.StringSliceFlag{
				Name:        "backend-selector",
				Category:    catListen,
				Usage:       "Label selector for backend service discovery: [namespace//]selector[:port|:port-name] (repeatable). Use '*//' prefix for all-namespace discovery.",
				Destination: &rawBackendSelectors,
			},
			&cli.StringSliceFlag{
				Name:        "values",
				Category:    catListen,
				Usage:       "ConfigMap to watch for template values: name:[namespace/]configmap (repeatable)",
				Destination: &rawValues,
			},
			&cli.StringSliceFlag{
				Name:        "secrets",
				Category:    catListen,
				Usage:       "Secret to watch for template values: name:[namespace/]secret (repeatable)",
				Destination: &rawSecrets,
			},
			&cli.StringSliceFlag{
				Name:        "tls-cert",
				Category:    catListen,
				Usage:       "kubernetes.io/tls Secret to install as a frontend TLS certificate (Varnish 9+): name:[namespace/]secret (repeatable; requires a --listen-addr with the 'https' protocol)",
				Destination: &rawTLSCerts,
			},
			&cli.StringSliceFlag{
				Name:        "values-dir",
				Category:    catListen,
				Usage:       "Directory to poll for YAML template values: name:/path/to/dir (repeatable)",
				Destination: &rawValuesDirs,
			},
			&cli.DurationFlag{
				Name:        "values-dir-poll-interval",
				Category:    catListen,
				Usage:       "Poll interval for --values-dir directories (only effective when --values-dir-watch is enabled)",
				Value:       5 * time.Second,
				Destination: &c.ValuesDirPollInterval,
			},
			&cli.StringSliceFlag{
				Name:        "exclude-annotations",
				Category:    catListen,
				Usage:       "Annotation keys or prefixes to exclude from backend annotations (repeatable; trailing * for prefix match, e.g. kubectl.kubernetes.io/*)",
				Destination: &c.ExcludeAnnotations,
			},

			// Varnish paths
			&cli.StringFlag{
				Name:        "varnishd-path",
				Category:    catPaths,
				Usage:       "Path to varnishd binary (Varnish Cache)",
				Value:       binVarnishd,
				Destination: &c.VarnishdPath,
			},
			&cli.StringFlag{
				Name:        "varnishadm-path",
				Category:    catPaths,
				Usage:       "Path to varnishadm binary (Varnish Cache)",
				Value:       binVarnishadm,
				Destination: &c.VarnishadmPath,
			},
			&cli.StringFlag{
				Name:        "varnishstat-path",
				Category:    catPaths,
				Usage:       "Path to varnishstat binary (Varnish Cache)",
				Value:       binVarnishstat,
				Destination: &c.VarnishstatPath,
			},

			// Vinyl Cache paths
			&cli.StringFlag{
				Name:        "vinyld-path",
				Category:    catPaths,
				Usage:       "Path to vinyld binary (Vinyl Cache 9+; takes precedence over --varnishd-path)",
				Destination: &rawVinyldPath,
			},
			&cli.StringFlag{
				Name:        "vinyladm-path",
				Category:    catPaths,
				Usage:       "Path to vinyladm binary (Vinyl Cache 9+; takes precedence over --varnishadm-path)",
				Destination: &rawVinyladmPath,
			},
			&cli.StringFlag{
				Name:        "vinylstat-path",
				Category:    catPaths,
				Usage:       "Path to vinylstat binary (Vinyl Cache 9+; takes precedence over --varnishstat-path)",
				Destination: &rawVinylstatPath,
			},
			&cli.StringFlag{
				Name:        "vinylncsa-path",
				Category:    catPaths,
				Usage:       "Path to vinylncsa binary (Vinyl Cache 9+; takes precedence over --varnishncsa-path)",
				Destination: &rawVinylncsaPath,
			},
			&cli.DurationFlag{
				Name:        "admin-timeout",
				Category:    catPaths,
				Usage:       "Max time to wait for the cache admin CLI to become ready",
				Value:       30 * time.Second,
				Destination: &c.AdminTimeout,
			},

			// Broadcast
			&cli.StringFlag{
				Name:        "broadcast-addr",
				Category:    catBroadcast,
				Usage:       `Listen address for the broadcast HTTP server ("none" to disable)`,
				Value:       ":8088",
				Destination: &c.BroadcastAddr,
			},
			&cli.StringFlag{
				Name:        "broadcast-target-listen-addr",
				Category:    catBroadcast,
				Usage:       "Name of the --listen-addr to target for fan-out; must be a plain HTTP TCP listener (not PROXY, https or a unix socket) (default: first --listen-addr; only effective when broadcast is enabled)",
				Destination: &c.BroadcastTargetListenAddr,
			},
			&cli.DurationFlag{
				Name:        "broadcast-drain-timeout",
				Category:    catBroadcast,
				Usage:       "Time to wait for broadcast connections to drain before shutting down (only effective when broadcast is enabled)",
				Value:       30 * time.Second,
				Destination: &c.BroadcastDrainTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-shutdown-timeout",
				Category:    catBroadcast,
				Usage:       "Time to wait for in-flight broadcast requests to finish after draining (only effective when broadcast is enabled)",
				Value:       5 * time.Second,
				Destination: &c.BroadcastShutdownTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-server-idle-timeout",
				Category:    catBroadcast,
				Usage:       "Max time a client keep-alive connection to the broadcast server can stay idle (only effective when broadcast is enabled)",
				Value:       120 * time.Second,
				Destination: &c.BroadcastServerIdleTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-read-header-timeout",
				Category:    catBroadcast,
				Usage:       "Max time to read request headers on the broadcast server (only effective when broadcast is enabled)",
				Value:       10 * time.Second,
				Destination: &c.BroadcastReadHeaderTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-client-idle-timeout",
				Category:    catBroadcast,
				Usage:       "Max time an idle connection to a Varnish pod is kept in the broadcast client pool (only effective when broadcast is enabled)",
				Value:       4 * time.Second,
				Destination: &c.BroadcastClientIdleTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-client-timeout",
				Category:    catBroadcast,
				Usage:       "Timeout for each fan-out request to a Varnish pod (only effective when broadcast is enabled)",
				Value:       3 * time.Second,
				Destination: &c.BroadcastClientTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-read-timeout",
				Category:    catBroadcast,
				Usage:       "Max time to read the entire request (headers + body) on the broadcast server; bounds slow-body clients (`0` disables; only effective when broadcast is enabled)",
				Value:       15 * time.Second,
				Destination: &c.BroadcastReadTimeout,
			},
			&cli.DurationFlag{
				Name:        "broadcast-write-timeout",
				Category:    catBroadcast,
				Usage:       "Max time from end of request headers to end of response write on the broadcast server; bounds slow-read clients. Must exceed --broadcast-read-timeout + --broadcast-client-timeout (`0` disables; only effective when broadcast is enabled)",
				Value:       30 * time.Second,
				Destination: &c.BroadcastWriteTimeout,
			},

			// Metrics
			&cli.StringFlag{
				Name:        "metrics-addr",
				Category:    catMetrics,
				Usage:       `Listen address for Prometheus metrics ("none" to disable)`,
				Value:       ":9101",
				Destination: &c.MetricsAddr,
			},
			&cli.DurationFlag{
				Name:        "metrics-read-header-timeout",
				Category:    catMetrics,
				Usage:       "Max time to read request headers on the metrics server",
				Value:       10 * time.Second,
				Destination: &c.MetricsReadHeaderTimeout,
			},
			&cli.DurationFlag{
				Name:        "metrics-read-timeout",
				Category:    catMetrics,
				Usage:       "Max time to read the entire request on the metrics server (`0` disables)",
				Value:       15 * time.Second,
				Destination: &c.MetricsReadTimeout,
			},
			&cli.DurationFlag{
				Name:        "metrics-write-timeout",
				Category:    catMetrics,
				Usage:       "Max time to write the response on the metrics server; bounds slow-read clients (`0` disables)",
				Value:       15 * time.Second,
				Destination: &c.MetricsWriteTimeout,
			},
			&cli.DurationFlag{
				Name:        "metrics-idle-timeout",
				Category:    catMetrics,
				Usage:       "Max time a keep-alive connection to the metrics server can stay idle (`0` disables)",
				Value:       120 * time.Second,
				Destination: &c.MetricsIdleTimeout,
			},
			&cli.BoolFlag{
				Name:        "varnishstat-export",
				Category:    catMetrics,
				Usage:       "Enable varnishstat Prometheus exporter (exports all varnishstat counters on /metrics)",
				Destination: &c.VarnishstatExport,
			},
			&cli.StringSliceFlag{
				Name:        "varnishstat-export-filter",
				Category:    catMetrics,
				Usage:       "Counter groups to export, comma-separated or repeatable (e.g. MAIN,SMA,VBE); empty exports all (only effective when --varnishstat-export is enabled)",
				Destination: &c.VarnishstatExportFilter,
			},

			// Access logging
			&cli.BoolFlag{
				Name:        "varnishncsa-enabled",
				Aliases:     []string{"vinylncsa-enabled"},
				Category:    catLogging,
				Usage:       "Enable access logging subprocess (varnishncsa / vinylncsa)",
				Destination: &c.VarnishncsaEnabled,
			},
			&cli.StringFlag{
				Name:        "varnishncsa-path",
				Category:    catLogging,
				Usage:       "Path to varnishncsa binary (Varnish Cache)",
				Value:       binVarnishncsa,
				Destination: &c.VarnishncsaPath,
			},
			&cli.StringFlag{
				Name:        "varnishncsa-format",
				Category:    catLogging,
				Usage:       `Custom log format string (passed as -F; only effective with --varnishncsa-enabled)`,
				Destination: &c.VarnishncsaFormat,
			},
			&cli.StringFlag{
				Name:        "varnishncsa-query",
				Category:    catLogging,
				Usage:       `VSL query expression (passed as -q; only effective with --varnishncsa-enabled)`,
				Destination: &c.VarnishncsaQuery,
			},
			&cli.BoolFlag{
				Name:        "varnishncsa-backend",
				Category:    catLogging,
				Usage:       "Log backend requests instead of client requests (passes -b; only effective with --varnishncsa-enabled)",
				Destination: &c.VarnishncsaBackend,
			},
			&cli.StringFlag{
				Name:        "varnishncsa-output",
				Category:    catLogging,
				Usage:       `Output file path (default: stdout; only effective with --varnishncsa-enabled)`,
				Destination: &c.VarnishncsaOutput,
			},
			&cli.StringFlag{
				Name:        "varnishncsa-prefix",
				Category:    catLogging,
				Usage:       `Prefix prepended to each access log line on stdout (only effective with --varnishncsa-enabled)`,
				Value:       "[access] ",
				Destination: &c.VarnishncsaPrefix,
			},

			// Drain
			&cli.BoolFlag{
				Name:        "drain",
				Category:    catDrain,
				Usage:       "Enable graceful connection draining on shutdown",
				Destination: &c.Drain,
			},
			&cli.DurationFlag{
				Name:        "drain-delay",
				Category:    catDrain,
				Usage:       "Delay after marking backend sick before polling for active sessions (only effective when --drain is enabled)",
				Value:       15 * time.Second,
				Destination: &c.DrainDelay,
			},
			&cli.DurationFlag{
				Name:        "drain-poll-interval",
				Category:    catDrain,
				Usage:       "Poll interval for active sessions during graceful drain (only effective when --drain is enabled)",
				Value:       1 * time.Second,
				Destination: &c.DrainPollInterval,
			},
			&cli.DurationFlag{
				Name:        "drain-timeout",
				Category:    catDrain,
				Usage:       "Max time to wait for active sessions to reach 0 (0 to skip session polling; only effective when --drain is enabled)",
				Destination: &c.DrainTimeout,
			},

			// Template
			&cli.StringFlag{
				Name:        "template-delims",
				Category:    catTemplate,
				Usage:       `Template delimiters as a space-separated pair (e.g. "<< >>" or "{{ }}")`,
				Value:       "<< >>",
				Destination: &templateDelims,
			},
			&cli.StringFlag{
				Name:        "template-funcs",
				Category:    catTemplate,
				Usage:       `Template function library ("sprig" or "sprout")`,
				Value:       templateFuncsSprig,
				Destination: &c.TemplateFuncs,
			},
			&cli.StringFlag{
				Name:        "zone",
				Category:    catTemplate,
				Usage:       "Topology zone of this Varnish pod (overrides auto-detection from NODE_NAME)",
				Destination: &c.Zone,
			},

			// Timing and logging
			&cli.DurationFlag{
				Name:        "debounce",
				Category:    catTiming,
				Usage:       "Debounce duration for endpoint changes",
				Value:       2 * time.Second,
				Destination: &c.Debounce,
			},
			&cli.DurationFlag{
				Name:        "debounce-max",
				Category:    catTiming,
				Usage:       "Maximum debounce duration before a reload is forced (0 disables; only effective when events arrive within the --debounce window)",
				Destination: &c.DebounceMax,
			},
			&cli.DurationFlag{
				Name:        flagFrontendDebounce,
				Category:    catTiming,
				Usage:       "Debounce duration for frontend (--service-name) changes; overrides --debounce for the frontend group",
				Value:       time.Duration(-1),
				DefaultText: defaultTextUsesDebounce,
				Destination: &rawFrontendDebounce,
			},
			&cli.DurationFlag{
				Name:        flagFrontendDebounceMax,
				Category:    catTiming,
				Usage:       "Maximum debounce duration for frontend changes; overrides --debounce-max for the frontend group",
				Value:       time.Duration(-1),
				DefaultText: defaultTextUsesDebounceMax,
				Destination: &rawFrontendDebounceMax,
			},
			&cli.DurationFlag{
				Name:        flagBackendDebounce,
				Category:    catTiming,
				Usage:       "Debounce duration for backend (--backend, --values, --values-dir, template) changes; overrides --debounce for the backend group",
				Value:       time.Duration(-1),
				DefaultText: defaultTextUsesDebounce,
				Destination: &rawBackendDebounce,
			},
			&cli.DurationFlag{
				Name:        flagBackendDebounceMax,
				Category:    catTiming,
				Usage:       "Maximum debounce duration for backend changes; overrides --debounce-max for the backend group",
				Value:       time.Duration(-1),
				DefaultText: defaultTextUsesDebounceMax,
				Destination: &rawBackendDebounceMax,
			},
			&cli.DurationFlag{
				Name:        flagTLSCertDebounce,
				Category:    catTiming,
				Usage:       "Debounce duration for --tls-cert Secret changes; overrides --debounce for the TLS certificate group",
				Value:       time.Duration(-1),
				DefaultText: defaultTextUsesDebounce,
				Destination: &rawTLSCertDebounce,
			},
			&cli.DurationFlag{
				Name:        flagTLSCertDebounceMax,
				Category:    catTiming,
				Usage:       "Maximum debounce duration for --tls-cert changes; overrides --debounce-max for the TLS certificate group",
				Value:       time.Duration(-1),
				DefaultText: defaultTextUsesDebounceMax,
				Destination: &rawTLSCertDebounceMax,
			},
			&cli.DurationFlag{
				Name:        "shutdown-timeout",
				Category:    catTiming,
				Usage:       "Time to wait for varnishd to exit before sending SIGKILL (0 = wait indefinitely)",
				Value:       30 * time.Second,
				Destination: &c.ShutdownTimeout,
			},
			&cli.DurationFlag{
				Name:        "startup-timeout",
				Category:    catTiming,
				Usage:       "Max time to wait for the initial endpoint snapshot from all watchers before giving up (0 disables the limit). Guards against hanging startup when the Kubernetes API is unreachable",
				Value:       3 * time.Minute,
				Destination: &c.StartupTimeout,
			},
			&cli.DurationFlag{
				Name:        "kube-api-timeout",
				Category:    catTiming,
				Usage:       "Timeout for one-shot Kubernetes API calls made at startup (node zone lookup, pod UID lookup); does not affect informer watches (`0` disables the limit)",
				Value:       30 * time.Second,
				Destination: &c.KubeAPITimeout,
			},
			&cli.DurationFlag{
				Name:        "vcl-template-watch-interval",
				Category:    catTiming,
				Usage:       "Poll interval for VCL template file changes (only effective when --file-watch is enabled)",
				Value:       5 * time.Second,
				Destination: &c.VCLTemplateWatchInterval,
			},
			&cli.BoolFlag{
				Name:        "file-watch",
				Category:    catTiming,
				Usage:       "Watch the VCL template file for changes (and the default for --values-dir-watch). Disable with --file-watch=false.",
				Value:       true,
				Destination: &c.FileWatch,
			},
			&cli.BoolFlag{
				Name:        "values-dir-watch",
				Category:    catTiming,
				Usage:       "Watch --values-dir directories for changes (default: follows --file-watch). Set independently to decouple values-dir reloads from VCL template reloads.",
				Value:       true,
				Destination: &c.ValuesDirWatch,
			},
			&cli.IntFlag{
				Name:        "vcl-reload-retries",
				Category:    catTiming,
				Usage:       "Max retry attempts for vcl.load failures (0 disables retries)",
				Value:       3,
				Destination: &c.VCLReloadRetries,
			},
			&cli.DurationFlag{
				Name:        "vcl-reload-retry-interval",
				Category:    catTiming,
				Usage:       "Wait between vcl.load retry attempts",
				Value:       2 * time.Second,
				Destination: &c.VCLReloadRetryInterval,
			},
			&cli.IntFlag{
				Name:        "vcl-kept",
				Category:    catTiming,
				Usage:       "Number of old VCL objects to retain after reload (0 discards all)",
				Value:       0,
				Destination: &c.VCLKept,
			},
			&cli.StringFlag{
				Name:        "debounce-latency-buckets",
				Category:    catTiming,
				Usage:       "Comma-separated histogram bucket boundaries (seconds) for debounce_latency_seconds",
				Value:       "0.01,0.05,0.1,0.25,0.5,1,2.5,5,10",
				Destination: &rawDebounceLatencyBuckets,
			},
			&cli.StringFlag{
				Name:        "log-level",
				Category:    catTiming,
				Usage:       "Log level (DEBUG, INFO, WARN, ERROR)",
				Value:       logLevelInfo,
				Destination: &logLevel,
			},
			&cli.StringFlag{
				Name:        "log-format",
				Category:    catTiming,
				Usage:       "Log format (text, json)",
				Value:       logFormatText,
				Destination: &c.LogFormat,
			},

			// Process sandbox
			&cli.BoolFlag{
				Name:        "landlock",
				Category:    catSandbox,
				Usage:       "Restrict the controller (and the varnishadm/varnishstat/varnishncsa it starts, not varnishd) with Landlock once varnishd runs: file access to the paths it needs, execution to those binaries, TCP bind to its own ports. Best effort by kernel. Disable with --landlock=false.",
				Value:       true,
				Destination: &c.Landlock,
			},
			&cli.BoolFlag{
				Name:        "seccomp",
				Category:    catSandbox,
				Usage:       "Install a seccomp filter on the controller once varnishd runs: listen, Multipath TCP sockets, io_uring and foreign-ABI syscalls fail with EPERM. Disable with --seccomp=false.",
				Value:       true,
				Destination: &c.Seccomp,
			},
			&cli.BoolFlag{
				Name:        "varnishd-landlock",
				Category:    catSandbox,
				Usage:       "Start varnishd under Landlock: it (and the C compiler it runs) can't read the controller's Kubernetes credentials (the service account token, a kubeconfig) or execute anything but varnishd, the shell, rm and the C toolchain. Everything else stays accessible to VCL. Best effort by kernel. Disable with --varnishd-landlock=false.",
				Value:       true,
				Destination: &c.VarnishdLandlock,
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			parsed = true

			// Check required flags.
			if c.ServiceName == "" {
				actionErr = validationError(cmd, "--service-name is required")

				return nil
			}
			if c.Namespace == "" {
				actionErr = validationError(cmd, "--namespace is required")

				return nil
			}
			if !isValidDNSLabel(c.Namespace) {
				actionErr = validationError(cmd, "--namespace %q is not a valid RFC 1123 DNS label", c.Namespace)

				return nil
			}
			if c.VCLTemplate == "" {
				actionErr = validationError(cmd, "--vcl-template is required")

				return nil
			}

			// Parse template delimiters.
			parts := strings.Fields(templateDelims)
			if len(parts) != 2 {
				actionErr = validationError(cmd, "--template-delims must be exactly two tokens, got %d in %q", len(parts), templateDelims)

				return nil
			}
			// Identical delimiters make text/template parsing degenerate
			// (a bare delimiter in template text becomes an empty action);
			// reject them here with a clear message instead of surfacing a
			// cryptic parse error at renderer startup.
			if parts[0] == parts[1] {
				actionErr = validationError(cmd, "--template-delims left and right delimiters must differ, got %q", templateDelims)

				return nil
			}
			c.TemplateDelimLeft = parts[0]
			c.TemplateDelimRight = parts[1]

			// Validate template function library.
			switch c.TemplateFuncs {
			case templateFuncsSprig, "sprout":
			default:
				actionErr = validationError(cmd, "--template-funcs must be \"sprig\" or \"sprout\", got %q", c.TemplateFuncs)

				return nil
			}

			// Validate log level.
			err := c.LogLevel.UnmarshalText([]byte(logLevel))
			if err != nil {
				actionErr = validationError(cmd, "--log-level: %v", err)

				return nil
			}

			// Validate log format.
			switch c.LogFormat {
			case logFormatText, logFormatJSON:
			default:
				actionErr = validationError(cmd, "--log-format must be \"text\" or \"json\", got %q", c.LogFormat)

				return nil
			}

			// Validate debounce (negative breaks time.NewTimer semantics).
			if c.Debounce < 0 {
				actionErr = validationError(cmd, "--debounce must be >= 0, got %v", c.Debounce)

				return nil
			}

			// Validate debounce-max.
			if c.DebounceMax < 0 {
				actionErr = validationError(cmd, "--debounce-max must be >= 0, got %v", c.DebounceMax)

				return nil
			}
			if c.DebounceMax > 0 && c.DebounceMax < c.Debounce {
				actionErr = validationError(cmd, "--debounce-max (%v) must be >= --debounce (%v)", c.DebounceMax, c.Debounce)

				return nil
			}

			// Per-source debounce flags: reject user-supplied negatives just
			// like the global flags above. The -1 default is only the internal
			// "unset → use global" sentinel; without the IsSet check a typo
			// like --frontend-debounce=-5s would be silently coerced to the
			// global value instead of erroring.
			for _, f := range []struct {
				name string
				v    time.Duration
			}{
				{flagFrontendDebounce, rawFrontendDebounce},
				{flagFrontendDebounceMax, rawFrontendDebounceMax},
				{flagBackendDebounce, rawBackendDebounce},
				{flagBackendDebounceMax, rawBackendDebounceMax},
				{flagTLSCertDebounce, rawTLSCertDebounce},
				{flagTLSCertDebounceMax, rawTLSCertDebounceMax},
			} {
				if cmd.IsSet(f.name) && f.v < 0 {
					actionErr = validationError(cmd, "--%s must be >= 0, got %v", f.name, f.v)

					return nil
				}
			}

			// Resolve per-source debounce flags (sentinel -1 → global).
			if rawFrontendDebounce < 0 {
				c.FrontendDebounce = c.Debounce
			} else {
				c.FrontendDebounce = rawFrontendDebounce
			}
			if rawFrontendDebounceMax < 0 {
				c.FrontendDebounceMax = c.DebounceMax
			} else {
				c.FrontendDebounceMax = rawFrontendDebounceMax
			}
			if rawBackendDebounce < 0 {
				c.BackendDebounce = c.Debounce
			} else {
				c.BackendDebounce = rawBackendDebounce
			}
			if rawBackendDebounceMax < 0 {
				c.BackendDebounceMax = c.DebounceMax
			} else {
				c.BackendDebounceMax = rawBackendDebounceMax
			}
			if rawTLSCertDebounce < 0 {
				c.TLSCertDebounce = c.Debounce
			} else {
				c.TLSCertDebounce = rawTLSCertDebounce
			}
			if rawTLSCertDebounceMax < 0 {
				c.TLSCertDebounceMax = c.DebounceMax
			} else {
				c.TLSCertDebounceMax = rawTLSCertDebounceMax
			}

			// Validate per-source debounce-max.
			if c.FrontendDebounceMax > 0 && c.FrontendDebounceMax < c.FrontendDebounce {
				actionErr = validationError(cmd, "--frontend-debounce-max (%v) must be >= --frontend-debounce (%v)", c.FrontendDebounceMax, c.FrontendDebounce)

				return nil
			}
			if c.BackendDebounceMax > 0 && c.BackendDebounceMax < c.BackendDebounce {
				actionErr = validationError(cmd, "--backend-debounce-max (%v) must be >= --backend-debounce (%v)", c.BackendDebounceMax, c.BackendDebounce)

				return nil
			}
			if c.TLSCertDebounceMax > 0 && c.TLSCertDebounceMax < c.TLSCertDebounce {
				actionErr = validationError(cmd, "--tls-cert-debounce-max (%v) must be >= --tls-cert-debounce (%v)", c.TLSCertDebounceMax, c.TLSCertDebounce)

				return nil
			}

			// Validate VCL reload retries.
			if c.VCLReloadRetries < 0 {
				actionErr = validationError(cmd, "--vcl-reload-retries must be >= 0, got %d", c.VCLReloadRetries)

				return nil
			}
			if c.VCLReloadRetryInterval < 0 {
				actionErr = validationError(cmd, "--vcl-reload-retry-interval must be >= 0, got %v", c.VCLReloadRetryInterval)

				return nil
			}

			// Validate VCL kept.
			if c.VCLKept < 0 {
				actionErr = validationError(cmd, "--vcl-kept must be >= 0, got %d", c.VCLKept)

				return nil
			}

			// Validate ticker-based intervals (time.NewTicker panics on <= 0).
			if c.ValuesDirPollInterval <= 0 {
				actionErr = validationError(cmd, "--values-dir-poll-interval must be > 0, got %v", c.ValuesDirPollInterval)

				return nil
			}
			if c.VCLTemplateWatchInterval <= 0 {
				actionErr = validationError(cmd, "--vcl-template-watch-interval must be > 0, got %v", c.VCLTemplateWatchInterval)

				return nil
			}
			if c.DrainPollInterval <= 0 {
				actionErr = validationError(cmd, "--drain-poll-interval must be > 0, got %v", c.DrainPollInterval)

				return nil
			}

			// Validate HTTP server timeouts (negative breaks http.Server).
			if c.MetricsReadHeaderTimeout < 0 {
				actionErr = validationError(cmd, "--metrics-read-header-timeout must be >= 0, got %v", c.MetricsReadHeaderTimeout)

				return nil
			}
			if c.BroadcastReadHeaderTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-read-header-timeout must be >= 0, got %v", c.BroadcastReadHeaderTimeout)

				return nil
			}
			if c.BroadcastServerIdleTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-server-idle-timeout must be >= 0, got %v", c.BroadcastServerIdleTimeout)

				return nil
			}

			// Validate remaining timeouts (negative causes broken behavior).
			// 0 is rejected too: unlike the other zero-permitting durations,
			// AdminTimeout has no "disabled" semantics - waitForAdmin computes
			// an already-expired deadline and startup always fails with a
			// misleading timeout error.
			if c.AdminTimeout <= 0 {
				actionErr = validationError(cmd, "--admin-timeout must be > 0, got %v", c.AdminTimeout)

				return nil
			}
			if c.ShutdownTimeout < 0 {
				actionErr = validationError(cmd, "--shutdown-timeout must be >= 0, got %v", c.ShutdownTimeout)

				return nil
			}
			if c.StartupTimeout < 0 {
				actionErr = validationError(cmd, "--startup-timeout must be >= 0, got %v", c.StartupTimeout)

				return nil
			}
			if c.KubeAPITimeout < 0 {
				actionErr = validationError(cmd, "--kube-api-timeout must be >= 0, got %v", c.KubeAPITimeout)

				return nil
			}
			if c.BroadcastReadTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-read-timeout must be >= 0, got %v", c.BroadcastReadTimeout)

				return nil
			}
			if c.BroadcastWriteTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-write-timeout must be >= 0, got %v", c.BroadcastWriteTimeout)

				return nil
			}
			if c.MetricsReadTimeout < 0 {
				actionErr = validationError(cmd, "--metrics-read-timeout must be >= 0, got %v", c.MetricsReadTimeout)

				return nil
			}
			if c.MetricsWriteTimeout < 0 {
				actionErr = validationError(cmd, "--metrics-write-timeout must be >= 0, got %v", c.MetricsWriteTimeout)

				return nil
			}
			if c.MetricsIdleTimeout < 0 {
				actionErr = validationError(cmd, "--metrics-idle-timeout must be >= 0, got %v", c.MetricsIdleTimeout)

				return nil
			}
			if c.BroadcastDrainTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-drain-timeout must be >= 0, got %v", c.BroadcastDrainTimeout)

				return nil
			}
			if c.BroadcastShutdownTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-shutdown-timeout must be >= 0, got %v", c.BroadcastShutdownTimeout)

				return nil
			}
			if c.BroadcastClientTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-client-timeout must be >= 0, got %v", c.BroadcastClientTimeout)

				return nil
			}
			if c.BroadcastClientIdleTimeout < 0 {
				actionErr = validationError(cmd, "--broadcast-client-idle-timeout must be >= 0, got %v", c.BroadcastClientIdleTimeout)

				return nil
			}
			if c.DrainDelay < 0 {
				actionErr = validationError(cmd, "--drain-delay must be >= 0, got %v", c.DrainDelay)

				return nil
			}
			if c.DrainTimeout < 0 {
				actionErr = validationError(cmd, "--drain-timeout must be >= 0, got %v", c.DrainTimeout)

				return nil
			}

			// Parse debounce latency buckets.
			for p := range strings.SplitSeq(rawDebounceLatencyBuckets, ",") {
				v, parseErr := strconv.ParseFloat(strings.TrimSpace(p), 64)
				if parseErr != nil {
					actionErr = validationError(cmd, "--debounce-latency-buckets: invalid value %q: %v", p, parseErr)

					return nil
				}
				// NaN must be rejected explicitly: NaN <= 0 is false, so it
				// would pass the positivity check, survive slices.Compact
				// (NaN != NaN), and poison the histogram with le="NaN" series.
				// +Inf likewise: strconv.ParseFloat accepts "Inf"/"Infinity"
				// (any case, optional sign), and prometheus strips a trailing
				// +Inf bucket, so an Inf-only list would leave the histogram
				// with zero finite buckets.
				if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
					actionErr = validationError(cmd, "--debounce-latency-buckets: bucket boundaries must be positive finite numbers, got %v", v)

					return nil
				}
				c.DebounceLatencyBuckets = append(c.DebounceLatencyBuckets, v)
			}
			slices.Sort(c.DebounceLatencyBuckets)
			// Drop duplicates: prometheus.NewHistogram panics unless bucket
			// boundaries are strictly increasing.
			c.DebounceLatencyBuckets = slices.Compact(c.DebounceLatencyBuckets)

			// Validate VCL template file exists.
			_, err = os.Stat(c.VCLTemplate)
			if err != nil {
				actionErr = validationError(cmd, "vcl-template file %q: %v", c.VCLTemplate, err)

				return nil
			}

			// Parse listen addresses.
			var listenAddrs listenAddrFlags
			for _, raw := range rawListenAddrs {
				err = listenAddrs.Set(raw)
				if err != nil {
					actionErr = validationError(cmd, "%v", err)

					return nil
				}
			}

			// Default listen address if none provided.
			if len(listenAddrs) == 0 {
				err = listenAddrs.Set("http=:8080,HTTP")
				if err != nil {
					actionErr = fmt.Errorf("default --listen-addr: %w", err)

					return nil
				}
			}

			// The first listen address must be TCP: the readiness probe dials
			// its port, and it is the default broadcast fan-out target.
			if listenAddrs[0].UDS {
				actionErr = validationError(cmd,
					"the first --listen-addr must be a TCP host:port (the readiness probe dials it); a unix domain socket listener like %q can only be an additional --listen-addr",
					listenAddrs[0].Raw)

				return nil
			}

			// Validate listen address name uniqueness.
			seenLA := make(map[string]bool, len(listenAddrs))
			for _, la := range listenAddrs {
				if la.Name != "" {
					if seenLA[la.Name] {
						actionErr = validationError(cmd, "duplicate --listen-addr name %q", la.Name)

						return nil
					}
					seenLA[la.Name] = true
				}
			}
			c.ListenAddrs = []ListenAddrSpec(listenAddrs)

			// Reject empty values; use "none" to disable optional servers.
			if c.BroadcastAddr == "" {
				actionErr = validationError(cmd, "--broadcast-addr must not be empty (use %q to disable)", "none")

				return nil
			}
			if c.MetricsAddr == "" {
				actionErr = validationError(cmd, "--metrics-addr must not be empty (use %q to disable)", "none")

				return nil
			}

			// Normalize "none" to empty string to disable optional servers.
			if c.BroadcastAddr == "none" {
				c.BroadcastAddr = ""
			}
			if c.MetricsAddr == "none" {
				c.MetricsAddr = ""
			}

			// The root command disables urfave/cli's slice separator (varnishd
			// pass-through values must survive verbatim), so the documented
			// comma-separated counter group list has to be split here. Without
			// it "MAIN,SMA" would reach the exporter as one group name that
			// matches no counter prefix and silently export nothing, and an
			// empty value would do the same instead of exporting all groups.
			c.VarnishstatExportFilter = splitCommaList(c.VarnishstatExportFilter)

			// Resolve broadcast target port from the named listen address.
			if c.BroadcastAddr != "" {
				port, resolveErr := resolveBroadcastTargetPort(c.ListenAddrs, c.BroadcastTargetListenAddr)
				if resolveErr != nil {
					actionErr = validationError(cmd, "%v", resolveErr)

					return nil
				}
				c.BroadcastTargetPort = port

				// The broadcast server's WriteTimeout bounds the whole handler
				// after the request headers are read - reading the request body
				// (up to --broadcast-read-timeout) and the parallel fan-out to
				// pods (up to --broadcast-client-timeout) - before the response
				// is written. If it does not exceed read + client, a slow
				// request can trip the write deadline and truncate the fan-out
				// response, so enforce the constraint documented on the flag.
				// A write timeout of 0 disables the deadline and is exempt.
				// The comparison is written as a subtraction because both
				// operands may be up to math.MaxInt64 (time.ParseDuration
				// accepts 2562047h47m16.854775807s and the flags are only
				// checked for sign): summing them would wrap negative and
				// silently disable the check, while write - client cannot
				// overflow for non-negative operands.
				if c.BroadcastWriteTimeout > 0 && c.BroadcastWriteTimeout-c.BroadcastClientTimeout <= c.BroadcastReadTimeout {
					actionErr = validationError(cmd, "--broadcast-write-timeout (%v) must exceed --broadcast-read-timeout (%v) + --broadcast-client-timeout (%v)",
						c.BroadcastWriteTimeout, c.BroadcastReadTimeout, c.BroadcastClientTimeout)

					return nil
				}
			}

			// Resolve frontend service namespace.
			ns, svc, err := parseNamespacedService(c.ServiceName, c.Namespace)
			if err != nil {
				actionErr = validationError(cmd, "--service-name: %v", err)

				return nil
			}
			c.ServiceNamespace = ns
			c.ServiceName = svc

			// Parse and validate backends.
			var backends backendFlags
			for _, raw := range rawBackends {
				err = backends.Set(raw)
				if err != nil {
					actionErr = validationError(cmd, "%v", err)

					return nil
				}
			}
			seen := make(map[string]bool, len(backends))
			for i, b := range backends {
				if seen[b.Name] {
					actionErr = validationError(cmd, "duplicate --backend name %q", b.Name)

					return nil
				}
				seen[b.Name] = true

				ns, svc, err := parseNamespacedService(b.ServiceName, c.Namespace)
				if err != nil {
					actionErr = validationError(cmd, "--backend %q: %v", b.Name, err)

					return nil
				}
				backends[i].Namespace = ns
				backends[i].ServiceName = svc
			}
			c.Backends = []BackendSpec(backends)

			// Parse and validate backend selectors.
			for _, raw := range rawBackendSelectors {
				spec, err := parseBackendSelector(raw, c.Namespace)
				if err != nil {
					actionErr = validationError(cmd, "--backend-selector %q: %v", raw, err)

					return nil
				}
				c.BackendSelectors = append(c.BackendSelectors, spec)
			}

			// Parse and validate values.
			var values valuesFlags
			for _, raw := range rawValues {
				err := values.Set(raw)
				if err != nil {
					actionErr = validationError(cmd, "%v", err)

					return nil
				}
			}
			seenValues := make(map[string]bool, len(values)+len(rawValuesDirs))
			for i, v := range values {
				if seenValues[v.Name] {
					actionErr = validationError(cmd, "duplicate --values name %q", v.Name)

					return nil
				}
				seenValues[v.Name] = true

				ns, cm, err := parseNamespacedResource(v.ConfigMapName, c.Namespace)
				if err != nil {
					actionErr = validationError(cmd, "--values %q: %v", v.Name, err)

					return nil
				}
				values[i].Namespace = ns
				values[i].ConfigMapName = cm
			}
			c.Values = []ValuesSpec(values)

			// Parse and validate secrets.
			var secrets secretsFlags
			for _, raw := range rawSecrets {
				err := secrets.Set(raw)
				if err != nil {
					actionErr = validationError(cmd, "%v", err)

					return nil
				}
			}
			seenSecrets := make(map[string]bool, len(secrets))
			for i, s := range secrets {
				if seenSecrets[s.Name] {
					actionErr = validationError(cmd, "duplicate --secrets name %q", s.Name)

					return nil
				}
				seenSecrets[s.Name] = true

				ns, sec, err := parseNamespacedResource(s.SecretName, c.Namespace)
				if err != nil {
					actionErr = validationError(cmd, "--secrets %q: %v", s.Name, err)

					return nil
				}
				secrets[i].Namespace = ns
				secrets[i].SecretName = sec
			}
			c.Secrets = []SecretsSpec(secrets)

			// Parse and validate TLS certificates.
			var tlsCerts tlsCertFlags
			for _, raw := range rawTLSCerts {
				err := tlsCerts.Set(raw)
				if err != nil {
					actionErr = validationError(cmd, "%v", err)

					return nil
				}
			}
			seenTLSCerts := make(map[string]bool, len(tlsCerts))
			for i, tc := range tlsCerts {
				if seenTLSCerts[tc.Name] {
					actionErr = validationError(cmd, "duplicate --tls-cert name %q", tc.Name)

					return nil
				}
				seenTLSCerts[tc.Name] = true

				ns, sec, err := parseNamespacedResource(tc.SecretName, c.Namespace)
				if err != nil {
					actionErr = validationError(cmd, "--tls-cert %q: %v", tc.Name, err)

					return nil
				}
				tlsCerts[i].Namespace = ns
				tlsCerts[i].SecretName = sec
			}
			c.TLSCerts = []TLSCertSpec(tlsCerts)

			// TLS certificates need an https listener to serve traffic.
			if len(c.TLSCerts) > 0 && !hasHTTPSListener(c.ListenAddrs) {
				actionErr = validationError(cmd, "--tls-cert %w", errNoHTTPSListener)

				return nil
			}

			// Parse and validate values-dir.
			var valuesDirs valuesDirFlags
			for _, raw := range rawValuesDirs {
				err := valuesDirs.Set(raw)
				if err != nil {
					actionErr = validationError(cmd, "%v", err)

					return nil
				}
			}
			for _, vd := range valuesDirs {
				if seenValues[vd.Name] {
					actionErr = validationError(cmd, "duplicate values name %q (across --values and --values-dir)", vd.Name)

					return nil
				}
				seenValues[vd.Name] = true

				info, err := os.Stat(vd.Path)
				if err != nil {
					actionErr = validationError(cmd, "--values-dir %q: %v", vd.Name, err)

					return nil
				}
				if !info.IsDir() {
					actionErr = validationError(cmd, "--values-dir %q: path %q is not a directory", vd.Name, vd.Path)

					return nil
				}
			}
			c.ValuesDirs = []ValuesDirSpec(valuesDirs)

			// --values-dir-watch defaults to --file-watch when not explicitly set,
			// so --file-watch=false still disables values-dir polling (as before)
			// while the two can be controlled independently when desired.
			if !cmd.IsSet("values-dir-watch") {
				c.ValuesDirWatch = c.FileWatch
			}

			// Resolve cache binary paths: any vinyl flag > explicit varnish
			// flags > auto-detect (see resolveBinaryPaths).
			varnishExplicit := cmd.IsSet("varnishd-path") || cmd.IsSet("varnishadm-path") || cmd.IsSet("varnishstat-path") || cmd.IsSet("varnishncsa-path")
			resolveBinaryPaths(c, rawVinyldPath, rawVinyladmPath, rawVinylstatPath, rawVinylncsaPath, varnishExplicit, exec.LookPath)

			// Extra varnishd args (after --).
			c.ExtraVarnishd = cmd.Args().Slice()

			return nil
		},
	}

	err := cmd.Run(context.Background(), args)
	if err != nil {
		return nil, fmt.Errorf("running CLI command: %w", err)
	}
	if actionErr != nil {
		return nil, actionErr
	}
	if !parsed {
		return nil, ErrHelp
	}

	return c, nil
}

// resolveBinaryPaths determines the final cache binary paths to use.
// varnishExplicit indicates that at least one --varnish*-path flag was
// explicitly provided by the user (not just the default).
// lookPathFn probes whether a binary name exists on PATH.
//
// Priority:
//  1. Any explicit vinyl flag (--vinyld-path, etc.) - switches every binary to
//     Vinyl: set vinyl flags are used as given, unset ones default to the vinyl
//     binary names, and all --varnish*-path flags are ignored.
//  2. Explicit varnish flag (--varnishd-path, etc.) - honoured; skips auto-detect.
//  3. Auto-detect: if lookPathFn("vinyld") succeeds, use vinyl defaults; otherwise
//     keep the varnish defaults.
func resolveBinaryPaths(c *Config, vinyldPath, vinyladmPath, vinylstatPath, vinylncsaPath string, varnishExplicit bool, lookPathFn func(string) (string, error)) {
	vinylSet := vinyldPath != "" || vinyladmPath != "" || vinylstatPath != "" || vinylncsaPath != ""

	if vinylSet {
		// Use explicit vinyl paths, defaulting to standard vinyl binary names for unset ones.
		c.VarnishdPath = cmp.Or(vinyldPath, binVinyld)
		c.VarnishadmPath = cmp.Or(vinyladmPath, binVinyladm)
		c.VarnishstatPath = cmp.Or(vinylstatPath, binVinylstat)
		c.VarnishncsaPath = cmp.Or(vinylncsaPath, binVinylncsa)

		return
	}

	if varnishExplicit {
		// User explicitly set --varnish*-path; honour their choice.
		return
	}

	// Auto-detect: prefer Vinyl Cache if vinyld is found on PATH.
	_, err := lookPathFn(binVinyld)
	if err == nil {
		c.VarnishdPath = binVinyld
		c.VarnishadmPath = binVinyladm
		c.VarnishstatPath = binVinylstat
		c.VarnishncsaPath = binVinylncsa
	}
	// Otherwise keep varnish defaults from Destination binding.
}

// parseBackendSelector parses a --backend-selector value of the form
// [namespace//]selector[:port] and returns a validated BackendSelectorSpec.
// Use "*//" as the namespace prefix for all-namespace discovery.
// The "//" separator is used instead of "/" because Kubernetes label keys
// may contain a single "/" for domain-prefixed keys (e.g. app.kubernetes.io/name).
func parseBackendSelector(raw, defaultNS string) (BackendSelectorSpec, error) {
	if raw == "" {
		return BackendSelectorSpec{}, errEmptySelector
	}

	spec := BackendSelectorSpec{}
	rest := raw

	// Check for namespace prefix (separated by "//").
	if strings.HasPrefix(rest, "*//") {
		spec.AllNamespaces = true
		rest = rest[3:]
	} else if idx := strings.Index(rest, "//"); idx >= 0 {
		ns := rest[:idx]
		if ns == "" {
			return BackendSelectorSpec{}, fmt.Errorf("empty namespace prefix: %w", errEmptyField)
		}
		if !isValidDNSLabel(ns) {
			return BackendSelectorSpec{}, fmt.Errorf("namespace %q: %w", ns, errInvalidDNSLabel)
		}
		spec.Namespace = ns
		rest = rest[idx+2:]
	} else {
		spec.Namespace = defaultNS
	}

	// Parse optional port suffix: scan from right for last ':' and treat
	// the suffix as a port (numeric or named). Colons are always invalid
	// in Kubernetes label selectors, so any :suffix is unambiguously a port.
	if idx := strings.LastIndex(rest, ":"); idx >= 0 {
		portStr := rest[idx+1:]
		if portStr == "" {
			return BackendSelectorSpec{}, fmt.Errorf("empty port suffix: %w", errEmptyField)
		}
		portErr := validatePortOverride(portStr)
		if portErr != nil {
			return BackendSelectorSpec{}, fmt.Errorf("%s: %w", portStr, portErr)
		}
		spec.Port = portStr
		rest = rest[:idx]
	}

	if rest == "" {
		return BackendSelectorSpec{}, fmt.Errorf("empty selector expression: %w", errEmptySelector)
	}

	// Validate selector string.
	_, err := labels.Parse(rest)
	if err != nil {
		return BackendSelectorSpec{}, fmt.Errorf("invalid label selector: %w", err)
	}

	spec.Selector = rest

	return spec, nil
}
