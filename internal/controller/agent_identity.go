package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

// A PerAgent Agent (spec.identity.serviceAccount.mode) has its runs, and the
// sub-agents they spawn, share one controller-managed ServiceAccount, so a
// system that trusts a ServiceAccount by name (cloud workload identity, a Vault
// Kubernetes auth role) can be set up for a name that exists before any run does.
//
// The account is owned by the Agent, never by a run, and its name has its own
// prefixes. Per-run accounts use sympozium-run- and sympozium-trusted-run-, so
// a run author cannot pick a run name that lands on an Agent's account. Like
// per-run accounts, a restricted account (sympozium-agent-, covered by the
// chart's Secret admission policy) is separate from a trusted one
// (sympozium-trusted-agent-, for Agents whose policy allows skill Secret
// access).
//
// RBAC for the account is the Agent's alone: its skills' sidecar RBAC and its
// lifecycle RBAC, reconciled into Agent-owned Roles and bindings. Run-only
// RBAC (the canary's, lifecycle rules the Agent does not declare, or a
// SkillPack the Agent does not list) is refused at admission and again by the
// controller, since a shared subject would otherwise let one run's grants
// reach every other run.
//
// The Agent controller reconciles the account and its RBAC whenever the Agent,
// its policy or one of its SkillPacks changes, so the account loses a grant
// when the Agent does. The AgentRun controller reconciles them again before a
// run's pod starts, so a run never starts ahead of the Agent controller.
const (
	agentRestrictedAccountPrefix = "sympozium-agent-"
	agentTrustedAccountPrefix    = "sympozium-trusted-agent-"

	labelAgentIdentity  = "sympozium.ai/agent-identity"
	labelAgentNamespace = "sympozium.ai/agent-namespace"
	// annotationAgentUID records which Agent a cluster-scoped object belongs to.
	// Cluster-scoped objects cannot carry an owner reference to a namespaced
	// Agent, so the Agent's deletion removes them explicitly.
	annotationAgentUID = "sympozium.ai/agent-uid"
)

// identityRefusal is a failure no retry will fix: the run is failed with its
// message rather than requeued.
type identityRefusal struct{ msg string }

func (e *identityRefusal) Error() string { return e.msg }

func refuseIdentity(format string, args ...any) error {
	return &identityRefusal{msg: fmt.Sprintf(format, args...)}
}

// failOnIdentityRefusal fails the run for a refusal and passes any other error
// through for the caller to retry.
func (r *AgentRunReconciler) failOnIdentityRefusal(ctx context.Context, agentRun *sympoziumv1alpha1.AgentRun, err error) error {
	var refusal *identityRefusal
	if stderrors.As(err, &refusal) {
		return r.failRun(ctx, agentRun, refusal.Error())
	}
	return err
}

// boundedAccountName joins a prefix and a name, hashing the tail when the
// result would exceed a DNS subdomain.
func boundedAccountName(prefix, name string) string {
	const maxDNSSubdomainLength = 253
	full := prefix + name
	if len(full) <= maxDNSSubdomainLength {
		return full
	}
	sum := sha256.Sum256([]byte(name))
	suffix := fmt.Sprintf("-%x", sum[:8])
	return strings.TrimRight(full[:maxDNSSubdomainLength-len(suffix)], "-") + suffix
}

func agentServiceAccountName(agent *sympoziumv1alpha1.Agent, trusted bool) string {
	if trusted {
		return boundedAccountName(agentTrustedAccountPrefix, agent.Name)
	}
	return boundedAccountName(agentRestrictedAccountPrefix, agent.Name)
}

func isAgentServiceAccountName(name string) bool {
	return strings.HasPrefix(name, agentRestrictedAccountPrefix) || strings.HasPrefix(name, agentTrustedAccountPrefix)
}

func isTrustedAgentServiceAccountName(name string) bool {
	return strings.HasPrefix(name, agentTrustedAccountPrefix)
}

