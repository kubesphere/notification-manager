package main

import (
	"context"
	"log"
	"slices"

	"github.com/open-policy-agent/opa/rego"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/lru"
	iam "kubesphere.io/kubesphere-nexus/api/iam/v1alpha1"
	tenantapi "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

// Only evaluate the pathless get tenants/topology request used by the Nexus
// resource model. Project-scoped bindings cannot grant tenant-wide topology.
type topologyAccess struct {
	global  []grant
	tenants map[string][]grant
}

type grant struct {
	subjects []rbac.Subject
	rules    []rbac.PolicyRule
	query    *rego.PreparedEvalQuery
	partial  *rego.PreparedPartialQuery
}

func allowsTopology(rules []rbac.PolicyRule, tenant string) bool {
	matches := func(values []string, value string) bool {
		return slices.Contains(values, "*") || slices.Contains(values, value)
	}
	for _, rule := range rules {
		if matches(rule.Verbs, "get") && matches(rule.APIGroups, tenantapi.SchemeGroupVersion.Group) &&
			(matches(rule.Resources, "tenants/topology") || slices.Contains(rule.Resources, "*/topology")) &&
			(len(rule.ResourceNames) == 0 || slices.Contains(rule.ResourceNames, tenant)) {
			return true
		}
	}
	return false
}

func validOwner(m metav1.ObjectMeta, t metav1.ObjectMeta, role bool) bool {
	if m.DeletionTimestamp != nil || m.Labels[iam.TenantReferenceLabel] != t.Name {
		return false
	}
	owned := role && m.Labels[iam.BuiltinRoleRefLabel] != ""
	current := false
	for _, o := range m.OwnerReferences {
		if !role && o.Kind == "Project" {
			return false
		}
		if o.Kind != "Tenant" {
			continue
		}
		owned = true
		if o.APIVersion == tenantapi.SchemeGroupVersion.String() && o.Name == t.Name && o.UID == t.UID {
			current = true
		} else if !role {
			return false
		}
	}
	return !owned || current
}

// Cache compiled programs only. Role bindings and decisions are request-local.
var programs = lru.New(256)

type program struct {
	eval    *rego.PreparedEvalQuery
	partial *rego.PreparedPartialQuery
}

func compileRole(ctx context.Context, m metav1.ObjectMeta, rules []rbac.PolicyRule) *grant {
	g := &grant{rules: rules}
	policy := m.Annotations[iam.RoleTemplateRegoOverrideAnnotation]
	if policy == "" {
		return g
	}
	cached, found := programs.Get(policy)
	if !found {
		prepare := func(query string) *rego.Rego {
			return rego.New(rego.Query(query), rego.Module("authz.rego", policy),
				rego.UnsafeBuiltins(map[string]struct{}{"http.send": {}, "net.lookup_ip_addr": {}, "opa.runtime": {}}))
		}
		var compiled program
		q, err := prepare("data.authz.allow").PrepareForEval(ctx)
		if err != nil {
			log.Printf("cannot compile Rego for role %q", m.Name)
		} else {
			compiled.eval = &q
			if pq, err := prepare("data.authz.allow == true").PrepareForPartial(ctx); err == nil {
				compiled.partial = &pq
			}
		}
		if ctx.Err() == nil {
			programs.Add(policy, compiled)
		}
		cached = compiled
	}
	prog := cached.(program)
	g.query, g.partial = prog.eval, prog.partial
	return g
}

func buildAccess(ctx context.Context, tenants []tenantapi.Tenant, gr []iam.GlobalRole, gb []iam.GlobalRoleBinding, tr []iam.TenantRole, tb []iam.TenantRoleBinding) *topologyAccess {
	a := &topologyAccess{tenants: map[string][]grant{}}

	// Combine bindings for the same role before checking its rules.
	global := map[string]*grant{}
	for i := range gr {
		role := &gr[i]
		if role.DeletionTimestamp == nil {
			global[role.Name] = compileRole(ctx, role.ObjectMeta, role.Rules)
		}
	}
	for i := range gb {
		b := &gb[i]
		g, ok := global[b.RoleRef.Name]
		if !ok || b.DeletionTimestamp != nil || b.RoleRef.APIGroup != iam.SchemeGroupVersion.Group || b.RoleRef.Kind != "GlobalRole" {
			continue
		}
		g.subjects = append(g.subjects, b.Subjects...)
	}
	for _, g := range global {
		if len(g.subjects) > 0 {
			a.global = append(a.global, *g)
		}
	}
	active := map[string]metav1.ObjectMeta{}
	for i := range tenants {
		if live(tenants[i].ObjectMeta) {
			active[tenants[i].Name] = tenants[i].ObjectMeta
		}
	}
	roles := map[string]map[string]*grant{}
	for i := range tr {
		role := &tr[i]
		t, ok := active[role.Labels[iam.TenantReferenceLabel]]
		if !ok || !validOwner(role.ObjectMeta, t, true) {
			continue
		}
		if roles[t.Name] == nil {
			roles[t.Name] = map[string]*grant{}
		}
		roles[t.Name][role.Name] = compileRole(ctx, role.ObjectMeta, role.Rules)
	}
	for i := range tb {
		b := &tb[i]
		t, ok := active[b.Labels[iam.TenantReferenceLabel]]
		if !ok || b.Labels[iam.ProjectReferenceLabel] != "" || !validOwner(b.ObjectMeta, t, false) || b.RoleRef.APIGroup != iam.SchemeGroupVersion.Group || b.RoleRef.Kind != "TenantRole" {
			continue
		}
		g, ok := roles[t.Name][b.RoleRef.Name]
		if !ok {
			continue
		}
		g.subjects = append(g.subjects, b.Subjects...)
	}
	for name, byRole := range roles {
		for _, g := range byRole {
			if len(g.subjects) > 0 {
				a.tenants[name] = append(a.tenants[name], *g)
			}
		}
	}
	return a
}

// Preserve the field names and empty attributes in Nexus's Rego input.
// Missing fields have different semantics from explicitly empty strings.
func topologyInput(tenant string) map[string]any {
	return map[string]any{
		"Verb": "get", "APIGroup": tenantapi.SchemeGroupVersion.Group, "APIVersion": "",
		"Resource": "tenants", "Subresource": "topology", "Name": tenant, "Tenant": tenant,
		"ResourceRequest": true, "KubernetesRequest": false, "ResourceScope": "Tenant",
		"Path": "", "Service": "", "Project": "", "Fleet": "", "Cluster": "", "Namespace": "",
		"HarborCluster": "", "HarborProject": "", "CICDNamespace": "",
	}
}

// Only prune when OPA proves the query cannot succeed for ANY user.
// Residual expressions and evaluation errors require the original full check.
func (g grant) mayAllow(ctx context.Context, tenant string, global bool) bool {
	if g.query == nil {
		return false
	}
	if g.partial == nil {
		return true
	}
	input := topologyInput(tenant)
	possible := func() bool {
		pq, err := g.partial.Partial(ctx, rego.EvalInput(input), rego.EvalUnknowns([]string{"input.User"}))
		return err != nil || len(pq.Queries) != 0
	}
	if possible() {
		return true
	}
	if !global {
		return false
	}
	input["ResourceScope"], input["Tenant"] = "Global", ""
	return possible()
}

func regoAllows(ctx context.Context, q *rego.PreparedEvalQuery, u *iam.User, tenant string, global bool) bool {
	input := topologyInput(tenant)
	input["User"] = map[string]any{"Name": u.Name, "UID": string(u.UID), "Groups": u.Spec.Groups, "Extra": nil}
	eval := func() bool {
		rs, err := q.Eval(ctx, rego.EvalInput(input))
		return err == nil && len(rs) > 0 && len(rs[0].Expressions) > 0 && rs[0].Expressions[0].Value == true
	}
	if eval() {
		return true
	}
	if !global {
		return false
	}
	input["ResourceScope"] = "Global"
	input["Tenant"] = ""
	return eval()
}

func (a *topologyAccess) allows(ctx context.Context, t string, u *iam.User) bool {
	for i, grants := range [][]grant{a.global, a.tenants[t]} {
		for _, g := range grants {
			if !matchesSubjects(g.subjects, u) {
				continue
			}
			if allowsTopology(g.rules, t) || g.query != nil && regoAllows(ctx, g.query, u, t, i == 0) {
				return true
			}
		}
	}
	return false
}
