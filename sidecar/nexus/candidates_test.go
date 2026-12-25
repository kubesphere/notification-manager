package main

import (
	"context"
	"fmt"
	"slices"
	"testing"

	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	iam "kubesphere.io/kubesphere-nexus/api/iam/v1alpha1"
	tenantapi "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

// Reference implementation: evaluate all bindings against every active user
// without candidate pruning, UID lookup or partial evaluation.
func scanViewers(ctx context.Context, d *inventory, tenants []tenantapi.Tenant, target string) ([]string, error) {
	roles := objects[iam.TenantRole](d.tenantRoles.List())
	bindings := objects[iam.TenantRoleBinding](d.tenantBindings.List())
	access := buildAccess(ctx, tenants, objects[iam.GlobalRole](d.globalRoles.List()), objects[iam.GlobalRoleBinding](d.globalBindings.List()), roles, bindings)
	users := map[string]bool{}
	for i := range tenants {
		members := tenantMembers(&tenants[i], bindings)
		for _, obj := range d.policies.List() {
			p := obj.(*iam.Policy)
			if p.Spec.TenantRef == tenants[i].Name && p.DeletionTimestamp == nil && grantedClusters(p)["local"] {
				if err := d.addPolicyUsers(p, members, users, nil); err != nil {
					return nil, err
				}
			}
		}
	}
	ids := map[string]bool{}
	for _, obj := range d.users.List() {
		u := obj.(*iam.User)
		if !live(u.ObjectMeta) || u.Status.State != iam.UserActive || target != "" && string(u.UID) != target {
			continue
		}
		for i := range tenants {
			if users[u.Name] || access.allows(ctx, tenants[i].Name, authenticated(u)) {
				ids[string(u.UID)] = true
				break
			}
		}
	}
	return sorted(ids), nil
}

type countedUsers struct {
	cache.Indexer
	lists, groups int
}

func (c *countedUsers) List() []any { c.lists++; return c.Indexer.List() }
func (c *countedUsers) ByIndex(key, value string) ([]any, error) {
	if key == byGroup {
		c.groups++
	}
	return c.Indexer.ByIndex(key, value)
}

func candidateFixture(t testing.TB, n int) (*inventory, []tenantapi.Tenant) {
	t.Helper()
	d, err := newInventory(&rest.Config{Host: "https://localhost"})
	if err != nil {
		t.Fatal(err)
	}
	tenants := []tenantapi.Tenant{{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "ta"}}, {ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "tb"}}}
	for i := 0; i < n; i++ {
		u := &iam.User{}
		u.Name = fmt.Sprintf("user%d", i)
		u.UID = types.UID(fmt.Sprintf("id%d", i))
		u.Status.State = iam.UserActive
		if i < 10 {
			u.Spec.Groups = []string{"ops"}
		}
		if err := d.users.Add(u); err != nil {
			t.Fatal(err)
		}
	}
	return d, tenants
}

