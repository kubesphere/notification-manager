package main

import (
	"context"
	"log"
	"slices"
	"sync/atomic"

	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	iam "kubesphere.io/kubesphere-nexus/api/iam/v1alpha1"
	inv "kubesphere.io/kubesphere-nexus/api/inventory/v1alpha1"
	svc "kubesphere.io/kubesphere-nexus/api/service/v1alpha1"
	tenantapi "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

const (
	byGroup            = "group"
	byUID              = "uid"
	authenticatedGroup = "system:authenticated"
	byCluster          = "fleet/cluster"
	byProjection       = "projection"
	byTenant           = "tenant"
)

type inventory struct {
	groups, projects                                         cache.Indexer
	clusters, tenants, users, policies                       cache.Indexer
	globalRoles, globalBindings, tenantRoles, tenantBindings cache.Indexer
	sources                                                  []cache.SharedIndexInformer
	synced                                                   []cache.InformerSynced
}

func clusterIndex(obj any) ([]string, error) {
	c := obj.(*inv.ClusterProjection)
	f := c.Labels[inv.FleetLabelKey]
	if !live(c.ObjectMeta) || f == "" || c.Spec.Name == "" {
		return nil, nil
	}
	return []string{clusterKey(f, c.Spec.Name)}, nil
}

func clusterKey(fleet, name string) string { return fleet + "\x00" + name }

// Match explicit ClusterProjection references only. A FleetProjection alone
// never grants all of its clusters in the Nexus tenant resource model.
func tenantIndex(obj any) ([]string, error) {
	t := obj.(*tenantapi.Tenant)
	if !live(t.ObjectMeta) {
		return nil, nil
	}
	var keys []string
	add := func(ref svc.ResourceRef) {
		if ref.APIGroup == inv.SchemeGroupVersion.Group && ref.Kind == inv.ResourceKindClusterProjection && ref.Name != "" && ref.Namespace == "" {
			keys = append(keys, ref.Name)
		}
	}
	for _, s := range t.Status.ServiceResourceTopology {
		if s.Service != service || s.Topology == nil {
			continue
		}
		for _, n := range s.Topology.Resources {
			add(n.ResourceRef)
			for _, ref := range n.Resources {
				add(ref)
			}
		}
	}
	return keys, nil
}

func ownerIndex(obj any) ([]string, error) {
	return []string{obj.(metav1.Object).GetLabels()[iam.TenantReferenceLabel]}, nil
}

func newInventory(cfg *rest.Config) (*inventory, error) {
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{iam.AddToScheme, tenantapi.AddToScheme, inv.AddToScheme} {
		if err := register(scheme); err != nil {
			return nil, err
		}
	}
	codecs := serializer.NewCodecFactory(scheme)
	data := &inventory{}
	owners := cache.Indexers{byTenant: ownerIndex}
	for _, s := range []struct {
		group    schema.GroupVersion
		resource string
		obj      runtime.Object
		indexes  cache.Indexers
		dest     *cache.Indexer
	}{
		{inv.SchemeGroupVersion, "clusterprojections", &inv.ClusterProjection{}, cache.Indexers{byCluster: clusterIndex}, &data.clusters},
		{tenantapi.SchemeGroupVersion, "tenants", &tenantapi.Tenant{}, cache.Indexers{byProjection: tenantIndex}, &data.tenants},
		{tenantapi.SchemeGroupVersion, "projects", &tenantapi.Project{}, nil, &data.projects},
		{iam.SchemeGroupVersion, "groups", &iam.Group{}, nil, &data.groups},
		{iam.SchemeGroupVersion, "users", &iam.User{}, cache.Indexers{
			byGroup: func(obj any) ([]string, error) { return obj.(*iam.User).Spec.Groups, nil },
			byUID:   func(obj any) ([]string, error) { return []string{string(obj.(*iam.User).UID)}, nil },
		}, &data.users},
		{iam.SchemeGroupVersion, "policies", &iam.Policy{}, cache.Indexers{byTenant: func(obj any) ([]string, error) { return []string{obj.(*iam.Policy).Spec.TenantRef}, nil }}, &data.policies},
		{iam.SchemeGroupVersion, "globalroles", &iam.GlobalRole{}, nil, &data.globalRoles},
		{iam.SchemeGroupVersion, "globalrolebindings", &iam.GlobalRoleBinding{}, nil, &data.globalBindings},
		{iam.SchemeGroupVersion, "tenantroles", &iam.TenantRole{}, owners, &data.tenantRoles},
		{iam.SchemeGroupVersion, "tenantrolebindings", &iam.TenantRoleBinding{}, owners, &data.tenantBindings},
	} {
		config := rest.CopyConfig(cfg)
		config.APIPath = "/apis"
		config.GroupVersion = &s.group
		config.NegotiatedSerializer = codecs.WithoutConversion()
		client, err := rest.RESTClientFor(config)
		if err != nil {
			return nil, err
		}
		lw := cache.NewListWatchFromClient(client, s.resource, "", fields.Everything())
		var failed atomic.Bool
		open := lw.WatchFuncWithContext
		lw.WatchFuncWithContext = func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			stream, err := open(ctx, opts)
			failed.Store(err != nil)
			return stream, err
		}
		src := cache.NewSharedIndexInformer(lw, s.obj, 0, s.indexes)
		if err := src.SetWatchErrorHandlerWithContext(func(_ context.Context, _ *cache.Reflector, err error) {
			failed.Store(true)
			log.Printf("watch %s failed: %v", s.resource, err)
		}); err != nil {
			return nil, err
		}
		if s.dest == &data.users {
			if err := src.SetTransform(func(obj any) (any, error) {
				// Do not keep credentials or unrelated profile data in the User store.
				u, ok := obj.(*iam.User)
				if !ok {
					return obj, nil
				}
				out := &iam.User{ObjectMeta: metav1.ObjectMeta{Name: u.Name, UID: u.UID, ResourceVersion: u.ResourceVersion, DeletionTimestamp: u.DeletionTimestamp}}
				out.Status.State = u.Status.State
				out.Spec.Groups = slices.Clone(u.Spec.Groups)
				return out, nil
			}); err != nil {
				return nil, err
			}
		}
		*s.dest = src.GetIndexer()
		data.sources = append(data.sources, src)
		data.synced = append(data.synced, func() bool { return src.HasSynced() && !failed.Load() && !src.IsStopped() })
	}
	return data, nil
}