// agentRBACPrefix is the name prefix of every RBAC object of one trust class.
// It is the class's account prefix, so neither is a prefix of the other.
func agentRBACPrefix(trusted bool) string {
	if trusted {
		return agentTrustedAccountPrefix
	}
	return agentRestrictedAccountPrefix
}

// agentRBACName names an Agent-owned RBAC object. The parts are joined for
// readability and hashed for uniqueness, since joined names are ambiguous
// (skill "a-b" of Agent "c" against skill "a" of Agent "b-c"). The prefix
// keeps them apart from the per-run objects, which are named after run names a
// user chooses, and it carries the trust class: the restricted and the trusted
// account never share a Role or binding, so a policy change builds the other
// class's objects beside the old ones instead of rewriting a Role the old
// account is still bound to.
func agentRBACName(trusted bool, kind string, parts ...string) string {
	const maxNameLength = 253
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	suffix := "-" + hex.EncodeToString(sum[:5])
	name := agentRBACPrefix(trusted) + kind + "-" + strings.Join(parts, "-")
	if len(name)+len(suffix) > maxNameLength {
		name = strings.TrimRight(name[:maxNameLength-len(suffix)], "-.")
	}
	return name + suffix
}

func agentRBACLabels(agent *sympoziumv1alpha1.Agent, extra map[string]string) map[string]string {
	labels := map[string]string{
		labelAgentIdentity:        agent.Name,
		labelAgentNamespace:       agent.Namespace,
		"sympozium.ai/managed-by": "sympozium",
	}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}

func rbacPolicyRules(rules []sympoziumv1alpha1.RBACRule) []rbacv1.PolicyRule {
	out := make([]rbacv1.PolicyRule, 0, len(rules))
	for _, rule := range rules {
		out = append(out, rbacv1.PolicyRule{APIGroups: rule.APIGroups, Resources: rule.Resources, Verbs: rule.Verbs})
	}
	return out
}

// ensureAgentIdentityForRun makes the run's recorded Agent account and the
// Agent's RBAC exist. It refuses a run whose recorded account no longer matches
// what its Agent selects now, so a policy change cannot leave a run holding the
// other class's account.
func (r *AgentRunReconciler) ensureAgentIdentityForRun(ctx context.Context, agentRun *sympoziumv1alpha1.AgentRun) error {
	var agent sympoziumv1alpha1.Agent
	if err := r.Get(ctx, client.ObjectKey{Namespace: agentRun.Namespace, Name: agentRun.Spec.AgentRef}, &agent); err != nil {
		if errors.IsNotFound(err) {
			return refuseIdentity("Agent %q not found, so its ServiceAccount %q cannot be managed", agentRun.Spec.AgentRef, agentRun.Status.ServiceAccountName)
		}
		return fmt.Errorf("reading Agent %q: %w", agentRun.Spec.AgentRef, err)
	}
	if !agent.UsesPerAgentServiceAccount() {
		return refuseIdentity("Agent %q no longer sets spec.identity.serviceAccount.mode to PerAgent, but run uses its ServiceAccount %q; recreate the run", agent.Name, agentRun.Status.ServiceAccountName)
	}
	if agentRun.Spec.CanaryMode {
		return refuseIdentity("canaryMode cannot be used with Agent %q: its ServiceAccount mode is PerAgent, and the canary's RBAC is granted to a single run's identity", agent.Name)
	}
	trusted, err := r.agentSkillSecretAccessAllowed(ctx, &agent)
	if err != nil {
		return err
	}
	if want := agentServiceAccountName(&agent, trusted); want != agentRun.Status.ServiceAccountName {
		return refuseIdentity("the SympoziumPolicy of Agent %q changed Secret access after run chose ServiceAccount %q (now %q); recreate the run", agent.Name, agentRun.Status.ServiceAccountName, want)
	}
	return r.agentIdentity().reconcile(ctx, &agent, trusted)
}

