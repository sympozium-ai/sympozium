package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	api "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/cellnauthority"
	cap "github.com/sympozium-ai/sympozium/internal/cellncapability"
	"github.com/sympozium-ai/sympozium/internal/cellnscoped"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type uidAssigningClient struct{ client.Client }

func (c uidAssigningClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetUID() == "" {
		obj.SetUID(types.UID("uid-" + obj.GetName()))
	}
	return c.Client.Create(ctx, obj, opts...)
}

func drainEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case ev := <-rec.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func newCellnRefusalTestObjects(lifecycle string, withPolicy bool) []client.Object {
	hash := func(ch string) api.CellnImmutableRef {
		return api.CellnImmutableRef{Hash: "blake3:" + strings.Repeat(ch, 64)}
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "tenant",
			UID:    "tenant-ns-uid",
			Labels: map[string]string{"sympozium.ai/celln-tenant": "enabled"},
		},
	}
	cpNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "sympozium-system", UID: "cp-ns-uid"},
	}
	agent := &api.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "agent", UID: "agent-uid", Generation: 1},
		Spec:       api.AgentSpec{RuntimeRef: "runtime"},
	}
	wrapperLimits := &api.AgentRuntimeCellnLimits{TimeoutMillis: 90000, MemoryBytes: 96 << 20, TaskBytes: 1024, OutputBytes: 32768, Workspace: "none"}
	runtimeWrapper := &api.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "runtime", UID: "runtime-uid", Generation: 1},
		Spec:       api.AgentRuntimeSpec{CellnProfileRef: &api.CellnRuntimeProfileRef{Name: "json-agent-v1", Revision: "v1"}, CellnLimits: wrapperLimits},
	}
	profile := &api.CellnRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "json-agent-v1", UID: "profile-uid", Generation: 1},
		Spec: api.CellnRuntimeProfileSpec{
			Revision: "v1", ContractVersion: "celln.json-tools/v1",
			Executable: hash("1"), Closure: hash("2"), Mote: hash("3"),
			PublisherKey: strings.Repeat("a", 64), EntryPoint: "/bin/agent", Platform: "linux/amd64", Lane: "agent",
			Lifecycles: []string{"disposable-one-shot", "enduring"},
			Limits:     api.AgentRuntimeCellnLimits{TimeoutMillis: 120000, MemoryBytes: 128 << 20, TaskBytes: 2048, OutputBytes: 65536, Workspace: "none"},
			JSON:       &api.CellnHarnessJSONLimits{MaxTurns: 6, MaxCalls: 16},
		},
	}
	tool := &api.ClusterCellnTool{
		ObjectMeta: metav1.ObjectMeta{Name: "workspace-write-v1", UID: "tool-uid", Generation: 1},
		Spec: api.CellnToolSpec{
			Revision: "v1", Description: "write", SupportOwner: "platform",
			PublisherKey: strings.Repeat("b", 64), Executable: hash("4"), Closure: hash("5"),
			EntryPoint: "/bin/write", InvocationABI: "celln.json-stdio/v1",
			ArgumentsSchema: hash("6"), ResultSchema: hash("7"), Platform: "linux/amd64", Lane: "tool",
			Limits: api.CellnToolLimits{TimeoutMillis: 30000, MemoryBytes: 64 << 20, ArgumentBytes: 2048, OutputBytes: 4096, Workspace: "none", Effects: "none"},
		},
	}
	run := &api.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "run", UID: "run-uid", Generation: 1,
			Finalizers: []string{agentRunFinalizer},
		},
		Spec: api.AgentRunSpec{
			AgentRef: "agent", AgentID: "agent", SessionKey: "session",
			Task: api.NewStringTask("bounded task"), Backend: "celln",
			ExecutionLifecycle: lifecycle,
			CellnSelection:     &api.CellnCatalogueSelection{ClusterToolRefs: []api.ClusterCellnToolRef{{Name: tool.Name, Revision: "v1"}}},
			Cleanup:            "delete",
		},
		Status: api.AgentRunStatus{CellnOnly: true},
	}
	objs := []client.Object{ns, cpNS, agent, runtimeWrapper, profile, tool, run}
	if lifecycle == "enduring" {
		run.Spec.Enduring = &api.EnduringRunSpec{LeaseSeconds: 60, MaxTurns: 2, MaxModelRequests: 4, MaxOutputTokens: 1024}
		run.Spec.Model = api.ModelSpec{ConnectionRef: "model", Model: "test-model"}
		connection := &api.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "model", UID: "model-uid", Generation: 1},
			Spec: api.ModelConnectionSpec{
				Provider: "openai",
				Protocol: "openai-chat",
				Endpoint: "https://model.example/v1/chat/completions",
				Models:   []string{"test-model"},
			},
		}
		objs = append(objs, connection)
	}
	if withPolicy {
		runtimeLimits := &api.AgentRuntimeCellnLimits{TimeoutMillis: 80000, MemoryBytes: 80 << 20, TaskBytes: 768, OutputBytes: 24576, Workspace: "none"}
		toolLimits := tool.Spec.Limits.DeepCopy()
		toolLimits.TimeoutMillis = 20000
		policy := &api.CellnExecutionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "allow-tenant", UID: "policy-uid", Generation: 1},
			Spec: api.CellnExecutionPolicySpec{
				NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"sympozium.ai/celln-tenant": "enabled"}},
				RuntimeProfiles:   []api.CellnExecutionPolicyRuntime{{Ref: api.CellnRuntimeProfileRef{Name: profile.Name, Revision: "v1"}, Limits: runtimeLimits}},
				Tools:             []api.CellnExecutionPolicyTool{{Ref: api.ClusterCellnToolRef{Name: tool.Name, Revision: "v1"}, Limits: toolLimits}},
				Lifecycles:        []string{"direct-one-shot", "harness-one-shot", "enduring"},
				Ceilings:          api.CellnExecutionPolicyCeilings{MaxTurns: 4, MaxModelRequests: 8, MaxOutputTokens: 4096, MaxParentLeaseSeconds: 300, MaxTurnSeconds: 60},
			},
		}
		objs = append(objs, policy)
	}
	return objs
}

