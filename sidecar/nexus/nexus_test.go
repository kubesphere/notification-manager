package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	iam "kubesphere.io/kubesphere-nexus/api/iam/v1alpha1"
	inv "kubesphere.io/kubesphere-nexus/api/inventory/v1alpha1"
	tenantapi "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

const nodePolicy = `{"metadata":{"generation":2},"spec":{"tenantRef":"a","subjects":[{"kind":"Group","apiGroup":"iam.nexus.kubesphere.io","name":"ops"}],"bindings":[{"name":"node","serviceRef":"container-service","resources":[{"kind":"ResourceNode","apiGroup":"tenant.nexus.kubesphere.io","name":"root"}]}]},"status":{"observedGeneration":2,"bindings":[{"name":"node","serviceRef":"container-service","conditions":[{"type":"Resolved","status":"True","observedGeneration":2}],"resources":[{"resourceRef":{"apiGroup":"inventory.nexus.kubesphere.io","kind":"ClusterProjection","name":"local"},"sources":[{"kind":"ResourceNode","apiGroup":"tenant.nexus.kubesphere.io","name":"root"}]}]}]}}`

func TestResourceNode(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		want     bool
	}{
		{"", "", true}, {`"generation":2`, `"generation":3`, false}, {`"True"`, `"False"`, false}, {`"observedGeneration":2`, `"observedGeneration":1`, false}, {`"root"`, `"other"`, false}, {`"container-service"`, `"other"`, false}, {"ClusterProjection", "NamespaceProjection", false},
	} {
		var p iam.Policy
		if err := json.Unmarshal([]byte(strings.Replace(nodePolicy, tc.from, tc.to, 1)), &p); err != nil {
			t.Fatal(err)
		}
		if grantedClusters(&p)["local"] != tc.want {
			t.Errorf("unexpected grant for %+v", tc)
		}
	}
}

func check(t *testing.T, h http.Handler, path, body string, status int, want string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/v2/"+path, strings.NewReader(body)))
	if w.Code != status || (want != "" && strings.TrimSpace(w.Body.String()) != want) {
		t.Errorf("%s %s: got %d %s, want %d %s", path, body, w.Code, w.Body.String(), status, want)
	}
}
func decode[T any](t *testing.T, raw string) *T {
	t.Helper()
	var obj T
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatal(err)
	}
	return &obj
}