// agentIdentity reconciles an Agent's shared account and its RBAC, for the
// Agent controller and the AgentRun controller alike.
type agentIdentity struct {
	client.Client
	scheme *runtime.Scheme
	log    logr.Logger
}

func (r *AgentRunReconciler) agentIdentity() agentIdentity {
	return agentIdentity{Client: r.Client, scheme: r.Scheme, log: r.Log}
}

func (r *AgentReconciler) agentIdentity() agentIdentity {
	return agentIdentity{Client: r.Client, scheme: r.Scheme, log: r.Log}
}

// reconcile brings the Agent's shared identity in line with the Agent as it is
// now: the account of its current trust class holding exactly the Agent's RBAC,
// and nothing left for the class it is not in.
//
// The other class is stripped first, so that nothing failing afterwards (an
// account name someone else holds, a skill rule the restricted class refuses)
// leaves it with a grant the Agent's policy has withdrawn.
//
// An account of the Agent's name that the Agent does not own is refused, and
// the Agent's RBAC is removed with the refusal: a binding names its subject,
// so one left in place would grant the Agent's permissions to that account.
func (i agentIdentity) reconcile(ctx context.Context, agent *sympoziumv1alpha1.Agent, trusted bool) error {
	if err := pruneAgentRBAC(ctx, i.Client, agent, &agentRBACKeep{prefix: agentRBACPrefix(trusted)}); err != nil {
		return err
	}
	if err := i.ensureServiceAccount(ctx, agent, trusted); err != nil {
		var refusal *identityRefusal
		if stderrors.As(err, &refusal) {
			if pruneErr := pruneAgentRBAC(ctx, i.Client, agent, newAgentRBACKeep()); pruneErr != nil {
				return pruneErr
			}
		}
		return err
	}
	if err := i.reconcileRBAC(ctx, agent, trusted); err != nil {
		return err
	}
	return i.retireServiceAccount(ctx, agent, !trusted)
}

// ensureServiceAccount creates or updates the Agent's account. It never
// adopts: an account of that name the Agent does not own is refused, since the
// name is predictable and anyone could have created one to hold a federated
// identity or RBAC of their own.
func (i agentIdentity) ensureServiceAccount(ctx context.Context, agent *sympoziumv1alpha1.Agent, trusted bool) error {
	annotations := map[string]string{}
	template := &corev1.ServiceAccount{}
	if err := i.Get(ctx, client.ObjectKey{Namespace: agent.Namespace, Name: legacyAgentServiceAccountName}, template); err == nil {
		for k, v := range template.Annotations {
			annotations[k] = v
		}
	} else if !errors.IsNotFound(err) {
		return fmt.Errorf("reading service account annotation template: %w", err)
	}
	for k, v := range agent.Spec.Identity.ServiceAccount.Annotations {
		annotations[k] = v
	}

	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: agentServiceAccountName(agent, trusted), Namespace: agent.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, i.Client, sa, func() error {
		if sa.ResourceVersion != "" && !metav1.IsControlledBy(sa, agent) {
			return refuseIdentity("ServiceAccount %q already exists and is not owned by Agent %q; refusing to adopt it. Delete or rename it", sa.Name, agent.Name)
		}
		sa.Annotations = annotations
		sa.Labels = agentRBACLabels(agent, map[string]string{"app.kubernetes.io/managed-by": "sympozium-controller"})
		automount := false
		sa.AutomountServiceAccountToken = &automount
		return controllerutil.SetControllerReference(agent, sa, i.scheme)
	})
	if err != nil {
		return fmt.Errorf("ensuring service account %q: %w", sa.Name, err)
	}
	return nil
}