func TestCellnAgentRunPreAdmissionRefusalEmitsSingleEvent(t *testing.T) {
	objs := newCellnRefusalTestObjects("one-shot", false)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}, &api.AgentRunTurn{}).
		WithObjects(objs...).
		Build()}

	rec := record.NewFakeRecorder(16)
	dispatcher := &cellnscoped.Dispatcher{
		ClusterID: "test-cluster",
		Receiver:  &cellnscoped.NativeClient{},
		Issuer:    &cap.Issuer{},
		Store: cellnauthority.PreparedStore{
			Writer: cl, Reader: cl, Namespace: "sympozium-system",
			Resolver: cellnauthority.PlatformResolver{Reader: cl},
		},
	}
	r := &AgentRunReconciler{
		Client:           cl,
		APIReader:        cl,
		Scheme:           scheme,
		Log:              logr.Discard(),
		ScopedDispatcher: dispatcher,
		Recorder:         rec,
	}

	key := types.NamespacedName{Namespace: "tenant", Name: "run"}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}

	var got api.AgentRun
	if err := cl.Get(context.Background(), key, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != api.AgentRunPhaseFailed || !strings.Contains(got.Status.Error, cellnauthority.ReasonPolicyWithdrawn) {
		t.Fatalf("expected failed run with %s, got phase=%q err=%q", cellnauthority.ReasonPolicyWithdrawn, got.Status.Phase, got.Status.Error)
	}

	events := drainEvents(rec)
	if len(events) != 1 {
		t.Fatalf("expected 1 refusal event, got %d: %v", len(events), events)
	}
	if !strings.HasPrefix(events[0], "Warning "+cellnauthority.ReasonPolicyWithdrawn+" ") {
		t.Fatalf("unexpected event format: %q", events[0])
	}

	// Re-reconciling must not emit duplicate events.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("expected no duplicate events on re-reconcile, got %v", extra)
	}
}

