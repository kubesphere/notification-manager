package main

import (
	"slices"

	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	iam "kubesphere.io/kubesphere-nexus/api/iam/v1alpha1"
	inv "kubesphere.io/kubesphere-nexus/api/inventory/v1alpha1"
	svc "kubesphere.io/kubesphere-nexus/api/service/v1alpha1"
	tenant "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

func live(m metav1.ObjectMeta) bool {
	return m.Name != "" && m.UID != "" && m.DeletionTimestamp == nil
}

func matchesSubjects(subjects []rbac.Subject, u *iam.User) bool {
	for _, s := range subjects {
		if s.Namespace != "" || s.Name == "" {
			continue
		}
		switch s.Kind {
		case "User":
			if s.Name == u.Name && !iam.IsServiceAccountUsername(u.Name) {
				return true
			}
		case "Group":
			for _, g := range u.Spec.Groups {
				if g == s.Name {
					return true
				}
			}
		}
	}
	return false
}

func current(b iam.PolicyResolvedBinding, gen int64) bool {
	for _, c := range b.Conditions {
		if c.Type == "Resolved" {
			return c.Status == "True" && c.ObservedGeneration == gen
		}
	}
	return false
}

// Only the common resolved inventory represents ResourceNode expansion.
// Adapter status can retain removed resources during remote cleanup.
func grantedClusters(p *iam.Policy) map[string]bool {
	grants := map[string]bool{}
	add := func(ref svc.ResourceRef) {
		if ref.APIGroup == inv.SchemeGroupVersion.Group && ref.Kind == inv.ResourceKindClusterProjection && ref.Namespace == "" && ref.Name != "" {
			grants[ref.Name] = true
		}
	}
	for _, b := range p.Spec.Bindings {
		if b.ServiceRef != service {
			continue
		}
		nodes := map[svc.ResourceRef]bool{}
		for _, ref := range b.Resources {
			add(ref)
			if ref.APIGroup == tenant.SchemeGroupVersion.Group && ref.Kind == tenant.ResourceKindResourceNode && ref.Name != "" && ref.Namespace == "" {
				nodes[ref] = true
			}
		}
		gen := p.Generation
		if len(nodes) == 0 || gen <= 0 || p.Status.ObservedGeneration != gen {
			continue
		}
		for _, rb := range p.Status.Bindings {
			if rb.Name != b.Name || rb.ServiceRef != service || !current(rb, gen) {
				continue
			}
			for _, target := range rb.Resources {
				for _, src := range target.Sources {
					if nodes[src] {
						add(target.ResourceRef)
						break
					}
				}
			}
		}
	}
	return grants
}

// Only direct tenant bindings establish eligibility for a Policy group.
// A project binding or membership in another group cannot establish it.
func tenantMembers(t *tenant.Tenant, bindings []iam.TenantRoleBinding) map[string]bool {
	members := map[string]bool{}
	for i := range bindings {
		b := &bindings[i]
		if b.Labels[iam.ProjectReferenceLabel] != "" || !validOwner(b.ObjectMeta, t.ObjectMeta, false) {
			continue
		}
		for _, s := range b.Subjects {
			if s.Kind == rbac.UserKind && s.Namespace == "" {
				members[s.Name] = true
			}
		}
	}
	return members
}

// Resolve each group in the context of its own Policy before combining
// grants for a shared cluster. Direct User grants are independent of groups.
func (d *inventory) addPolicyUsers(p *iam.Policy, members, users map[string]bool, target *iam.User) error {
	for _, s := range p.Spec.Subjects {
		if s.Namespace != "" || s.Name == "" {
			continue
		}
		if s.Kind == rbac.UserKind && !iam.IsServiceAccountUsername(s.Name) {
			if target == nil || target.Name == s.Name {
				users[s.Name] = true
			}
			continue
		}
		if s.Kind != rbac.GroupKind || s.APIGroup != iam.SchemeGroupVersion.Group || len(validation.IsDNS1123Subdomain(s.Name)) != 0 {
			continue
		}
		if target != nil && (!members[target.Name] || !slices.Contains(target.Spec.Groups, s.Name)) {
			continue
		}
		obj, found, err := d.groups.GetByKey(s.Name)
		if err != nil {
			return unavailable
		}
		if !found {
			continue
		}
		g := obj.(*iam.Group)
		if !live(g.ObjectMeta) || g.Labels[iam.TenantReferenceLabel] != p.Spec.TenantRef {
			continue
		}
		project := g.Labels[iam.ProjectReferenceLabel]
		if scope := p.Labels[iam.ProjectReferenceLabel]; scope != "" && scope != project {
			continue
		}
		var projectMembers map[string]bool
		if project != "" {
			obj, found, err := d.projects.GetByKey(project)
			if err != nil {
				return unavailable
			}
			if !found {
				continue
			}
			pr := obj.(*tenant.Project)
			if !live(pr.ObjectMeta) || pr.Spec.TenantRef != p.Spec.TenantRef {
				continue
			}
			if target != nil {
				if slices.Contains(pr.Spec.Members, target.Name) || slices.Contains(pr.Spec.Managers, target.Name) {
					users[target.Name] = true
				}
				continue
			}
			projectMembers = map[string]bool{}
			for _, name := range pr.Spec.Members {
				projectMembers[name] = true
			}
			for _, name := range pr.Spec.Managers {
				projectMembers[name] = true
			}
		}
		if target != nil {
			users[target.Name] = true
			continue
		}
		items, err := d.users.ByIndex(byGroup, s.Name)
		if err != nil {
			return unavailable
		}
		for _, item := range items {
			name := item.(*iam.User).Name
			if members[name] && (projectMembers == nil || projectMembers[name]) {
				users[name] = true
			}
		}
	}
	return nil
}