// retireServiceAccount removes the account of the trust class the Agent has
// left, once no unfinished run still runs as it. Its RBAC is already gone. The
// account itself waits for those runs, because a pod whose account is deleted
// can no longer refresh its projected tokens; it is removed on a later
// reconcile, after they finish.
func (i agentIdentity) retireServiceAccount(ctx context.Context, agent *sympoziumv1alpha1.Agent, trusted bool) error {
	sa := &corev1.ServiceAccount{}
	if err := i.Get(ctx, client.ObjectKey{Namespace: agent.Namespace, Name: agentServiceAccountName(agent, trusted)}, sa); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(sa, agent) {
		return nil
	}
	var runs sympoziumv1alpha1.AgentRunList
	if err := i.List(ctx, &runs, client.InNamespace(agent.Namespace)); err != nil {
		return err
	}
	for n := range runs.Items {
		if runs.Items[n].Status.ServiceAccountName == sa.Name && !runs.Items[n].Status.Phase.IsTerminal() {
			return nil
		}
	}
	i.log.Info("Removing the ServiceAccount of the trust class the Agent left", "agent", agent.Name, "namespace", agent.Namespace, "serviceAccount", sa.Name)
	return client.IgnoreNotFound(i.Delete(ctx, sa))
}

// agentRBACKeep says which of the Agent's RBAC objects a prune leaves: the
// names reconcileRBAC collected, or every object of one trust class (prefix).
type agentRBACKeep struct {
	prefix                                                 string
	roles, roleBindings, clusterRoles, clusterRoleBindings map[string]struct{}
}

func (k *agentRBACKeep) has(names map[string]struct{}, name string) bool {
	if k.prefix != "" && strings.HasPrefix(name, k.prefix) {
		return true
	}
	_, ok := names[name]
	return ok
}

func newAgentRBACKeep() *agentRBACKeep {
	return &agentRBACKeep{
		roles: map[string]struct{}{}, roleBindings: map[string]struct{}{},
		clusterRoles: map[string]struct{}{}, clusterRoleBindings: map[string]struct{}{},
	}
}

// reconcileRBAC grants the Agent's account exactly the Agent's RBAC: the
// sidecar RBAC of its skills, filtered by the same Secret-access rule as
// per-run accounts, and its lifecycle RBAC. Objects for skills or rules the
// Agent no longer declares are removed.
//
// A refusal (a rule the restricted class cannot hold, an object of that name
// the Agent does not own) does not stop the rest: the refused grant is left
// out, everything else is reconciled and pruned, and the first refusal is
// returned at the end. Returning at once would leave what the Agent has
// dropped bound until someone fixes the Agent. A refused skill keeps nothing
// from an earlier reconcile either, since those are no longer its rules.
func (i agentIdentity) reconcileRBAC(ctx context.Context, agent *sympoziumv1alpha1.Agent, trusted bool) error {
	subject := rbacv1.Subject{Kind: "ServiceAccount", Name: agentServiceAccountName(agent, trusted), Namespace: agent.Namespace}
	keep := newAgentRBACKeep()
	log := i.log.WithValues("agent", agent.Name, "namespace", agent.Namespace)

	var refused error
	// deferRefusal holds a refusal back until after the prune. Any other
	// error is returned for the caller to retry.
	deferRefusal := func(err error) error {
		var refusal *identityRefusal
		if !stderrors.As(err, &refusal) {
			return err
		}
		if refused == nil {
			refused = err
		}
		return nil
	}

	for _, sc := range resolveSidecarsForSkills(ctx, i.Client, log, agent.Namespace, agent.Spec.Skills) {
		rules, clusterRules := sc.sidecar.RBAC, sc.sidecar.ClusterRBAC
		if !trusted {
			var err error
			if rules, err = withoutKeyAccess(rules); err == nil {
				clusterRules, err = withoutKeyAccess(clusterRules)
			}
			if err != nil {
				_ = deferRefusal(refuseIdentity("skill %s: %v", sc.skillPackName, err))
				continue
			}
		}
		labels := agentRBACLabels(agent, map[string]string{"sympozium.ai/skill": sc.skillPackName})
		if len(rules) > 0 {
			name := agentRBACName(trusted, "skill", sc.skillPackName, agent.Name)
			if err := deferRefusal(i.reconcileRole(ctx, agent, name, labels, rbacPolicyRules(rules), subject, keep)); err != nil {
				return err
			}
		}
		if len(clusterRules) > 0 {
			name := agentRBACName(trusted, "cluster-skill", agent.Namespace, agent.Name, sc.skillPackName)
			if err := deferRefusal(i.reconcileClusterRole(ctx, agent, name, labels, rbacPolicyRules(clusterRules), subject, keep)); err != nil {
				return err
			}
		}
	}

	if lifecycle := agent.Spec.Agents.Default.Lifecycle; lifecycle != nil && len(lifecycle.RBAC) > 0 {
		labels := agentRBACLabels(agent, map[string]string{"sympozium.ai/component": "lifecycle"})
		name := agentRBACName(trusted, "lifecycle", agent.Name)
		if err := deferRefusal(i.reconcileRole(ctx, agent, name, labels, rbacPolicyRules(lifecycle.RBAC), subject, keep)); err != nil {
			return err
		}
	}
	if err := pruneAgentRBAC(ctx, i.Client, agent, keep); err != nil {
		return err
	}
	return refused
}