func TestCellnAgentRunRevalidateAuthorityRefusalEmitsEvent(t *testing.T) {
	objs := newCellnRefusalTestObjects("one-shot", true)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}, &api.AgentRunTurn{}).
		WithObjects(objs...).
		Build()}

	dispatcher := &cellnscoped.Dispatcher{
		ClusterID: "test-cluster",
		Receiver:  &cellnscoped.NativeClient{},
		Issuer:    &cap.Issuer{},
		Store: cellnauthority.PreparedStore{
			Writer: cl, Reader: cl, Namespace: "sympozium-system",
			Resolver: cellnauthority.PlatformResolver{Reader: cl},
		},
	}

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "tenant", Name: "run"}
	prepared, err := dispatcher.Prepare(ctx, key)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	final, err := dispatcher.EnsureFinal(ctx, prepared)
	if err != nil {
		t.Fatalf("ensure final: %v", err)
	}

	var run api.AgentRun
	if err := cl.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}
	run.Status.CellnScoped = &api.CellnScopedStatus{
		PreparationName: prepared.Name,
		PreparationUID:  string(prepared.UID),
		DecisionName:    final.Name,
		DecisionUID:     string(final.UID),
		ReceiverID:      "receiver-1",
		Owner:           "node-1",
	}
	if err := cl.Status().Update(ctx, &run); err != nil {
		t.Fatal(err)
	}

	// Withdraw the execution policy before start so RevalidateAuthority refuses.
	if err := cl.Delete(ctx, &api.CellnExecutionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow-tenant"}}); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(16)
	r := &AgentRunReconciler{
		Client:           cl,
		APIReader:        cl,
		Scheme:           scheme,
		Log:              logr.Discard(),
		ScopedDispatcher: dispatcher,
		Recorder:         rec,
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}

	var got api.AgentRun
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != api.AgentRunPhaseFailed || !strings.Contains(got.Status.Error, cellnauthority.ReasonPolicyWithdrawn) {
		t.Fatalf("expected failed run with %s, got phase=%q err=%q", cellnauthority.ReasonPolicyWithdrawn, got.Status.Phase, got.Status.Error)
	}

	events := drainEvents(rec)
	if len(events) != 1 || !strings.HasPrefix(events[0], "Warning "+cellnauthority.ReasonPolicyWithdrawn+" ") {
		t.Fatalf("expected 1 %s warning event, got %v", cellnauthority.ReasonPolicyWithdrawn, events)
	}
}

func TestCellnAgentRunUnsupportedEmitsOnceAcrossReconcilesAndRestart(t *testing.T) {
	objs := newCellnRefusalTestObjects("one-shot", false)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}).
		WithObjects(objs...).
		Build()}

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "tenant", Name: "run"}
	var run api.AgentRun
	if err := cl.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(16)
	r := &AgentRunReconciler{Client: cl, APIReader: cl, Scheme: scheme, Log: logr.Discard(), Recorder: rec}
	unsupported := &cellnscoped.HTTPError{Status: 400, Reason: "AUTH_PROTOCOL_UNSUPPORTED"}

	if _, err := r.scopedUncertain(ctx, &run, "PreparationUnconfirmed", unsupported); err != nil {
		t.Fatal(err)
	}
	events := drainEvents(rec)
	if len(events) != 1 || !strings.HasPrefix(events[0], "Warning AUTH_PROTOCOL_UNSUPPORTED ") {
		t.Fatalf("expected 1 AUTH_PROTOCOL_UNSUPPORTED event, got %v", events)
	}

	// Second reconcile on the same reconciler emits nothing.
	if err := cl.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}
	if _, err := r.scopedUncertain(ctx, &run, "PreparationUnconfirmed", unsupported); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("expected no duplicate event on requeue, got %v", extra)
	}

	// Fresh reconciler (controller restart) sees persisted condition and does not duplicate.
	restarted := &AgentRunReconciler{Client: cl, APIReader: cl, Scheme: scheme, Log: logr.Discard(), Recorder: rec}
	if _, err := restarted.scopedUncertain(ctx, &run, "PreparationUnconfirmed", unsupported); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("expected no duplicate event after restart, got %v", extra)
	}
}

