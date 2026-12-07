package watcher

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// syncBuffer is a goroutine-safe wrapper around [bytes.Buffer] for use
// with per-instance loggers in tests where multiple goroutines may
// write concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck // test helper wraps bytes.Buffer
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// waitForWatch lets the fake clientset's informer finish establishing its
// watch after the initial cache sync.  The Kubernetes reflector has a small
// window between HasSynced (list done) and Watch (watch started) in which
// the fake clientset drops events that have no registered watcher.  In
// production this is not an issue because the real API server buffers
// events, but the fake clientset delivers only to currently registered
// watchers.  A brief pause after reading the initial state gives the
// informer goroutine time to call Watch and register with the tracker.
// A late watch still sees objects created or updated in the meantime (the
// tracker replays them), but never a deletion: tests that delete an object
// the watcher has listed wait with watchStarted and awaitWatch instead.
func waitForWatch() {
	time.Sleep(100 * time.Millisecond)
}

// watchStarted returns a channel that is closed once cs has registered a
// watch on resource with its object tracker. Call it before the watcher runs.
//
// An informer reports synced after its List and only then starts its Watch,
// and the fake tracker sends an event only to the watches registered at that
// moment. When the watch starts, the tracker replays the objects created or
// updated since the List - but a deleted object is gone, so a deletion in that
// gap is never delivered and the test waits for an update that cannot come.
func watchStarted(cs *fake.Clientset, resource string) <-chan struct{} {
	started := make(chan struct{})
	var once sync.Once
	cs.PrependWatchReactor(resource, func(action k8stesting.Action) (bool, watch.Interface, error) {
		// What the clientset's default watch reactor does, then report it.
		var opts metav1.ListOptions
		if wa, ok := action.(k8stesting.WatchActionImpl); ok {
			opts = wa.ListOptions
		}
		w, err := cs.Tracker().Watch(action.GetResource(), action.GetNamespace(), opts)
		if err != nil {
			return false, nil, err //nolint:wrapcheck // passed through like the default reactor
		}
		once.Do(func() { close(started) })

		return true, w, nil
	})

	return started
}

// awaitWatch waits until the watch reported by started (see watchStarted) is
// registered, so an object deleted next reaches the watcher.
func awaitWatch(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("timeout waiting for the informer to start its watch")
	}
}

// readBackendChanges reads from the BackendWatcher's Changes channel with a
// timeout and returns the snapshot's endpoints.
func readBackendChanges(t *testing.T, bw *BackendWatcher) []Endpoint {
	t.Helper()

	return readBackendState(t, bw).Endpoints
}

// readBackendState reads a full endpoint+metadata snapshot from the
// BackendWatcher's Changes channel with a timeout.
func readBackendState(t *testing.T, bw *BackendWatcher) BackendState {
	t.Helper()
	select {
	case st := <-bw.Changes():
		return st
	case <-time.After(60 * time.Second):
		t.Fatal("timeout waiting for backend endpoint change")

		return BackendState{}
	}
}

// assertNoBackendChanges verifies no message arrives within the timeout.
func assertNoBackendChanges(t *testing.T, bw *BackendWatcher, timeout time.Duration) {
	t.Helper()
	select {
	case eps := <-bw.Changes():
		t.Fatalf("unexpected backend change received: %v", eps)
	case <-time.After(timeout):
		// OK - no change
	}
}

// TestBackendWatcher_ForwardingDropsStaleChildSend verifies the guard that
// prevents a superseded child EndpointSlice watcher from overwriting fresh
// endpoints. When a Service transitions away from a backing EndpointSlice (e.g.
// to ExternalName), the cancelled child's forwarding goroutine can still hold one
// in-flight update; sendFromChild must drop it because the child is no longer the
// active one, while a send from the active child is still delivered.
func TestBackendWatcher_ForwardingDropsStaleChildSend(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "ns", "svc", "")
	active := New(clientset, "ns", "svc", "")
	superseded := New(clientset, "ns", "svc", "")

	bw.mu.Lock()
	bw.childWatcher = active
	bw.mu.Unlock()

	staleEps := []Endpoint{{Host: "10.9.9.9", Port: 80}}
	freshEps := []Endpoint{{Host: "10.0.0.1", Port: 80}}

	// A send from a superseded child must be dropped: nothing is delivered.
	bw.sendFromChild(superseded, staleEps)
	select {
	case got := <-bw.Changes():
		t.Fatalf("stale send from a superseded child was delivered: %+v", got)
	default:
	}

	// A send from the active child must be delivered.
	bw.sendFromChild(active, freshEps)
	select {
	case got := <-bw.Changes():
		if !EndpointsEqual(got.Endpoints, freshEps) {
			t.Fatalf("delivered endpoints = %+v, want %+v", got.Endpoints, freshEps)
		}
	default:
		t.Fatal("active child send was not delivered")
	}
}

func makeService(serviceType corev1.ServiceType, externalName string) *corev1.Service {
	svc := &corev1.Service{
		Name:      "svc",
		Namespace: "default",
		Spec: corev1.ServiceSpec{
			Type: serviceType,
		},
	}
	if externalName != "" {
		svc.Spec.ExternalName = externalName
	}

	return svc
}

// getService fetches the latest Service from the fake clientset (returns a deep
// copy, safe to mutate without affecting the informer's cache).
func getService(t *testing.T, ctx context.Context, clientset *fake.Clientset) *corev1.Service {
	t.Helper()
	svc, err := clientset.CoreV1().Services("default").Get(ctx, "svc", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting Service default/svc: %v", err)
	}

	return svc
}

func TestBackendWatcherExternalNameService(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Host != "api.example.com" {
		t.Errorf("IP = %q, want api.example.com", eps[0].Host)
	}
	if eps[0].Port != 8080 {
		t.Errorf("Port = %d, want 8080", eps[0].Port)
	}
	if eps[0].Name != "external" {
		t.Errorf("Name = %q, want external", eps[0].Name)
	}
}