func (d *inventory) start(ctx context.Context) {
	for _, src := range d.sources {
		go src.RunWithContext(ctx)
	}
}

func (d *inventory) ready() bool {
	for _, synced := range d.synced {
		if !synced() {
			return false
		}
	}
	return true
}

func objects[T any](items []any) []T {
	out := make([]T, 0, len(items))
	for _, obj := range items {
		out = append(out, *obj.(*T))
	}
	return out
}

func (d *inventory) viewers(ctx context.Context, projection string, tenants []tenantapi.Tenant, target string) ([]string, error) {
	if ctx.Err() != nil {
		return nil, unavailable
	}
	var personal *iam.User
	if target != "" {
		items, err := d.users.ByIndex(byUID, target)
		if err != nil || len(items) > 1 {
			return nil, unavailable
		}
		if len(items) == 0 || !activeUser(items[0].(*iam.User)) {
			return []string{}, nil
		}
		personal = items[0].(*iam.User)
	}
	var roles []iam.TenantRole
	var bindings []iam.TenantRoleBinding
	policyUsers := map[string]bool{}
	for i := range tenants {
		name := tenants[i].Name
		rs, err := d.tenantRoles.ByIndex(byTenant, name)
		if err != nil {
			return nil, unavailable
		}
		roles = append(roles, objects[iam.TenantRole](rs)...)
		bs, err := d.tenantBindings.ByIndex(byTenant, name)
		if err != nil {
			return nil, unavailable
		}
		tenantBindings := objects[iam.TenantRoleBinding](bs)
		bindings = append(bindings, tenantBindings...)
		members := tenantMembers(&tenants[i], tenantBindings)
		ps, err := d.policies.ByIndex(byTenant, name)
		if err != nil {
			return nil, unavailable
		}
		for _, obj := range ps {
			p := obj.(*iam.Policy)
			if p.DeletionTimestamp == nil && grantedClusters(p)[projection] {
				if err := d.addPolicyUsers(p, members, policyUsers, personal); err != nil {
					return nil, err
				}
			}
		}
	}
	access := buildAccess(ctx, tenants, objects[iam.GlobalRole](d.globalRoles.List()), objects[iam.GlobalRoleBinding](d.globalBindings.List()), roles, bindings)
	ids := map[string]bool{}
	if personal != nil {
		u := authenticated(personal)
		for i := range tenants {
			if policyUsers[u.Name] || access.allows(ctx, tenants[i].Name, u) {
				ids[target] = true
				break
			}
		}
	} else {
		for name := range policyUsers {
			if ctx.Err() != nil {
				return nil, unavailable
			}
			obj, found, err := d.users.GetByKey(name)
			if err != nil {
				return nil, unavailable
			}
			if found && activeUser(obj.(*iam.User)) {
				ids[string(obj.(*iam.User).UID)] = true
			}
		}
		for i := range tenants {
			name := tenants[i].Name
			if err := d.addRoleUsers(ctx, name, access.global, true, ids); err != nil {
				return nil, err
			}
			if err := d.addRoleUsers(ctx, name, access.tenants[name], false, ids); err != nil {
				return nil, err
			}
		}
	}
	if ctx.Err() != nil {
		return nil, unavailable
	}
	return sorted(ids), nil
}