func TestCellnAgentRunTurnRefusalEmitsPerDistinctReason(t *testing.T) {
	objs := newCellnRefusalTestObjects("enduring", true)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}, &api.AgentRunTurn{}).
		WithObjects(objs...).
		Build()}

	dispatcher := &cellnscoped.Dispatcher{
		ClusterID: "test-cluster",
		Receiver:  &cellnscoped.NativeClient{},
		Issuer:    &cap.Issuer{},
		Store: cellnauthority.PreparedStore{
			Writer: cl, Reader: cl, Namespace: "sympozium-system",
			Resolver: cellnauthority.PlatformResolver{Reader: cl},
		},
	}

	ctx := context.Background()
	runKey := types.NamespacedName{Namespace: "tenant", Name: "run"}
	prepared, err := dispatcher.Prepare(ctx, runKey)
	if err != nil {
		t.Fatalf("prepare parent: %v", err)
	}
	final, err := dispatcher.EnsureFinal(ctx, prepared)
	if err != nil {
		t.Fatalf("ensure final parent: %v", err)
	}

	var parent api.AgentRun
	if err := cl.Get(ctx, runKey, &parent); err != nil {
		t.Fatal(err)
	}
	parent.Status.Phase = api.AgentRunPhaseRunning
	parent.Status.CellnScoped = &api.CellnScopedStatus{
		PreparationName:   prepared.Name,
		PreparationUID:    string(prepared.UID),
		DecisionName:      final.Name,
		DecisionUID:       string(final.UID),
		ParentIncarnation: final.Decision.Parent.Incarnation,
		ReceiverID:        "parent-receiver-1",
		Owner:             "node-1",
		StartAttempted:    true,
		NativePhase:       "Running",
	}
	if err := cl.Status().Update(ctx, &parent); err != nil {
		t.Fatal(err)
	}

	// Withdraw policy so subsequent turns are refused before admission with AUTH_POLICY_WITHDRAWN.
	if err := cl.Delete(ctx, &api.CellnExecutionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow-tenant"}}); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(16)
	r := &AgentRunTurnReconciler{
		Client:           cl,
		APIReader:        cl,
		ScopedDispatcher: dispatcher,
		Recorder:         rec,
	}

	isController := true
	makeTurn := func(name string) types.NamespacedName {
		turn := &api.AgentRunTurn{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "tenant",
				Name:       name,
				UID:        types.UID(name + "-uid"),
				Generation: 1,
				Finalizers: []string{agentRunTurnFinalizer},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: api.GroupVersion.String(),
					Kind:       "AgentRun",
					Name:       parent.Name,
					UID:        parent.UID,
					Controller: &isController,
				}},
			},
			Spec: api.AgentRunTurnSpec{
				RunName: parent.Name,
				RunUID:  string(parent.UID),
				Message: "follow up",
			},
		}
		if err := cl.Create(ctx, turn); err != nil {
			t.Fatal(err)
		}
		return client.ObjectKeyFromObject(turn)
	}

	// First refused turn emits one event on the turn and one event on the parent run.
	turn1Key := makeTurn("turn-1")
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: turn1Key}); err != nil {
		t.Fatal(err)
	}
	var gotTurn1 api.AgentRunTurn
	if err := cl.Get(ctx, turn1Key, &gotTurn1); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(gotTurn1.Status.Conditions, "CellnTurnComplete")
	if cond == nil || cond.Reason != "RefusedBeforeAdmission" || !strings.Contains(cond.Message, cellnauthority.ReasonPolicyWithdrawn) {
		t.Fatalf("unexpected turn-1 condition: %#v", cond)
	}
	events := drainEvents(rec)
	if len(events) != 2 {
		t.Fatalf("expected 2 events (turn + parent run), got %d: %v", len(events), events)
	}
	if !strings.HasPrefix(events[0], "Warning "+cellnauthority.ReasonPolicyWithdrawn+" ") ||
		!strings.HasPrefix(events[1], "Warning "+cellnauthority.ReasonPolicyWithdrawn+" turn turn-1: ") {
		t.Fatalf("unexpected events for turn-1: %v", events)
	}

	// Second turn with the SAME refusal reason emits on turn-2 only, not a duplicate on parent run.
	turn2Key := makeTurn("turn-2")
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: turn2Key}); err != nil {
		t.Fatal(err)
	}
	events = drainEvents(rec)
	if len(events) != 1 {
		t.Fatalf("expected 1 event (turn-2 only; parent already saw %s), got %d: %v", cellnauthority.ReasonPolicyWithdrawn, len(events), events)
	}
	if strings.Contains(events[0], "turn turn-2:") {
		t.Fatalf("parent run should not receive duplicate event for same reason: %v", events)
	}

	// A distinct refusal reason on the same parent run emits one new event on both turn-3 and parent.
	turn3 := &api.AgentRunTurn{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "turn-3", UID: "turn-3-uid"}}
	r.emitTurnRefusalEvent(turn3, &parent, cellnauthority.ReasonPolicyContracted, cellnauthority.ReasonPolicyContracted+": contracted")
	events = drainEvents(rec)
	if len(events) != 2 {
		t.Fatalf("expected 2 events for distinct reason %s, got %d: %v", cellnauthority.ReasonPolicyContracted, len(events), events)
	}
	if !strings.HasPrefix(events[0], "Warning "+cellnauthority.ReasonPolicyContracted+" ") ||
		!strings.HasPrefix(events[1], "Warning "+cellnauthority.ReasonPolicyContracted+" turn turn-3: ") {
		t.Fatalf("unexpected events for distinct reason: %v", events)
	}
}