func TestBackendWatcherExternalNameDefaultPort(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelWarn)

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Port != 80 {
		t.Errorf("Port = %d, want 80 (default)", eps[0].Port)
	}

	output := buf.String()
	if !strings.Contains(output, "no port specified for ExternalName service, defaulting to 80") {
		t.Errorf("expected default port warning, got:\n%s", output)
	}
}

func TestBackendWatcherExternalNameNamedPort(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelWarn)

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "http")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Named ports cannot be resolved for ExternalName services (no EndpointSlice),
	// so the watcher should emit empty endpoints.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints for named port on ExternalName, got %d: %v", len(eps), eps)
	}

	output := buf.String()
	if !strings.Contains(output, "cannot resolve port for ExternalName service") {
		t.Errorf("expected port resolution error, got:\n%s", output)
	}
	if !strings.Contains(output, "backend has no ready endpoints") {
		t.Errorf("expected 'backend has no ready endpoints' warning, got:\n%s", output)
	}
}

func TestBackendWatcherClusterIPService(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
		},
	)

	clientset := fake.NewClientset(svc, slice)
	bw := NewBackendWatcher(clientset, "default", "svc", "")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Host != "10.0.0.1" {
		t.Errorf("IP = %q, want 10.0.0.1", eps[0].Host)
	}
	if eps[0].Port != 8080 {
		t.Errorf("Port = %d, want 8080", eps[0].Port)
	}
	if eps[0].Name != "pod-a" {
		t.Errorf("Name = %q, want pod-a", eps[0].Name)
	}
}

func TestBackendWatcherServiceNotExists(t *testing.T) {
	t.Parallel()
	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints, got %d: %v", len(eps), eps)
	}
}

func TestBackendWatcherServiceAppearsLate(t *testing.T) {
	t.Parallel()
	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initially no Service → empty endpoints.
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints initially, got %d: %v", len(eps), eps)
	}

	// Service appears after startup.
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	_, err := clientset.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint after late Service creation, got %d", len(eps))
	}
	if eps[0].Host != "api.example.com" {
		t.Errorf("IP = %q, want api.example.com", eps[0].Host)
	}
	if eps[0].Port != 8080 {
		t.Errorf("Port = %d, want 8080", eps[0].Port)
	}
}

func TestBackendWatcherExternalNameToClusterIP(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: ExternalName endpoint.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "api.example.com" {
		t.Fatalf("expected ExternalName endpoint, got %v", eps)
	}

	// Transition to ClusterIP via Get-then-Update to avoid shared-pointer issues.
	current := getService(t, ctx, clientset)
	current.Spec.Type = corev1.ServiceTypeClusterIP
	current.Spec.ExternalName = ""
	current.Spec.ClusterIP = "10.96.0.1"
	_, err := clientset.CoreV1().Services("default").Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Create an EndpointSlice for the ClusterIP service.
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.5"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-x"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
		},
	)
	_, err = clientset.DiscoveryV1().EndpointSlices("default").Create(ctx, slice, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating EndpointSlice: %v", err)
	}

	// Should eventually get the ClusterIP endpoints.
	eps = readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "10.0.0.5" {
		t.Fatalf("expected ClusterIP endpoint 10.0.0.5, got %v", eps)
	}
}

func TestBackendWatcherClusterIPToExternalName(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	svc.Spec.ClusterIP = "10.96.0.1"
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
		},
	)

	clientset := fake.NewClientset(svc, slice)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: ClusterIP endpoint.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "10.0.0.1" {
		t.Fatalf("expected ClusterIP endpoint, got %v", eps)
	}

	// Transition to ExternalName via Get-then-Update.
	current := getService(t, ctx, clientset)
	current.Spec.Type = corev1.ServiceTypeExternalName
	current.Spec.ExternalName = "cdn.example.com"
	current.Spec.ClusterIP = ""
	_, err := clientset.CoreV1().Services("default").Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Host != "cdn.example.com" {
		t.Errorf("IP = %q, want cdn.example.com", eps[0].Host)
	}
	if eps[0].Name != "external" {
		t.Errorf("Name = %q, want external", eps[0].Name)
	}
}

func TestBackendWatcherServiceDeleted(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	watching := watchStarted(clientset, "services")
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: ExternalName endpoint.
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}

	// Delete the service.
	awaitWatch(t, watching)
	err := clientset.CoreV1().Services("default").Delete(ctx, "svc", metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("deleting Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints after delete, got %d: %v", len(eps), eps)
	}
}

func TestBackendWatcherDebugLogging(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelDebug)

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: one endpoint.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}

	// Update to a different hostname → triggers added + removed.
	buf.Reset()
	current := getService(t, ctx, clientset)
	current.Spec.ExternalName = "api-v2.example.com"
	_, err := clientset.CoreV1().Services("default").Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	readBackendChanges(t, bw)

	output := buf.String()
	if !strings.Contains(output, "backend endpoint added") {
		t.Errorf("expected 'backend endpoint added' log, got:\n%s", output)
	}
	if !strings.Contains(output, "api-v2.example.com:8080") {
		t.Errorf("expected new endpoint address in log, got:\n%s", output)
	}
	if !strings.Contains(output, "backend endpoint removed") {
		t.Errorf("expected 'backend endpoint removed' log, got:\n%s", output)
	}
	if !strings.Contains(output, "api.example.com:8080") {
		t.Errorf("expected old endpoint address in log, got:\n%s", output)
	}
}

func TestBackendWatcherExternalNameUpdated(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "api.example.com" {
		t.Fatalf("expected api.example.com, got %v", eps)
	}

	// Update hostname via Get-then-Update.
	current := getService(t, ctx, clientset)
	current.Spec.ExternalName = "api-v2.example.com"
	_, err := clientset.CoreV1().Services("default").Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Host != "api-v2.example.com" {
		t.Errorf("IP = %q, want api-v2.example.com", eps[0].Host)
	}
}