func (i agentIdentity) reconcileRole(ctx context.Context, agent *sympoziumv1alpha1.Agent, name string, labels map[string]string, rules []rbacv1.PolicyRule, subject rbacv1.Subject, keep *agentRBACKeep) error {
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: agent.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.Client, role, func() error {
		if role.ResourceVersion != "" && !metav1.IsControlledBy(role, agent) {
			return refuseIdentity("Role %q already exists and is not owned by Agent %q; refusing to adopt it", name, agent.Name)
		}
		role.Labels, role.Rules = labels, rules
		return controllerutil.SetControllerReference(agent, role, i.scheme)
	}); err != nil {
		return fmt.Errorf("reconciling Role %s: %w", name, err)
	}
	keep.roles[name] = struct{}{}

	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: agent.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.Client, binding, func() error {
		if binding.ResourceVersion != "" && !metav1.IsControlledBy(binding, agent) {
			return refuseIdentity("RoleBinding %q already exists and is not owned by Agent %q; refusing to adopt it", name, agent.Name)
		}
		binding.Labels = labels
		binding.RoleRef = rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}
		binding.Subjects = []rbacv1.Subject{subject}
		return controllerutil.SetControllerReference(agent, binding, i.scheme)
	}); err != nil {
		return fmt.Errorf("reconciling RoleBinding %s: %w", name, err)
	}
	keep.roleBindings[name] = struct{}{}
	return nil
}

func (i agentIdentity) reconcileClusterRole(ctx context.Context, agent *sympoziumv1alpha1.Agent, name string, labels map[string]string, rules []rbacv1.PolicyRule, subject rbacv1.Subject, keep *agentRBACKeep) error {
	owned := func(obj client.Object) error {
		if obj.GetResourceVersion() != "" && obj.GetAnnotations()[annotationAgentUID] != string(agent.UID) {
			return refuseIdentity("%T %q already exists and is not owned by Agent %q; refusing to adopt it", obj, name, agent.Name)
		}
		return nil
	}
	annotations := map[string]string{annotationAgentUID: string(agent.UID)}

	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.Client, role, func() error {
		if err := owned(role); err != nil {
			return err
		}
		role.Labels, role.Annotations, role.Rules = labels, annotations, rules
		return nil
	}); err != nil {
		return fmt.Errorf("reconciling ClusterRole %s: %w", name, err)
	}
	keep.clusterRoles[name] = struct{}{}

	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.Client, binding, func() error {
		if err := owned(binding); err != nil {
			return err
		}
		binding.Labels, binding.Annotations = labels, annotations
		binding.RoleRef = rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name}
		binding.Subjects = []rbacv1.Subject{subject}
		return nil
	}); err != nil {
		return fmt.Errorf("reconciling ClusterRoleBinding %s: %w", name, err)
	}
	keep.clusterRoleBindings[name] = struct{}{}
	return nil
}