func TestRefusalEventTrackerDeduplicationConcurrencyAndBounds(t *testing.T) {
	var tracker refusalEventTracker
	run := &api.AgentRun{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "run", UID: "run-uid"}}

	// Nil recorder is a safe no-op.
	if tracker.emitOnce(nil, run, "AgentRun", cellnauthority.ReasonPolicyWithdrawn, "msg") {
		t.Fatal("nil recorder should return false")
	}

	rec := record.NewFakeRecorder(maxTrackedRefusalEvents + 16)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tracker.emitOnce(rec, run, "AgentRun", cellnauthority.ReasonPolicyWithdrawn, "msg")
		}()
	}
	wg.Wait()

	if events := drainEvents(rec); len(events) != 1 {
		t.Fatalf("concurrent duplicate emissions produced %d events, want 1", len(events))
	}

	// Distinct reason on the same object emits once.
	if !tracker.emitOnce(rec, run, "AgentRun", cellnauthority.ReasonRouteMismatch, "route") {
		t.Fatal("distinct reason should emit")
	}
	if events := drainEvents(rec); len(events) != 1 {
		t.Fatalf("expected 1 event for distinct reason, got %d", len(events))
	}

	// Bounded cache stays capped at maxTrackedRefusalEvents.
	for i := range maxTrackedRefusalEvents + 10 {
		obj := &api.AgentRun{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: fmt.Sprintf("r-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i))}}
		tracker.emitOnce(rec, obj, "AgentRun", cellnauthority.ReasonToolUnknown, "tool")
		drainEvents(rec)
	}
	tracker.mu.Lock()
	size := len(tracker.seen)
	orderLen := len(tracker.order)
	tracker.mu.Unlock()
	if size != maxTrackedRefusalEvents || orderLen != maxTrackedRefusalEvents {
		t.Fatalf("tracker exceeded bound: seen=%d order=%d limit=%d", size, orderLen, maxTrackedRefusalEvents)
	}
	newest := &api.AgentRun{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: fmt.Sprintf("r-%d", maxTrackedRefusalEvents+9), UID: types.UID(fmt.Sprintf("uid-%d", maxTrackedRefusalEvents+9))}}
	if tracker.emitOnce(rec, newest, "AgentRun", cellnauthority.ReasonToolUnknown, "tool") {
		t.Fatal("most recent entry should still be deduplicated")
	}
	if !tracker.emitOnce(rec, run, "AgentRun", cellnauthority.ReasonPolicyWithdrawn, "msg") {
		t.Fatal("oldest evicted entry should be eligible again")
	}
	drainEvents(rec)
}