func TestBackendWatcherStopsOnContextCancel(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		done <- bw.Run(ctx)
	}()

	// Let Run start and deliver initial state.
	readBackendChanges(t, bw)

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return after context cancel")
	}
}

func TestBackendWatcherDeduplicatesUnchanged(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Consume initial state.
	waitForWatch()
	readBackendChanges(t, bw)

	// Update an unrelated field (finalizer) via Get-then-Update - endpoints stay the same.
	current := getService(t, ctx, clientset)
	current.Finalizers = []string{"unrelated/change"}
	_, err := clientset.CoreV1().Services("default").Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should NOT deliver a duplicate change.
	assertNoBackendChanges(t, bw, 500*time.Millisecond)
}

func TestBackendWatcherExternalNameDeletedAndRecreated(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	watching := watchStarted(clientset, "services")
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: ExternalName endpoint.
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "api.example.com" {
		t.Fatalf("expected api.example.com, got %v", eps)
	}

	// Delete the service.
	awaitWatch(t, watching)
	err := clientset.CoreV1().Services("default").Delete(ctx, "svc", metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("deleting Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints after delete, got %d: %v", len(eps), eps)
	}

	// Re-create with a different hostname.
	svc2 := makeService(corev1.ServiceTypeExternalName, "api-v2.example.com")
	_, err = clientset.CoreV1().Services("default").Create(ctx, svc2, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("re-creating Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint after re-create, got %d", len(eps))
	}
	if eps[0].Host != "api-v2.example.com" {
		t.Errorf("IP = %q, want api-v2.example.com", eps[0].Host)
	}
}

func TestBackendWatcherClusterIPAppearsLate(t *testing.T) {
	t.Parallel()
	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initially no Service → empty endpoints.
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints initially, got %d: %v", len(eps), eps)
	}

	// ClusterIP Service appears.
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	_, err := clientset.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating Service: %v", err)
	}

	// Create an EndpointSlice for the service.
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(9090))},
		},
	)
	_, err = clientset.DiscoveryV1().EndpointSlices("default").Create(ctx, slice, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating EndpointSlice: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Host != "10.0.0.1" {
		t.Errorf("IP = %q, want 10.0.0.1", eps[0].Host)
	}
	if eps[0].Port != 9090 {
		t.Errorf("Port = %d, want 9090", eps[0].Port)
	}
}

func TestBackendWatcherExternalNameEmptyHostname(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelWarn)

	svc := makeService(corev1.ServiceTypeExternalName, "")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Empty externalName should be treated as no endpoints.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints for empty externalName, got %d: %v", len(eps), eps)
	}

	output := buf.String()
	if !strings.Contains(output, "ExternalName service has empty externalName") {
		t.Errorf("expected empty externalName warning, got:\n%s", output)
	}
	if !strings.Contains(output, "backend has no ready endpoints") {
		t.Errorf("expected 'backend has no ready endpoints' warning, got:\n%s", output)
	}

	// Fix the hostname via Get-then-Update.
	current := getService(t, ctx, clientset)
	current.Spec.ExternalName = "api.example.com"
	_, err := clientset.CoreV1().Services("default").Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint after fix, got %d", len(eps))
	}
	if eps[0].Host != "api.example.com" {
		t.Errorf("IP = %q, want api.example.com", eps[0].Host)
	}
}

// captureLogs creates a per-test logger at the given level and returns the
// logger and its backing buffer. The returned syncBuffer is goroutine-safe.
func captureLogs(_ *testing.T, level slog.Level) (*syncBuffer, *slog.Logger) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level}))

	return buf, logger
}

func TestBackendWatcherWarnServiceNotFound(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelWarn)

	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// No Service exists → empty endpoints.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints, got %d", len(eps))
	}

	output := buf.String()
	if !strings.Contains(output, "backend Service not found") {
		t.Errorf("expected 'backend Service not found' warning, got:\n%s", output)
	}
	if !strings.Contains(output, "backend has no ready endpoints") {
		t.Errorf("expected 'backend has no ready endpoints' warning, got:\n%s", output)
	}
}

func TestBackendWatcherWarnEndpointsBecomeEmpty(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelWarn)

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)
	watching := watchStarted(clientset, "services")
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: 1 endpoint - no empty-endpoint warning expected.
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}

	output := buf.String()
	if strings.Contains(output, "backend has no ready endpoints") {
		t.Errorf("unexpected 'no ready endpoints' warning when endpoints exist:\n%s", output)
	}

	// Delete the Service → endpoints become empty.
	buf.Reset()
	awaitWatch(t, watching)
	err := clientset.CoreV1().Services("default").Delete(ctx, "svc", metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("deleting Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints after delete, got %d: %v", len(eps), eps)
	}

	output = buf.String()
	if !strings.Contains(output, "backend Service not found") {
		t.Errorf("expected 'backend Service not found' warning after delete, got:\n%s", output)
	}
	if !strings.Contains(output, "backend has no ready endpoints") {
		t.Errorf("expected 'backend has no ready endpoints' warning after delete, got:\n%s", output)
	}
}