func TestIndexedResolution(t *testing.T) {
	d, err := newInventory(&rest.Config{Host: "https://localhost"})
	if err != nil {
		t.Fatal(err)
	}
	h := handler(map[string]resolver{service: &containerResolver{data: d}})
	const body = `{"labels":{"source":"container-service","cluster":"host","fleet":"dev","namespace":"ignored","namespace_uid":"ignored","cluster_uid":"external"}}`
	check(t, h, "scopes", body, 503, "")
	d.synced = []cache.InformerSynced{func() bool { return true }}
	update := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c := decode[inv.ClusterProjection](t, `{"metadata":{"name":"local","uid":"projection"},"spec":{"name":"host","externalID":"external"}}`)
	c.Labels = map[string]string{inv.FleetLabelKey: "dev"}
	update(d.clusters.Add(c))
	other := c.DeepCopy()
	other.Name = "remote"
	other.Labels[inv.FleetLabelKey] = "another"
	update(d.clusters.Add(other))
	tenant := decode[tenantapi.Tenant](t, `{"metadata":{"name":"a","uid":"ta"},"status":{"serviceResourceTopology":[{"service":"container-service","topology":{"resources":[{"apiGroup":"inventory.nexus.kubesphere.io","kind":"FleetProjection","name":"dev","resources":[{"apiGroup":"inventory.nexus.kubesphere.io","kind":"ClusterProjection","name":"local"}]}]}}]}}`)
	update(d.tenants.Add(tenant))
	second := tenant.DeepCopy()
	second.Name = "b"
	second.UID = "tb"
	update(d.tenants.Add(second))
	check(t, h, "scopes", body, 200, `{"tenant":["ta","tb"]}`)
	check(t, h, "scopes?cluster=host", "", 200, "{}")
	check(t, h, "scopes?cluster=other", body, 400, "")
	check(t, h, "scopes", strings.Replace(body, "dev", "another", 1), 200, "{}")
	check(t, h, "scopes", strings.Replace(body, "external", "projection", 1), 200, "{}")
	check(t, h, "tenant", strings.Replace(body, service, "unknown", 1), 400, "")
	u := decode[iam.User](t, `{"metadata":{"name":"alice","uid":"ua"},"spec":{"groups":["ops"]},"status":{"state":"Active"}}`)
	update(d.users.Add(u))
	check(t, h, "tenant", body, 200, "[]")
	p := decode[iam.Policy](t, nodePolicy)
	p.Name = "node"
	update(d.policies.Add(p))
	check(t, h, "tenant", body, 200, "[]")
	group := decode[iam.Group](t, `{"metadata":{"name":"ops","uid":"g","labels":{"iam.nexus.kubesphere.io/tenant-ref":"a"}}}`)
	update(d.groups.Add(group))
	check(t, h, "tenant", body, 200, "[]")
	membership := decode[iam.TenantRoleBinding](t, `{"metadata":{"name":"membership","labels":{"iam.nexus.kubesphere.io/tenant-ref":"a"}},"subjects":[{"kind":"User","name":"alice"}]}`)
	update(d.tenantBindings.Add(membership))
	check(t, h, "tenant", body, 200, `["ua"]`)
	for _, input := range []string{
		strings.Replace(body, `"fleet":"dev",`, "", 1),
		strings.Replace(body, `"fleet":"dev"`, `"fleet":""`, 1),
	} {
		check(t, h, "scopes", input, 200, "{}")
		check(t, h, "tenant", input, 200, "[]")
	}
	t.Run("group eligibility", func(t *testing.T) {
		otherGroup := group.DeepCopy()
		otherGroup.Labels[iam.TenantReferenceLabel] = "b"
		update(d.groups.Update(otherGroup))
		check(t, h, "tenant", body, 200, "[]")
		update(d.groups.Update(group))
		for _, kind := range []string{"group", "project", "other tenant"} {
			b := membership.DeepCopy()
			switch kind {
			case "group":
				b.Subjects[0].Kind = "Group"
				b.Subjects[0].Name = "ops"
			case "project":
				b.Labels[iam.ProjectReferenceLabel] = "dev"
			case "other tenant":
				b.Labels[iam.TenantReferenceLabel] = "b"
			}
			update(d.tenantBindings.Update(b))
			check(t, h, "tenant", body, 200, "[]")
		}
		update(d.tenantBindings.Update(membership))
		scoped := group.DeepCopy()
		scoped.Labels[iam.ProjectReferenceLabel] = "dev"
		update(d.groups.Update(scoped))
		check(t, h, "tenant", body, 200, "[]")
		pr := decode[tenantapi.Project](t, `{"metadata":{"name":"dev","uid":"pr"},"spec":{"tenantRef":"a","members":["alice"]}}`)
		update(d.projects.Add(pr))
		check(t, h, "tenant", body, 200, `["ua"]`)
		scopedPolicy := p.DeepCopy()
		scopedPolicy.Labels = map[string]string{iam.ProjectReferenceLabel: "other"}
		update(d.policies.Update(scopedPolicy))
		check(t, h, "tenant", body, 200, "[]")
		update(d.policies.Update(p))
		removed := pr.DeepCopy()
		removed.Spec.Members = nil
		update(d.projects.Update(removed))
		check(t, h, "tenant", body, 200, "[]")
		manager := removed.DeepCopy()
		manager.Spec.Managers = []string{"alice"}
		update(d.projects.Update(manager))
		check(t, h, "tenant", body, 200, `["ua"]`)
		update(d.groups.Delete(scoped))
		check(t, h, "tenant", body, 200, "[]")
		update(d.groups.Add(group))
	})
	personal := strings.Replace(body, `"fleet"`, `"user_uid":"ua","fleet"`, 1)
	check(t, h, "tenant", personal, 200, `["ua"]`)
	check(t, h, "scopes", personal, 200, "{}")
	check(t, h, "tenant", strings.Replace(personal, `"ua"`, `""`, 1), 200, "[]")
	check(t, h, "tenant", strings.Replace(personal, `"ua"`, `"ub"`, 1), 200, "[]")
	disabled := u.DeepCopy()
	disabled.Status.State = "Disabled"
	update(d.users.Update(disabled))
	check(t, h, "tenant", body, 200, "[]")
	update(d.users.Update(u))
	update(d.policies.Delete(p))
	check(t, h, "tenant", body, 200, "[]")
	update(d.tenants.Delete(second))
	changed := tenant.DeepCopy()
	changed.Status.ServiceResourceTopology[0].Topology.Resources[0].Resources = nil
	update(d.tenants.Update(changed))
	check(t, h, "scopes", body, 200, "{}")
	duplicate := other.DeepCopy()
	duplicate.Labels[inv.FleetLabelKey] = "dev"
	update(d.clusters.Update(duplicate))
	check(t, h, "scopes", body, 503, "")
}