func TestCellnAgentRunReceiverRefusalEmitsOnlyMappedPublicReason(t *testing.T) {
	objs := newCellnRefusalTestObjects("one-shot", true)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}).
		WithObjects(objs...).
		Build()}

	dispatcher := &cellnscoped.Dispatcher{
		ClusterID: "test-cluster",
		Receiver:  &cellnscoped.NativeClient{},
		Issuer:    &cap.Issuer{},
		Store: cellnauthority.PreparedStore{
			Writer: cl, Reader: cl, Namespace: "sympozium-system",
			Resolver: cellnauthority.PlatformResolver{Reader: cl},
		},
	}

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "tenant", Name: "run"}
	prepared, err := dispatcher.Prepare(ctx, key)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	var run api.AgentRun
	if err := cl.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}
	run.Status.CellnScoped = &api.CellnScopedStatus{
		PreparationName: prepared.Name,
		PreparationUID:  string(prepared.UID),
		ReceiverID:      "receiver-1",
		Owner:           "node-1",
		StartAttempted:  true,
	}
	if err := cl.Status().Update(ctx, &run); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(16)
	r := &AgentRunReconciler{Client: cl, APIReader: cl, Scheme: scheme, Log: logr.Discard(), Recorder: rec}
	observed := cellnscoped.OperationStatus{
		ID:     "receiver-1",
		Owner:  "node-1",
		Phase:  "Refused",
		Reason: "AUTH_CAPACITY",
	}
	if _, err := r.applyScopedStatus(ctx, logr.Discard(), &run, prepared, observed); err != nil {
		t.Fatal(err)
	}
	events := drainEvents(rec)
	if len(events) != 1 || !strings.HasPrefix(events[0], "Warning AUTH_CAPACITY ") {
		t.Fatalf("expected 1 AUTH_CAPACITY warning event, got %v", events)
	}

	// Re-applying the same terminal record on an already-failed run must not re-emit.
	if err := cl.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}
	if _, err := r.applyScopedStatus(ctx, logr.Discard(), &run, prepared, observed); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("expected no duplicate event on terminal re-observation, got %v", extra)
	}

	// Unmapped native diagnostic text must never be emitted as an Event reason.
	unmappedRun := run.DeepCopy()
	unmappedRun.Name = "run-unmapped"
	unmappedRun.UID = "run-unmapped-uid"
	unmappedRun.ResourceVersion = ""
	unmappedRun.Status.Phase = api.AgentRunPhaseRunning
	unmappedRun.Status.Error = ""
	unmappedRun.Status.CompletedAt = nil
	if err := cl.Create(ctx, unmappedRun); err != nil {
		t.Fatal(err)
	}
	if err := cl.Status().Update(ctx, unmappedRun); err != nil {
		t.Fatal(err)
	}
	if _, err := r.applyScopedStatus(ctx, logr.Discard(), unmappedRun, prepared, cellnscoped.OperationStatus{
		ID:     "receiver-1",
		Owner:  "node-1",
		Phase:  "Refused",
		Reason: "raw-internal-diagnostic",
	}); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("unmapped native reason should not emit an Event, got %v", extra)
	}
}