func TestBackendWatcherWarnReappearsAndDisappears(t *testing.T) {
	t.Parallel()
	buf, logger := captureLogs(t, slog.LevelWarn)

	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.log = logger

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: no Service → warns.
	waitForWatch()
	readBackendChanges(t, bw)

	output := buf.String()
	if count := strings.Count(output, "backend Service not found"); count != 1 {
		t.Errorf("expected exactly 1 'backend Service not found' warning, got %d:\n%s", count, output)
	}

	// Service appears → endpoints arrive, no more "not found" warnings.
	buf.Reset()
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	_, err := clientset.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating Service: %v", err)
	}

	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}

	output = buf.String()
	if strings.Contains(output, "backend Service not found") {
		t.Errorf("unexpected 'Service not found' warning after Service appeared:\n%s", output)
	}

	// Service disappears again → should warn again (flag was reset).
	buf.Reset()
	err = clientset.CoreV1().Services("default").Delete(ctx, "svc", metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("deleting Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints, got %d", len(eps))
	}

	output = buf.String()
	if !strings.Contains(output, "backend Service not found") {
		t.Errorf("expected 'backend Service not found' warning after second disappearance, got:\n%s", output)
	}
	if !strings.Contains(output, "backend has no ready endpoints") {
		t.Errorf("expected 'backend has no ready endpoints' warning after second disappearance, got:\n%s", output)
	}
}

func TestBackendWatcher_Labels(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Labels = map[string]string{"version": "v1", "tier": "backend"}
	clientset := fake.NewClientset(svc)

	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Read initial endpoints.
	_ = readBackendChanges(t, bw)

	// Labels() should return the Service labels.
	labels := bw.Labels()
	if labels == nil {
		t.Fatal("expected non-nil labels")
	}
	if labels["version"] != "v1" {
		t.Errorf("expected version=v1, got %q", labels["version"])
	}
	if labels["tier"] != "backend" {
		t.Errorf("expected tier=backend, got %q", labels["tier"])
	}

	// Mutating the returned map should not affect internal state.
	labels["version"] = "mutated"
	labels2 := bw.Labels()
	if labels2["version"] != "v1" {
		t.Errorf("Labels() returned shared map; expected v1 after mutation, got %q", labels2["version"])
	}

	waitForWatch()

	// Update Service labels - should trigger a resend even though endpoints haven't changed.
	svc2 := getService(t, ctx, clientset)
	svc2.Labels = map[string]string{"version": "v2", "tier": "backend"}
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should receive a resend with the same endpoints.
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "api.example.com" {
		t.Errorf("unexpected endpoints after label change: %v", eps)
	}

	// Labels should now reflect the update.
	labels3 := bw.Labels()
	if labels3["version"] != "v2" {
		t.Errorf("expected version=v2 after update, got %q", labels3["version"])
	}
}

func TestBackendWatcher_LabelsNilToPopulated(t *testing.T) {
	t.Parallel()

	// Service starts with no labels.
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)

	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	// Labels() should return an empty map (service has no labels).
	if labels := bw.Labels(); len(labels) != 0 {
		t.Fatalf("expected empty labels initially, got %v", labels)
	}

	waitForWatch()

	// Add labels to the service.
	svc2 := getService(t, ctx, clientset)
	svc2.Labels = map[string]string{"tier": "backend"}
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should trigger a resend.
	_ = readBackendChanges(t, bw)

	labels := bw.Labels()
	if labels == nil {
		t.Fatal("expected non-nil labels after adding labels")
	}
	if labels["tier"] != "backend" {
		t.Errorf("expected tier=backend, got %q", labels["tier"])
	}
}

func TestBackendWatcher_LabelsPopulatedToNil(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Labels = map[string]string{"version": "v1"}
	clientset := fake.NewClientset(svc)

	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	if labels := bw.Labels(); labels["version"] != "v1" {
		t.Fatalf("expected version=v1, got %v", labels)
	}

	waitForWatch()

	// Remove all labels from the service.
	svc2 := getService(t, ctx, clientset)
	svc2.Labels = nil
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should trigger a resend.
	_ = readBackendChanges(t, bw)

	labels := bw.Labels()
	if len(labels) != 0 {
		t.Errorf("expected empty labels after removing all, got %v", labels)
	}
}

func TestBackendWatcher_LabelsOnLateAppearingService(t *testing.T) {
	t.Parallel()

	// No service at startup.
	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initially no Service → empty endpoints, nil labels.
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints initially, got %d", len(eps))
	}
	if labels := bw.Labels(); len(labels) != 0 {
		t.Fatalf("expected empty labels for missing service, got %v", labels)
	}

	waitForWatch()

	// Service appears with labels.
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Labels = map[string]string{"env": "prod", "tier": "api"}
	_, err := clientset.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating Service: %v", err)
	}

	// Read until we get actual endpoints (may see a nil resend first).
	deadline := time.After(5 * time.Second)
	for {
		select {
		case st := <-bw.Changes():
			if len(st.Endpoints) == 1 && st.Endpoints[0].Host == "api.example.com" {
				goto gotEndpoints
			}
		case <-deadline:
			t.Fatal("timeout waiting for endpoints from late-appearing service")
		}
	}
gotEndpoints:

	labels := bw.Labels()
	if labels == nil {
		t.Fatal("expected non-nil labels from late-appearing service")
	}
	if labels["env"] != "prod" {
		t.Errorf("expected env=prod, got %q", labels["env"])
	}
	if labels["tier"] != "api" {
		t.Errorf("expected tier=api, got %q", labels["tier"])
	}
}

func TestBackendWatcher_Annotations(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{"example.com/version": "v1", "example.com/tier": "backend"}
	clientset := fake.NewClientset(svc)

	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Read initial endpoints.
	_ = readBackendChanges(t, bw)

	// Annotations() should return the Service annotations.
	annotations := bw.Annotations()
	if annotations == nil {
		t.Fatal("expected non-nil annotations")
	}
	if annotations["example.com/version"] != "v1" {
		t.Errorf("expected example.com/version=v1, got %q", annotations["example.com/version"])
	}
	if annotations["example.com/tier"] != "backend" {
		t.Errorf("expected example.com/tier=backend, got %q", annotations["example.com/tier"])
	}

	// Mutating the returned map should not affect internal state.
	annotations["example.com/version"] = "mutated"
	annotations2 := bw.Annotations()
	if annotations2["example.com/version"] != "v1" {
		t.Errorf("Annotations() returned shared map; expected v1 after mutation, got %q", annotations2["example.com/version"])
	}

	waitForWatch()

	// Update Service annotations - should trigger a resend even though endpoints haven't changed.
	svc2 := getService(t, ctx, clientset)
	svc2.Annotations = map[string]string{"example.com/version": "v2", "example.com/tier": "backend"}
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should receive a resend with the same endpoints.
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "api.example.com" {
		t.Errorf("unexpected endpoints after annotation change: %v", eps)
	}

	// Annotations should now reflect the update.
	annotations3 := bw.Annotations()
	if annotations3["example.com/version"] != "v2" {
		t.Errorf("expected example.com/version=v2 after update, got %q", annotations3["example.com/version"])
	}
}