func activeUser(u *iam.User) bool {
	return live(u.ObjectMeta) && u.Status.State == iam.UserActive
}

// Informer objects and their backing arrays are shared between requests.
func authenticated(user *iam.User) *iam.User {
	u := *user
	u.Spec.Groups = append(slices.Clip(u.Spec.Groups), authenticatedGroup)
	return &u
}

// Select candidates only after checking a role against the target tenant.
// Subjects of a role are alternatives, so a user needs at most one Rego check.
func (d *inventory) addRoleUsers(ctx context.Context, tenant string, grants []grant, global bool, ids map[string]bool) error {
	for _, g := range grants {
		if ctx.Err() != nil {
			return unavailable
		}
		allowed := allowsTopology(g.rules, tenant)
		if !allowed && !g.mayAllow(ctx, tenant, global) {
			continue
		}
		seen := map[string]bool{}
		for _, subject := range g.subjects {
			users, err := d.subjectUsers(subject)
			if err != nil {
				return unavailable
			}
			for _, obj := range users {
				if ctx.Err() != nil {
					return unavailable
				}
				u := obj.(*iam.User)
				uid := string(u.UID)
				if ids[uid] || seen[uid] || !activeUser(u) {
					continue
				}
				seen[uid] = true
				if allowed || regoAllows(ctx, g.query, authenticated(u), tenant, global) {
					ids[uid] = true
				}
			}
		}
	}
	return nil
}

// Mirror matchesSubjects using the same User and Group identity rules.
func (d *inventory) subjectUsers(s rbac.Subject) ([]any, error) {
	if s.Namespace != "" || s.Name == "" {
		return nil, nil
	}
	switch s.Kind {
	case rbac.UserKind:
		if iam.IsServiceAccountUsername(s.Name) {
			return nil, nil
		}
		obj, found, err := d.users.GetByKey(s.Name)
		if err != nil || !found {
			return nil, err
		}
		return []any{obj}, nil
	case rbac.GroupKind:
		if s.Name == authenticatedGroup {
			// This virtual group is not present in User.spec.groups.
			return d.users.List(), nil
		}
		return d.users.ByIndex(byGroup, s.Name)
	default:
		return nil, nil
	}
}
