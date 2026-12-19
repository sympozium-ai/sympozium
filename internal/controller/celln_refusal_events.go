package controller

import (
	"fmt"
	"strings"
	"sync"

	api "github.com/sympozium-ai/sympozium/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const maxTrackedRefusalEvents = 1024

type refusalEventKey struct {
	kind   string
	object string
	reason string
}

// refusalEventTracker deduplicates pre-admission refusal Kubernetes Events so
// repeated reconciles or multiple turns failing with the same AUTH_* code emit
// at most one Event per distinct refusal reason on an object.
type refusalEventTracker struct {
	mu    sync.Mutex
	seen  map[refusalEventKey]struct{}
	order []refusalEventKey
	next  int
}

func (t *refusalEventTracker) emitOnce(recorder record.EventRecorder, obj client.Object, kind, reason, message string) bool {
	if recorder == nil || obj == nil || reason == "" {
		return false
	}
	objKey := string(obj.GetUID())
	if objKey == "" {
		objKey = obj.GetNamespace() + "/" + obj.GetName()
	}
	key := refusalEventKey{kind: kind, object: objKey, reason: reason}

	t.mu.Lock()
	if t.seen == nil {
		t.seen = make(map[refusalEventKey]struct{})
	}
	if _, ok := t.seen[key]; ok {
		t.mu.Unlock()
		return false
	}
	if len(t.order) < maxTrackedRefusalEvents {
		t.order = append(t.order, key)
	} else {
		delete(t.seen, t.order[t.next])
		t.order[t.next] = key
		t.next = (t.next + 1) % maxTrackedRefusalEvents
	}
	t.seen[key] = struct{}{}
	t.mu.Unlock()

	recorder.Event(obj, corev1.EventTypeWarning, reason, message)
	return true
}

func conditionHasRefusalReason(conditions []metav1.Condition, condType, condReason, authReason string) bool {
	if authReason == "" {
		return false
	}
	cond := meta.FindStatusCondition(conditions, condType)
	return cond != nil && cond.Reason == condReason && strings.HasPrefix(cond.Message, authReason+":")
}

func (r *AgentRunReconciler) emitRefusalEvent(run *api.AgentRun, reason, message string) {
	r.refusalEvents.emitOnce(r.Recorder, run, "AgentRun", reason, message)
}

func (r *AgentRunTurnReconciler) emitTurnRefusalEvent(turn *api.AgentRunTurn, parent *api.AgentRun, reason, message string) {
	r.refusalEvents.emitOnce(r.Recorder, turn, "AgentRunTurn", reason, message)
	if parent != nil {
		r.refusalEvents.emitOnce(r.Recorder, parent, "AgentRun", reason, fmt.Sprintf("turn %s: %s", turn.Name, message))
	}
}