func TestBackendWatcher_AnnotationsNilToPopulated(t *testing.T) {
	t.Parallel()

	// Service starts with no annotations.
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	clientset := fake.NewClientset(svc)

	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	// Annotations() should return an empty map (service has no annotations).
	if annotations := bw.Annotations(); len(annotations) != 0 {
		t.Fatalf("expected empty annotations initially, got %v", annotations)
	}

	waitForWatch()

	// Add annotations to the service.
	svc2 := getService(t, ctx, clientset)
	svc2.Annotations = map[string]string{"example.com/tier": "backend"}
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should trigger a resend.
	_ = readBackendChanges(t, bw)

	annotations := bw.Annotations()
	if annotations == nil {
		t.Fatal("expected non-nil annotations after adding annotations")
	}
	if annotations["example.com/tier"] != "backend" {
		t.Errorf("expected example.com/tier=backend, got %q", annotations["example.com/tier"])
	}
}

func TestBackendWatcher_AnnotationsPopulatedToNil(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{"example.com/version": "v1"}
	clientset := fake.NewClientset(svc)

	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	if annotations := bw.Annotations(); annotations["example.com/version"] != "v1" {
		t.Fatalf("expected example.com/version=v1, got %v", annotations)
	}

	waitForWatch()

	// Remove all annotations from the service.
	svc2 := getService(t, ctx, clientset)
	svc2.Annotations = nil
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should trigger a resend.
	_ = readBackendChanges(t, bw)

	annotations := bw.Annotations()
	if len(annotations) != 0 {
		t.Errorf("expected empty annotations after removing all, got %v", annotations)
	}
}

func TestBackendWatcher_AnnotationsOnLateAppearingService(t *testing.T) {
	t.Parallel()

	// No service at startup.
	clientset := fake.NewClientset()
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initially no Service → empty endpoints, nil annotations.
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints initially, got %d", len(eps))
	}
	if annotations := bw.Annotations(); len(annotations) != 0 {
		t.Fatalf("expected empty annotations for missing service, got %v", annotations)
	}

	waitForWatch()

	// Service appears with annotations.
	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{"example.com/env": "prod", "example.com/tier": "api"}
	_, err := clientset.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating Service: %v", err)
	}

	// Read until we get actual endpoints (may see a nil resend first).
	deadline := time.After(5 * time.Second)
	for {
		select {
		case st := <-bw.Changes():
			if len(st.Endpoints) == 1 && st.Endpoints[0].Host == "api.example.com" {
				goto gotEndpoints
			}
		case <-deadline:
			t.Fatal("timeout waiting for endpoints from late-appearing service")
		}
	}
gotEndpoints:

	annotations := bw.Annotations()
	if annotations == nil {
		t.Fatal("expected non-nil annotations from late-appearing service")
	}
	if annotations["example.com/env"] != "prod" {
		t.Errorf("expected example.com/env=prod, got %q", annotations["example.com/env"])
	}
	if annotations["example.com/tier"] != "api" {
		t.Errorf("expected example.com/tier=api, got %q", annotations["example.com/tier"])
	}
}

func TestBackendWatcherClusterIPNoEndpointSlice(t *testing.T) {
	t.Parallel()
	// ClusterIP Service exists at startup, but no EndpointSlice yet.
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	clientset := fake.NewClientset(svc)
	bw := NewBackendWatcher(clientset, "default", "svc", "")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: ClusterIP but no EndpointSlice → empty endpoints.
	waitForWatch()
	eps := readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints initially (no EndpointSlice), got %d: %v", len(eps), eps)
	}

	// Now create an EndpointSlice for the service.
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
		},
	)
	_, err := clientset.DiscoveryV1().EndpointSlices("default").Create(ctx, slice, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating EndpointSlice: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint after EndpointSlice appears, got %d", len(eps))
	}
	if eps[0].Host != "10.0.0.1" {
		t.Errorf("IP = %q, want 10.0.0.1", eps[0].Host)
	}
	if eps[0].Port != 8080 {
		t.Errorf("Port = %d, want 8080", eps[0].Port)
	}
}

func TestBackendWatcherNumericPortOverrideClusterIP(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
			{Name: new("metrics"), Port: new(int32(9090))},
		},
	)

	clientset := fake.NewClientset(svc, slice)
	// Numeric port override "3000" - should use 3000 regardless of slice ports.
	bw := NewBackendWatcher(clientset, "default", "svc", "3000")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Port != 3000 {
		t.Errorf("Port = %d, want 3000 (numeric port override)", eps[0].Port)
	}
}

func TestBackendWatcherNamedPortOverrideClusterIP(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
			{Name: new("metrics"), Port: new(int32(9090))},
		},
	)

	clientset := fake.NewClientset(svc, slice)
	// Named port override "metrics" - should resolve to 9090.
	bw := NewBackendWatcher(clientset, "default", "svc", "metrics")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	eps := readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].Port != 9090 {
		t.Errorf("Port = %d, want 9090 (named port 'metrics')", eps[0].Port)
	}
}