// pruneAgentRBAC deletes the RBAC objects managed for the Agent that keep does
// not cover. Only objects the Agent owns (by owner reference, or by recorded UID
// for cluster-scoped ones) are touched.
func pruneAgentRBAC(ctx context.Context, c client.Client, agent *sympoziumv1alpha1.Agent, keep *agentRBACKeep) error {
	selector := client.MatchingLabels{labelAgentIdentity: agent.Name, labelAgentNamespace: agent.Namespace}
	del := func(obj client.Object) error {
		if err := c.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("deleting %T %s: %w", obj, obj.GetName(), err)
		}
		return nil
	}

	var roles rbacv1.RoleList
	if err := c.List(ctx, &roles, client.InNamespace(agent.Namespace), selector); err != nil {
		return err
	}
	for i := range roles.Items {
		if !keep.has(keep.roles, roles.Items[i].Name) && metav1.IsControlledBy(&roles.Items[i], agent) {
			if err := del(&roles.Items[i]); err != nil {
				return err
			}
		}
	}
	var bindings rbacv1.RoleBindingList
	if err := c.List(ctx, &bindings, client.InNamespace(agent.Namespace), selector); err != nil {
		return err
	}
	for i := range bindings.Items {
		if !keep.has(keep.roleBindings, bindings.Items[i].Name) && metav1.IsControlledBy(&bindings.Items[i], agent) {
			if err := del(&bindings.Items[i]); err != nil {
				return err
			}
		}
	}
	var clusterRoles rbacv1.ClusterRoleList
	if err := c.List(ctx, &clusterRoles, selector); err != nil {
		return err
	}
	for i := range clusterRoles.Items {
		item := &clusterRoles.Items[i]
		if !keep.has(keep.clusterRoles, item.Name) && item.Annotations[annotationAgentUID] == string(agent.UID) {
			if err := del(item); err != nil {
				return err
			}
		}
	}
	var clusterBindings rbacv1.ClusterRoleBindingList
	if err := c.List(ctx, &clusterBindings, selector); err != nil {
		return err
	}
	for i := range clusterBindings.Items {
		item := &clusterBindings.Items[i]
		if !keep.has(keep.clusterRoleBindings, item.Name) && item.Annotations[annotationAgentUID] == string(agent.UID) {
			if err := del(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// cleanupAgentIdentity removes everything managed for the Agent's shared
// identity: its RBAC, then its accounts. The Agent's deletion needs it for the
// cluster-scoped objects, which garbage collection cannot reach, and an Agent
// leaving PerAgent mode needs it so no account keeps its federated identity or
// permissions.
func cleanupAgentIdentity(ctx context.Context, c client.Client, agent *sympoziumv1alpha1.Agent) error {
	if err := pruneAgentRBAC(ctx, c, agent, newAgentRBACKeep()); err != nil {
		return err
	}
	for _, trusted := range []bool{false, true} {
		sa := &corev1.ServiceAccount{}
		err := c.Get(ctx, client.ObjectKey{Namespace: agent.Namespace, Name: agentServiceAccountName(agent, trusted)}, sa)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !metav1.IsControlledBy(sa, agent) {
			continue
		}
		if err := c.Delete(ctx, sa); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// hasAgentIdentity reports whether the Agent still owns a shared account.
func hasAgentIdentity(ctx context.Context, c client.Client, agent *sympoziumv1alpha1.Agent) (bool, error) {
	for _, trusted := range []bool{false, true} {
		sa := &corev1.ServiceAccount{}
		err := c.Get(ctx, client.ObjectKey{Namespace: agent.Namespace, Name: agentServiceAccountName(agent, trusted)}, sa)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if metav1.IsControlledBy(sa, agent) {
			return true, nil
		}
	}
	return false, nil
}