func TestCellnAgentRunReceiverRefusalEventExcludesTurnOutput(t *testing.T) {
	objs := newCellnRefusalTestObjects("one-shot", true)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}).
		WithObjects(objs...).
		Build()}

	dispatcher := &cellnscoped.Dispatcher{
		ClusterID: "test-cluster",
		Receiver:  &cellnscoped.NativeClient{},
		Issuer:    &cap.Issuer{},
		Store: cellnauthority.PreparedStore{
			Writer: cl, Reader: cl, Namespace: "sympozium-system",
			Resolver: cellnauthority.PlatformResolver{Reader: cl},
		},
	}

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "tenant", Name: "run"}
	prepared, err := dispatcher.Prepare(ctx, key)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	var run api.AgentRun
	if err := cl.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}
	run.Status.CellnScoped = &api.CellnScopedStatus{
		PreparationName: prepared.Name,
		PreparationUID:  string(prepared.UID),
		ReceiverID:      "receiver-1",
		Owner:           "node-1",
		StartAttempted:  true,
	}
	if err := cl.Status().Update(ctx, &run); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(16)
	r := &AgentRunReconciler{Client: cl, APIReader: cl, Scheme: scheme, Log: logr.Discard(), Recorder: rec}
	turnText := "Turn refused: sensitive turn output for status only"
	observed := cellnscoped.OperationStatus{
		ID:     "receiver-1",
		Owner:  "node-1",
		Phase:  "Refused",
		Reason: "AUTH_CAPACITY",
		Output: turnText,
	}
	if _, err := r.applyScopedStatus(ctx, logr.Discard(), &run, prepared, observed); err != nil {
		t.Fatal(err)
	}

	var got api.AgentRun
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Status.Error, turnText) {
		t.Fatalf("expected run status.error to retain bounded turn text %q, got %q", turnText, got.Status.Error)
	}

	events := drainEvents(rec)
	wantEvent := "Warning AUTH_CAPACITY " + scopedFailureSummary("Refused", "AUTH_CAPACITY")
	if len(events) != 1 || events[0] != wantEvent {
		t.Fatalf("expected event %q, got %v", wantEvent, events)
	}
	if strings.Contains(events[0], "Turn refused") || strings.Contains(events[0], "sensitive turn output") {
		t.Fatalf("turn output leaked into Event: %q", events[0])
	}
}