func TestBackendWatcherServiceDeletedRecreatedDifferentType(t *testing.T) {
	t.Parallel()
	// Start with a ClusterIP service + EndpointSlice.
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.0.0.1"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
				TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
			},
		},
		[]discoveryv1.EndpointPort{
			{Name: new("http"), Port: new(int32(8080))},
		},
	)

	clientset := fake.NewClientset(svc, slice)
	watching := watchStarted(clientset, "services")
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial: ClusterIP endpoint.
	eps := readBackendChanges(t, bw)
	if len(eps) != 1 || eps[0].Host != "10.0.0.1" {
		t.Fatalf("expected ClusterIP endpoint 10.0.0.1, got %v", eps)
	}

	// Delete the service.
	awaitWatch(t, watching)
	err := clientset.CoreV1().Services("default").Delete(ctx, "svc", metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("deleting Service: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 0 {
		t.Fatalf("expected 0 endpoints after delete, got %d: %v", len(eps), eps)
	}

	// Recreate as ExternalName.
	svc2 := makeService(corev1.ServiceTypeExternalName, "cdn.example.com")
	_, err = clientset.CoreV1().Services("default").Create(ctx, svc2, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("re-creating Service as ExternalName: %v", err)
	}

	eps = readBackendChanges(t, bw)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint after recreate as ExternalName, got %d", len(eps))
	}
	if eps[0].Host != "cdn.example.com" {
		t.Errorf("IP = %q, want cdn.example.com", eps[0].Host)
	}
	if eps[0].Port != 8080 {
		t.Errorf("Port = %d, want 8080", eps[0].Port)
	}
	if eps[0].Name != "external" {
		t.Errorf("Name = %q, want external", eps[0].Name)
	}
}

func TestBackendWatcher_ExcludeAnnotations(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"big":"json"}`,
		"example.com/version":                              "v1",
	}
	clientset := fake.NewClientset(svc)

	exclude := BuildAnnotationFilter(DefaultExcludeAnnotations)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.SetExcludeAnnotations(exclude)

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	annotations := bw.Annotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("expected kubectl.kubernetes.io/last-applied-configuration to be excluded")
	}
	if annotations["example.com/version"] != "v1" {
		t.Errorf("expected example.com/version=v1, got %q", annotations["example.com/version"])
	}
}

func TestBackendWatcher_ExcludeAnnotationsPrefix(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"big":"json"}`,
		"kubectl.kubernetes.io/other":                      "value",
		"example.com/version":                              "v1",
	}
	clientset := fake.NewClientset(svc)

	exclude := BuildAnnotationFilter([]string{"kubectl.kubernetes.io/*"})
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.SetExcludeAnnotations(exclude)

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	annotations := bw.Annotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("expected kubectl.kubernetes.io/last-applied-configuration to be excluded")
	}
	if _, ok := annotations["kubectl.kubernetes.io/other"]; ok {
		t.Error("expected kubectl.kubernetes.io/other to be excluded by prefix")
	}
	if annotations["example.com/version"] != "v1" {
		t.Errorf("expected example.com/version=v1, got %q", annotations["example.com/version"])
	}
}

// TestBackendWatcher_ExcludeAnnotationsDynamicUpdate verifies that annotation
// exclusion continues to work when Service annotations are updated after the
// initial sync.
func TestBackendWatcher_ExcludeAnnotationsDynamicUpdate(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"v":1}`,
		"example.com/version":                              "v1",
	}
	clientset := fake.NewClientset(svc)

	exclude := BuildAnnotationFilter(DefaultExcludeAnnotations)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.SetExcludeAnnotations(exclude)

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial sync.
	_ = readBackendChanges(t, bw)

	annotations := bw.Annotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("excluded annotation should not be present initially")
	}
	if annotations["example.com/version"] != "v1" {
		t.Fatalf("expected example.com/version=v1, got %q", annotations["example.com/version"])
	}

	waitForWatch()

	// Update: change the non-excluded annotation and the excluded one.
	svc2 := getService(t, ctx, clientset)
	svc2.Annotations["kubectl.kubernetes.io/last-applied-configuration"] = `{"v":2}`
	svc2.Annotations["example.com/version"] = "v2"
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// Should receive a resend because the non-excluded annotation changed.
	_ = readBackendChanges(t, bw)

	annotations = bw.Annotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("excluded annotation should not be present after update")
	}
	if annotations["example.com/version"] != "v2" {
		t.Errorf("expected example.com/version=v2 after update, got %q", annotations["example.com/version"])
	}
}

// TestBackendWatcher_ExcludedOnlyAnnotationChangeSkipsResend verifies that
// when the only annotation changes are to excluded keys, the watcher does
// NOT emit a resend because the filtered annotations map is unchanged.
func TestBackendWatcher_ExcludedOnlyAnnotationChangeSkipsResend(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"v":1}`,
		"example.com/version":                              "v1",
	}
	clientset := fake.NewClientset(svc)

	exclude := BuildAnnotationFilter(DefaultExcludeAnnotations)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.SetExcludeAnnotations(exclude)

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	// Initial sync.
	_ = readBackendChanges(t, bw)

	waitForWatch()

	// Update ONLY the excluded annotation - the filtered map is unchanged.
	svc2 := getService(t, ctx, clientset)
	svc2.Annotations["kubectl.kubernetes.io/last-applied-configuration"] = `{"v":2}`
	_, err := clientset.CoreV1().Services("default").Update(ctx, svc2, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("updating Service: %v", err)
	}

	// No resend should occur because the filtered annotations are identical.
	assertNoBackendChanges(t, bw, 500*time.Millisecond)

	// Confirm annotations are still the same.
	annotations := bw.Annotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("excluded annotation should not be present")
	}
	if annotations["example.com/version"] != "v1" {
		t.Errorf("expected example.com/version=v1, got %q", annotations["example.com/version"])
	}
}