func TestCandidateEquivalence(t *testing.T) {
	d, ts := candidateFixture(t, 14)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	role := &iam.GlobalRole{}
	role.Name = "reader"
	role.Annotations = map[string]string{}
	b := &iam.GlobalRoleBinding{}
	b.Name = "all"
	b.RoleRef = rbac.RoleRef{APIGroup: iam.SchemeGroupVersion.Group, Kind: "GlobalRole", Name: role.Name}
	b.Subjects = []rbac.Subject{{Kind: "Group", Name: authenticatedGroup}}
	must(d.globalBindings.Add(b))
	compare := func(t *testing.T, tenants []tenantapi.Tenant) {
		t.Helper()
		for _, target := range []string{"", "id0", "id1", "id5", "id9", "id10", "id12", "missing"} {
			expected, err := scanViewers(ctx, d, tenants, target)
			must(err)
			got, err := d.viewers(ctx, "local", tenants, target)
			must(err)
			if !slices.Equal(got, expected) {
				t.Fatalf("target %q got %v want %v", target, got, expected)
			}
		}
	}
	for _, tc := range []struct {
		name, expr string
		scan       bool
	}{
		{"unrelated", `input.Resource == "users"; input.User.Name == input.Name`, false},
		{"global", `input.ResourceScope == "Global"; input.Name == "b"; input.User.UID == "id10"`, true},
		{"tenant", `input.Tenant == "a"; input.User.Groups[_] == "ops"`, true},
		{"negation", `not input.User.Name == "user1"`, true},
		{"everyone", `input.Resource == "tenants"`, true},
		{"no access", `input.Verb == "delete"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := role.DeepCopy()
			r.Annotations[iam.RoleTemplateRegoOverrideAnnotation] = "package authz\ndefault allow = false\nallow { " + tc.expr + " }"
			must(d.globalRoles.Update(r))
			compare(t, ts)
			c := &countedUsers{Indexer: d.users}
			d.users = c
			defer func() { d.users = c.Indexer }()
			_, err := d.viewers(ctx, "local", ts, "")
			must(err)
			if (c.lists > 0) != tc.scan {
				t.Fatalf("unexpected list count %d", c.lists)
			}
			c.lists = 0
			_, err = d.viewers(ctx, "local", ts, "id1")
			must(err)
			if c.lists != 0 || c.groups != 0 {
				t.Fatal("personal lookup enumerated users")
			}
		})
	}
	role.Rules = []rbac.PolicyRule{{Verbs: []string{"get"}, APIGroups: []string{"*"}, Resources: []string{"tenants/topology"}, ResourceNames: []string{"b"}}}
	must(d.globalRoles.Update(role))
	b2 := b.DeepCopy()
	b2.Subjects = []rbac.Subject{{Kind: "Group", Name: "ops"}, {Kind: "User", Name: "user10", Namespace: "invalid"}}
	must(d.globalBindings.Update(b2))
	b3 := b.DeepCopy()
	b3.Name = "direct"
	b3.Subjects = []rbac.Subject{{Kind: "User", Name: "user10"}, {Kind: "User", Name: "user0"}}
	must(d.globalBindings.Add(b3))
	tr := &iam.TenantRole{}
	tr.Name = "local"
	tr.Labels = map[string]string{iam.TenantReferenceLabel: "a"}
	tr.Annotations = map[string]string{iam.RoleTemplateRegoOverrideAnnotation: `package authz
 allow { input.User.Name == "user1"; input.Tenant == "a" }`}
	must(d.tenantRoles.Add(tr))
	tb := &iam.TenantRoleBinding{}
	tb.Name = "members"
	tb.Labels = tr.Labels
	tb.RoleRef = rbac.RoleRef{APIGroup: iam.SchemeGroupVersion.Group, Kind: "TenantRole", Name: tr.Name}
	tb.Subjects = []rbac.Subject{{Kind: "Group", Name: "ops"}, {Kind: "User", Name: "user5"}}
	must(d.tenantBindings.Add(tb))
	group := &iam.Group{}
	group.Name = "ops"
	group.UID = "g"
	group.Labels = tr.Labels
	must(d.groups.Add(group))
	p := decode[iam.Policy](t, nodePolicy)
	p.Name = "policy"
	must(d.policies.Add(p))
	compare(t, ts[:1])
	compare(t, ts)
	c := &countedUsers{Indexer: d.users}
	d.users = c
	ids, err := d.viewers(ctx, "local", ts[:1], "id5")
	must(err)
	if !slices.Equal(ids, []string{"id5"}) || c.groups != 0 || c.lists != 0 {
		t.Fatal("expected targeted Policy group membership")
	}
	d.users = c.Indexer
	for _, name := range []string{"user1", "user5", "user9", "user10"} {
		obj, _, err := d.users.GetByKey(name)
		must(err)
		u := obj.(*iam.User).DeepCopy()
		switch name {
		case "user1":
			u.Spec.Groups = nil
		case "user5":
			u.Status.State = "Disabled"
		case "user9":
			now := metav1.Now()
			u.DeletionTimestamp = &now
		case "user10":
			u.UID = "new"
		}
		must(d.users.Update(u))
	}
	compare(t, ts)
	compare(t, ts[:1])
	must(d.globalBindings.Delete(b2))
	must(d.globalBindings.Delete(b3))
	must(d.tenantBindings.Delete(tb))
	compare(t, ts)
}

func BenchmarkViewers(b *testing.B) {
	d, ts := candidateFixture(b, 10000)
	role := &iam.GlobalRole{}
	role.Name = "authenticated"
	role.Annotations = map[string]string{iam.RoleTemplateRegoOverrideAnnotation: `package authz
 default allow = false
 allow { input.Resource=="users"; input.Name==input.User.Name }`}
	binding := &iam.GlobalRoleBinding{}
	binding.Name = "all"
	binding.RoleRef = rbac.RoleRef{Kind: "GlobalRole", APIGroup: iam.SchemeGroupVersion.Group, Name: role.Name}
	binding.Subjects = []rbac.Subject{{Kind: "Group", Name: authenticatedGroup}}
	ops := &iam.GlobalRole{}
	ops.Name = "reader"
	ops.Rules = []rbac.PolicyRule{{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}}}
	group := binding.DeepCopy()
	group.Name = "ops"
	group.RoleRef.Name = ops.Name
	group.Subjects[0].Name = "ops"
	for _, err := range []error{d.globalRoles.Add(role), d.globalRoles.Add(ops), d.globalBindings.Add(binding), d.globalBindings.Add(group)} {
		if err != nil {
			b.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, target string
		scan         bool
	}{{"scan", "", true}, {"indexed", "", false}, {"personal", "id1", false}} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				var ids []string
				var err error
				if tc.scan {
					ids, err = scanViewers(b.Context(), d, ts[:1], tc.target)
				} else {
					ids, err = d.viewers(b.Context(), "local", ts[:1], tc.target)
				}
				if err != nil || (tc.target == "" && len(ids) != 10) || (tc.target != "" && len(ids) != 1) {
					b.Fatal(ids, err)
				}
			}
		})
	}
}

func TestRegoPruningFallback(t *testing.T) {
	ctx := context.Background()
	d, ts := candidateFixture(t, 3)
	g := compileRole(ctx, metav1.ObjectMeta{Annotations: map[string]string{iam.RoleTemplateRegoOverrideAnnotation: `package authz
 allow { input.User.Name=="user1" }`}}, nil)
	g.subjects = []rbac.Subject{{Kind: "Group", Name: authenticatedGroup}}
	g.partial = nil
	ids := map[string]bool{}
	if err := d.addRoleUsers(ctx, ts[0].Name, []grant{*g}, false, ids); err != nil || !slices.Equal(sorted(ids), []string{"id1"}) {
		t.Fatal(ids, err)
	}
}

func TestConcurrentCandidates(t *testing.T) {
	d, ts := candidateFixture(t, 20)
	role := &iam.GlobalRole{}
	role.Name = "dynamic"
	role.Annotations = map[string]string{iam.RoleTemplateRegoOverrideAnnotation: `package authz
 allow { input.User.Name=="user2"; input.Name=="a" }`}
	b := &iam.GlobalRoleBinding{}
	b.Name = "binding"
	b.RoleRef = rbac.RoleRef{Kind: "GlobalRole", APIGroup: iam.SchemeGroupVersion.Group, Name: role.Name}
	b.Subjects = []rbac.Subject{{Kind: "Group", Name: "ops"}}
	if err := d.globalRoles.Add(role); err != nil {
		t.Fatal(err)
	}
	if err := d.globalBindings.Add(b); err != nil {
		t.Fatal(err)
	}
	_ = compileRole(t.Context(), role.ObjectMeta, nil)
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			ids, err := d.viewers(t.Context(), "local", ts, "")
			if err != nil || !slices.Equal(ids, []string{"id2"}) {
				t.Fatal(ids, err)
			}
		})
	}
}