func TestCellnAgentRunTurnRevalidateAdmissionRefusalEmitsOnceAcrossRequeues(t *testing.T) {
	objs := newCellnRefusalTestObjects("enduring", true)
	scheme := newAgentRunTestScheme(t)
	cl := uidAssigningClient{fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&api.AgentRun{}, &api.AgentRunTurn{}).
		WithObjects(objs...).
		Build()}

	dispatcher := &cellnscoped.Dispatcher{
		ClusterID: "test-cluster",
		Receiver:  &cellnscoped.NativeClient{},
		Issuer:    &cap.Issuer{},
		Store: cellnauthority.PreparedStore{
			Writer: cl, Reader: cl, Namespace: "sympozium-system",
			Resolver: cellnauthority.PlatformResolver{Reader: cl},
		},
	}

	ctx := context.Background()
	runKey := types.NamespacedName{Namespace: "tenant", Name: "run"}
	prepared, err := dispatcher.Prepare(ctx, runKey)
	if err != nil {
		t.Fatalf("prepare parent: %v", err)
	}
	final, err := dispatcher.EnsureFinal(ctx, prepared)
	if err != nil {
		t.Fatalf("ensure final parent: %v", err)
	}

	var parent api.AgentRun
	if err := cl.Get(ctx, runKey, &parent); err != nil {
		t.Fatal(err)
	}
	parent.Status.Phase = api.AgentRunPhaseRunning
	parent.Status.CellnScoped = &api.CellnScopedStatus{
		PreparationName:   prepared.Name,
		PreparationUID:    string(prepared.UID),
		DecisionName:      final.Name,
		DecisionUID:       string(final.UID),
		ParentIncarnation: final.Decision.Parent.Incarnation,
		ReceiverID:        "parent-receiver-1",
		Owner:             "node-1",
		StartAttempted:    true,
		NativePhase:       "Running",
	}
	if err := cl.Status().Update(ctx, &parent); err != nil {
		t.Fatal(err)
	}

	isController := true
	turn := &api.AgentRunTurn{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "tenant",
			Name:       "turn-reval",
			UID:        "turn-reval-uid",
			Generation: 1,
			Finalizers: []string{agentRunTurnFinalizer},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: api.GroupVersion.String(),
				Kind:       "AgentRun",
				Name:       parent.Name,
				UID:        parent.UID,
				Controller: &isController,
			}},
		},
		Spec: api.AgentRunTurnSpec{
			RunName: parent.Name,
			RunUID:  string(parent.UID),
			Message: "follow up before policy withdrawal",
		},
	}
	if err := cl.Create(ctx, turn); err != nil {
		t.Fatal(err)
	}
	turnKey := client.ObjectKeyFromObject(turn)

	// Prepare and persist the turn binding while the policy is still valid.
	turnPrepared, err := dispatcher.PrepareTurn(ctx, runKey, turnKey, final, final.Decision.Parent.Incarnation)
	if err != nil {
		t.Fatalf("prepare turn: %v", err)
	}
	turnFinal, err := dispatcher.EnsureTurnFinal(ctx, turnPrepared, final)
	if err != nil {
		t.Fatalf("ensure turn final: %v", err)
	}
	if err := cl.Get(ctx, turnKey, turn); err != nil {
		t.Fatal(err)
	}
	turn.Status.CellnScoped = &api.CellnScopedStatus{
		PreparationName:   turnPrepared.Name,
		PreparationUID:    string(turnPrepared.UID),
		DecisionName:      turnFinal.Name,
		DecisionUID:       string(turnFinal.UID),
		ParentIncarnation: final.Decision.Parent.Incarnation,
		TurnID:            string(turn.UID),
	}
	if err := cl.Status().Update(ctx, turn); err != nil {
		t.Fatal(err)
	}

	// Withdraw policy after turn preparation so RevalidateAdmission refuses before start.
	if err := cl.Delete(ctx, &api.CellnExecutionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow-tenant"}}); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(16)
	r := &AgentRunTurnReconciler{
		Client:           cl,
		APIReader:        cl,
		ScopedDispatcher: dispatcher,
		Recorder:         rec,
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: turnKey}); err != nil {
		t.Fatal(err)
	}
	events := drainEvents(rec)
	if len(events) != 2 {
		t.Fatalf("expected 2 events (turn + parent), got %d: %v", len(events), events)
	}
	if !strings.HasPrefix(events[0], "Warning "+cellnauthority.ReasonPolicyWithdrawn+" ") ||
		!strings.HasPrefix(events[1], "Warning "+cellnauthority.ReasonPolicyWithdrawn+" turn turn-reval: ") {
		t.Fatalf("unexpected events on RevalidateAdmission refusal: %v", events)
	}

	// Repeated requeue must not emit duplicate events.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: turnKey}); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("expected no duplicate events on requeue, got %v", extra)
	}

	// Persisted condition records the refusal reason so a fresh reconciler
	// after controller restart does not emit a duplicate Event.
	var persisted api.AgentRunTurn
	if err := cl.Get(ctx, turnKey, &persisted); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(persisted.Status.Conditions, "CellnTurnComplete")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "AuthorityChangedBeforeAdmission" ||
		!strings.HasPrefix(cond.Message, cellnauthority.ReasonPolicyWithdrawn+":") {
		t.Fatalf("expected persisted refusal condition on turn, got %#v", cond)
	}

	restarted := &AgentRunTurnReconciler{
		Client:           cl,
		APIReader:        cl,
		ScopedDispatcher: dispatcher,
		Recorder:         rec,
	}
	if _, err := restarted.Reconcile(ctx, ctrl.Request{NamespacedName: turnKey}); err != nil {
		t.Fatal(err)
	}
	if extra := drainEvents(rec); len(extra) != 0 {
		t.Fatalf("expected no duplicate events after controller restart, got %v", extra)
	}
}