// TestBackendWatcher_ExcludeAnnotationsCombinedDefaultAndUser tests the pattern
// used in main.go: [slices.Concat](DefaultExcludeAnnotations, userPatterns).
func TestBackendWatcher_ExcludeAnnotationsCombinedDefaultAndUser(t *testing.T) {
	t.Parallel()

	svc := makeService(corev1.ServiceTypeExternalName, "api.example.com")
	svc.Annotations = map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"big":"json"}`,
		"internal.example.com/debug":                       "true",
		"internal.example.com/trace-id":                    "abc",
		"example.com/version":                              "v1",
	}
	clientset := fake.NewClientset(svc)

	// Simulate main.go: combine default + user-specified patterns.
	combined := append(DefaultExcludeAnnotations, "internal.example.com/*") //nolint:gocritic // test intentionally appends to a different slice
	exclude := BuildAnnotationFilter(combined)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")
	bw.SetExcludeAnnotations(exclude)

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	_ = readBackendChanges(t, bw)

	annotations := bw.Annotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("default-excluded annotation should not be present")
	}
	if _, ok := annotations["internal.example.com/debug"]; ok {
		t.Error("user-excluded annotation (prefix) should not be present")
	}
	if _, ok := annotations["internal.example.com/trace-id"]; ok {
		t.Error("user-excluded annotation (prefix) should not be present")
	}
	if annotations["example.com/version"] != "v1" {
		t.Errorf("expected example.com/version=v1, got %q", annotations["example.com/version"])
	}
	if len(annotations) != 1 {
		t.Errorf("expected exactly 1 annotation remaining, got %d: %v", len(annotations), annotations)
	}
}

func TestBackendWatcherResendDoesNotDeliverStaleEndpoints(t *testing.T) {
	t.Parallel()

	// A metadata-triggered resend() racing an endpoint update via send()
	// must never leave the consumer with the older endpoint set: the
	// channel drain+send must be atomic with respect to send(). Stress the
	// interleaving; either a stale final value or a blocked resend (send
	// into a full channel outside the lock) indicates the race.
	bw := NewBackendWatcher(fake.NewClientset(), "default", "web", "")
	bw.send([]Endpoint{{Host: "10.0.0.1", Port: 1}})

	for i := range 100000 {
		// Drain any buffered value from the previous iteration.
		select {
		case <-bw.ch:
		default:
		}

		newEps := []Endpoint{{Host: "10.0.0.1", Port: int32(i%30000 + 2)}}

		var wg sync.WaitGroup
		wg.Go(func() { bw.resend() })
		wg.Go(func() { bw.send(newEps) })

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("send/resend deadlocked: resend's drain+send is not atomic with send()")
		}

		bw.mu.Lock()
		want := bw.previous
		bw.mu.Unlock()

		select {
		case got := <-bw.ch:
			if !EndpointsEqual(got.Endpoints, want) {
				t.Fatalf("iteration %d: channel delivered stale endpoints %v, want %v", i, got.Endpoints, want)
			}
		default:
			t.Fatalf("iteration %d: no value buffered in channel", i)
		}
	}
}

// TestBackendWatcher_TransitionChurnRace rapidly flips a Service between
// ExternalName and ClusterIP while a consumer drains updates. This stresses the
// child EndpointSlice-watcher lifecycle (start/stop on every transition), the
// forwarding-goroutine cancellation, and the sendFromChild staleness guard.
// Under -race it asserts the transition machinery has no data races, panics, or
// goroutine deadlocks, and that the watcher converges to the final state.
func TestBackendWatcher_TransitionChurnRace(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	slice := makeEndpointSlice("svc-abc",
		discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{{
			Addresses:  []string{"10.0.0.1"},
			Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
			TargetRef:  &corev1.ObjectReference{Name: "pod-a"},
		}},
		[]discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(8080))}},
	)
	clientset := fake.NewClientset(svc, slice)
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = bw.Run(ctx) }()

	// Consumer: continuously drain, recording the latest endpoints.
	var (
		mu   sync.Mutex
		last []Endpoint
	)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for {
			select {
			case <-ctx.Done():
				return
			case st, ok := <-bw.Changes():
				if !ok {
					return
				}
				mu.Lock()
				last = st.Endpoints
				mu.Unlock()
			}
		}
	}()

	// Churn: rapidly flip ExternalName <-> ClusterIP.
	for i := range 30 {
		cur := getService(t, ctx, clientset)
		if i%2 == 0 {
			cur.Spec.Type = corev1.ServiceTypeExternalName
			cur.Spec.ExternalName = "api.example.com"
		} else {
			cur.Spec.Type = corev1.ServiceTypeClusterIP
			cur.Spec.ExternalName = ""
		}
		_, err := clientset.CoreV1().Services("default").Update(ctx, cur, metav1.UpdateOptions{})
		if err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}

	// Final state: ExternalName with a distinct host; wait for convergence.
	cur := getService(t, ctx, clientset)
	cur.Spec.Type = corev1.ServiceTypeExternalName
	cur.Spec.ExternalName = "final.example.com"
	_, err := clientset.CoreV1().Services("default").Update(ctx, cur, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("final update: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		mu.Lock()
		l := last
		mu.Unlock()
		if len(l) == 1 && l[0].Host == "final.example.com" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watcher did not converge to final ExternalName endpoint; last = %v", l)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	<-drained
}

// TestBackendWatcherMetadataSnapshot checks Metadata's basic contract: empty
// non-nil maps when unset, the observed values once set, and that the returned
// maps are clones the caller cannot use to mutate watcher state.
func TestBackendWatcherMetadataSnapshot(t *testing.T) {
	t.Parallel()
	bw := NewBackendWatcher(fake.NewSimpleClientset(), "ns", "svc", "")

	labels, annotations := bw.Metadata()
	if labels == nil || annotations == nil {
		t.Fatalf("Metadata returned nil maps: labels=%v annotations=%v", labels, annotations)
	}
	if len(labels) != 0 || len(annotations) != 0 {
		t.Fatalf("Metadata on unset watcher = (%v, %v), want empty", labels, annotations)
	}

	bw.mu.Lock()
	bw.labels = map[string]string{"app": "web"}
	bw.annotations = map[string]string{"team": "core"}
	bw.mu.Unlock()

	labels, annotations = bw.Metadata()
	if labels["app"] != "web" || annotations["team"] != "core" {
		t.Fatalf("Metadata = (%v, %v)", labels, annotations)
	}

	// Mutating the returned maps must not affect the watcher's stored copies.
	labels["app"] = "mutated"
	annotations["team"] = "mutated"
	labels2, annotations2 := bw.Metadata()
	if labels2["app"] != "web" || annotations2["team"] != "core" {
		t.Fatalf("Metadata returned an aliased map: (%v, %v)", labels2, annotations2)
	}
}

// TestBackendWatcherMetadataNoTornRead is the regression guard for F3: Metadata
// must read labels and annotations under a single lock so the two never come
// from different update generations. The writer always sets both fields to the
// same generation under one lock (mirroring syncService), so a consistent
// reader must never see mismatched generations. Reading via separate
// Labels()/Annotations() calls would tear here; run under -race.
func TestBackendWatcherMetadataNoTornRead(t *testing.T) {
	t.Parallel()
	bw := NewBackendWatcher(fake.NewSimpleClientset(), "ns", "svc", "")

	gens := []string{"a", "b"}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			v := gens[i%2]
			bw.mu.Lock()
			bw.labels = map[string]string{"gen": v}
			bw.annotations = map[string]string{"gen": v}
			bw.mu.Unlock()
			i++
		}
	}()

	for range 200000 {
		labels, annotations := bw.Metadata()
		if labels["gen"] != annotations["gen"] {
			close(stop)
			<-done
			t.Fatalf("torn metadata read: labels gen=%q, annotations gen=%q",
				labels["gen"], annotations["gen"])
		}
	}
	close(stop)
	<-done
}

// TestBackendWatcherChangesSnapshotNoTornRead is the regression guard for the
// metadata/endpoint snapshot fix: the value delivered on Changes() must pair the
// endpoints with the labels and annotations from the *same* observation. The
// writer advances a generation, stamping it into both the endpoint host and the
// metadata under one lock (mirroring how syncService/sendLocked builds a
// snapshot), so a consistent reader must never see an endpoint generation that
// disagrees with its metadata generation.
//
// Before the fix, consumers read endpoints from the channel and then fetched
// metadata with a separate bw.Metadata() call; a writer landing between the two
// could pair endpoints from generation N with metadata from N+1. Bundling the
// three into one BackendState built under bw.mu closes that window. Reading
// endpoints + metadata in two steps would tear here; run under -race.
func TestBackendWatcherChangesSnapshotNoTornRead(t *testing.T) {
	t.Parallel()
	bw := NewBackendWatcher(fake.NewSimpleClientset(), "ns", "svc", "")

	// Two alternating generations: "a"/"b" keep consecutive endpoint sets
	// unequal so sendLocked's dedup never suppresses a send.
	gens := []string{"a", "b"}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			v := gens[i%2]
			bw.mu.Lock()
			bw.labels = map[string]string{"gen": v}
			bw.annotations = map[string]string{"gen": v}
			// Host carries the same generation as the metadata; sendLocked
			// bundles them into one BackendState under this lock.
			bw.sendLocked([]Endpoint{{Host: v, Port: 80}})
			bw.mu.Unlock()
			i++
		}
	}()

	for range 200000 {
		st := <-bw.Changes()
		if len(st.Endpoints) == 0 {
			continue
		}
		epGen := st.Endpoints[0].Host
		if st.Labels["gen"] != epGen || st.Annotations["gen"] != epGen {
			close(stop)
			<-done
			t.Fatalf("torn snapshot: endpoints gen=%q, labels gen=%q, annotations gen=%q",
				epGen, st.Labels["gen"], st.Annotations["gen"])
		}
	}
	close(stop)
	<-done
}

// TestBackendWatcherServiceDeletionClearsMetadata verifies that deleting a
// Service whose endpoints were already empty still delivers the cleared
// labels/annotations: sendLocked dedups on endpoint equality alone, so
// without a forced resend the metadata reset would be silently dropped and
// consumers would keep rendering the deleted Service's stale labels.
func TestBackendWatcherServiceDeletionClearsMetadata(t *testing.T) {
	t.Parallel()
	svc := makeService(corev1.ServiceTypeClusterIP, "")
	svc.Labels = map[string]string{"team": "x"}

	// No EndpointSlice: the Service exists with zero ready endpoints.
	clientset := fake.NewClientset(svc)
	watching := watchStarted(clientset, "services")
	bw := NewBackendWatcher(clientset, "default", "svc", "8080")

	ctx := t.Context()
	go func() { _ = bw.Run(ctx) }()

	st := readBackendState(t, bw)
	if len(st.Endpoints) != 0 {
		t.Fatalf("expected 0 endpoints, got %v", st.Endpoints)
	}
	if st.Labels["team"] != "x" {
		t.Fatalf("initial Labels = %v, want team=x", st.Labels)
	}

	awaitWatch(t, watching)
	err := clientset.CoreV1().Services("default").Delete(ctx, "svc", metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("deleting Service: %v", err)
	}

	// Endpoints stay empty, so only the metadata distinguishes this update -
	// it must still be delivered.
	st = readBackendState(t, bw)
	if len(st.Labels) != 0 {
		t.Fatalf("Labels after Service deletion = %v, want empty (stale metadata delivered to consumers)", st.Labels)
	}
	if len(st.Endpoints) != 0 {
		t.Fatalf("expected 0 endpoints after deletion, got %v", st.Endpoints)
	}
}
