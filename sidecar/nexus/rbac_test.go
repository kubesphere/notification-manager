package main

import (
	"context"
	"testing"

	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	iam "kubesphere.io/kubesphere-nexus/api/iam/v1alpha1"
	tenantapi "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

func TestTopologyRules(t *testing.T) {
	for _, tc := range []struct {
		verb, group, resource, name string
		want                        bool
	}{
		{"get", "tenant.nexus.kubesphere.io", "tenants/topology", "a", true},
		{"*", "*", "*", "", true},
		{"get", "*", "*/topology", "", true},
		{"list", "*", "tenants/topology", "", false},
		{"get", "iam.nexus.kubesphere.io", "*", "", false},
		{"get", "*", "tenants/*", "", false},
		{"get", "*", "tenants", "", false},
		{"get", "*", "*", "b", false},
		{"get", "*", "*", "*", false},
	} {
		rule := rbac.PolicyRule{Verbs: []string{tc.verb}, APIGroups: []string{tc.group}, Resources: []string{tc.resource}}
		if tc.name != "" {
			rule.ResourceNames = []string{tc.name}
		}
		if allowsTopology([]rbac.PolicyRule{rule}, "a") != tc.want {
			t.Errorf("unexpected result: %+v", tc)
		}
	}
}

func TestTenantTopology(t *testing.T) {
	ctx := context.Background()
	tenants := []tenantapi.Tenant{{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "current"}}, {ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "other"}}}
	owner := metav1.OwnerReference{APIVersion: tenantapi.SchemeGroupVersion.String(), Kind: "Tenant", Name: "a", UID: "current"}
	role := iam.TenantRole{ObjectMeta: metav1.ObjectMeta{Name: "reader", Labels: map[string]string{iam.TenantReferenceLabel: "a", iam.BuiltinRoleRefLabel: "admin"}, OwnerReferences: []metav1.OwnerReference{owner}}, Rules: []rbac.PolicyRule{{Verbs: []string{"get"}, APIGroups: []string{"*"}, Resources: []string{"tenants/topology"}}}}
	b := iam.TenantRoleBinding{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{iam.TenantReferenceLabel: "a"}, OwnerReferences: []metav1.OwnerReference{owner}}, RoleRef: rbac.RoleRef{Kind: "TenantRole", Name: "reader", APIGroup: iam.SchemeGroupVersion.Group}, Subjects: []rbac.Subject{{Kind: "Group", Name: "ops"}}}
	u := &iam.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", UID: "u"}}
	u.Spec.Groups = []string{"ops"}
	verify := func(r *iam.TenantRole, binding *iam.TenantRoleBinding, want bool) {
		t.Helper()
		access := buildAccess(ctx, tenants, nil, nil, []iam.TenantRole{*r}, []iam.TenantRoleBinding{*binding})
		if access.allows(ctx, "a", u) != want || access.allows(ctx, "b", u) {
			t.Fatal("unexpected tenant access")
		}
	}
	verify(&role, &b, true)
	for _, mutate := range []func(*iam.TenantRoleBinding){
		func(b *iam.TenantRoleBinding) { b.Labels[iam.ProjectReferenceLabel] = "project" },
		func(b *iam.TenantRoleBinding) { b.Labels[iam.TenantReferenceLabel] = "b" },
		func(b *iam.TenantRoleBinding) { b.OwnerReferences[0].UID = "stale" },
		func(b *iam.TenantRoleBinding) { b.OwnerReferences[0].Kind = "Project" },
		func(b *iam.TenantRoleBinding) { b.RoleRef.Kind = "GlobalRole" },
		func(b *iam.TenantRoleBinding) { b.RoleRef.APIGroup = "other" },
		func(b *iam.TenantRoleBinding) { b.Subjects[0].Name = "unknown" },
		func(b *iam.TenantRoleBinding) { b.DeletionTimestamp = &metav1.Time{} },
	} {
		other := b.DeepCopy()
		mutate(other)
		verify(&role, other, false)
	}
	stale := role.DeepCopy()
	stale.OwnerReferences = nil
	verify(stale, &b, false)
	stale.OwnerReferences = []metav1.OwnerReference{owner}
	stale.DeletionTimestamp = &metav1.Time{}
	verify(stale, &b, false)
	role.Rules = nil
	role.Annotations = map[string]string{iam.RoleTemplateRegoOverrideAnnotation: `package authz
 allow { input.User.Name=="alice"; input.ResourceScope=="Tenant"; input.Tenant=="a"; input.Subresource=="topology"; input.Path=="" }`}
	verify(&role, &b, true)
}

func TestGlobalTopologyRego(t *testing.T) {
	ctx := context.Background()
	role := iam.GlobalRole{ObjectMeta: metav1.ObjectMeta{Name: "ops", Annotations: map[string]string{iam.RoleTemplateRegoOverrideAnnotation: `package authz
 allow { input.User.UID=="u"; input.Tenant==""; input.ResourceScope=="Global"; input.Resource=="tenants"; input.Name=="a" }`}}}
	binding := iam.GlobalRoleBinding{RoleRef: rbac.RoleRef{APIGroup: iam.SchemeGroupVersion.Group, Kind: "GlobalRole", Name: "ops"}, Subjects: []rbac.Subject{{Name: "alice", Kind: "User"}}}
	u := &iam.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", UID: "u"}}
	access := buildAccess(ctx, nil, []iam.GlobalRole{role}, []iam.GlobalRoleBinding{binding}, nil, nil)
	if !access.allows(ctx, "a", u) || access.allows(ctx, "b", u) {
		t.Fatal("global Rego must retain the target tenant name")
	}
	u.Name = "bob"
	if access.allows(ctx, "a", u) {
		t.Fatal("unbound user matched")
	}
}
