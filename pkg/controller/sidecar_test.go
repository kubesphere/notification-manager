package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/go-kit/kit/log"
	"github.com/kubesphere/notification-manager/pkg/internal/email"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubesphere/notification-manager/apis/v2beta2"
	"github.com/kubesphere/notification-manager/pkg/constants"
	"github.com/kubesphere/notification-manager/pkg/internal"
	"github.com/kubesphere/notification-manager/pkg/template"
)

func testController(t *testing.T) *Controller {
	c := &Controller{logger: log.NewNopLogger(), nmAdd: true, tenantKey: "user", receivers: map[string]map[string]internal.Receiver{},
		globalReceiverSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"type": "global"}},
		tenantReceiverSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"type": "tenant"}},
		ch:                     make(chan *task)}
	go func() {
		for task := range c.ch {
			task.run(task)
		}
	}()
	t.Cleanup(func() { close(c.ch) })
	return c
}

func webhookReceiver(name string, labels map[string]string) *v2beta2.Receiver {
	url := "http://example.invalid"
	return &v2beta2.Receiver{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, ResourceVersion: "1"}, Spec: v2beta2.ReceiverSpec{Webhook: &v2beta2.WebhookReceiver{URL: &url}}}
}

func applyReceiver(c *Controller, r *v2beta2.Receiver, op string) {
	c.receiverChanged(&task{op: op, obj: r, done: make(chan interface{})})
}

func TestScopeLifecycle(t *testing.T) {
	c := testController(t)
	r := webhookReceiver("ops", map[string]string{"type": "scope", "scope": "tenant", "scope-id": "a"})
	r.Spec.Email = &v2beta2.EmailReceiver{To: []string{"ops@example.com"}}
	applyReceiver(c, r, opAdd)
	applyReceiver(c, r, opUpdate)
	if len(c.receivers[scopeKey("tenant", "a")]) != 2 || c.scopeCount.Load() != 2 {
		t.Fatal("reload must preserve both channels exactly once")
	}
	r = r.DeepCopy()
	r.ResourceVersion = "2"
	r.Labels["scope"] = "project"
	applyReceiver(c, r, opUpdate)
	if len(c.receivers[scopeKey("tenant", "a")]) != 0 || len(c.receivers[scopeKey("project", "a")]) != 2 {
		t.Fatal("stale scope after move")
	}
	r = r.DeepCopy()
	r.ResourceVersion = "3"
	delete(r.Labels, "scope-id")
	applyReceiver(c, r, opUpdate)
	if len(c.receivers) != 0 || c.scopeCount.Load() != 0 {
		t.Fatal("invalid scope retained")
	}
	r = r.DeepCopy()
	r.ResourceVersion = "4"
	r.Labels["scope-id"] = "b"
	applyReceiver(c, r, opUpdate)
	applyReceiver(c, r, opDel)
	if len(c.receivers) != 0 || c.scopeCount.Load() != 0 {
		t.Fatal("stale scope after delete")
	}
	c.tenantReceiverSelector.MatchLabels = map[string]string{"type": "scope"}
	r.Labels["user"] = "foo"
	if c.receiverID(r.Labels) != "" {
		t.Fatal("ambiguous classification")
	}
}

func TestSidecarRouting(t *testing.T) {
	c := testController(t)
	c.tenantSidecar.Store(&v2beta2.Sidecar{Type: "nexus"})
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a template.Alert
		if r.Method != "GET" || r.URL.Query().Get("cluster") != "east" ||
			r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&a) != nil ||
			a.Annotations["summary"] != "hello" || r.URL.Query().Get("namespace") != a.Labels["namespace"] {
			t.Error("invalid sidecar request")
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/api/v2/scopes":
			calls.Add(1)
			switch a.Labels["source"] {
			case "a":
				w.Write([]byte(`{"tenant":["a","a","b"]}`))
			case "b":
				w.Write([]byte(`{"project":["a"]}`))
			case "bad":
				w.Write([]byte(`{"tenant":["a","bad/id"]}`))
			default:
				w.WriteHeader(404)
			}
		case "/api/v2/tenant":
			w.Write([]byte(`["a","notification-manager/type/scope/tenant/b"]`))
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c.sidecarURL = server.URL + "/api/v2"
	ctx := context.Background()
	a := &template.Alert{Labels: template.KV{"cluster": "east", "namespace": "ns"}, Annotations: template.KV{"summary": "hello"}}
	if len(c.ScopeKeys(ctx, a)) != 0 || calls.Load() != 0 {
		t.Fatal("queried scopes without receivers")
	}
	for name, labels := range map[string]map[string]string{
		"global": {"type": "global"}, "user": {"type": "tenant", "user": "a"},
		"ta": {"type": "scope", "scope": "tenant", "scope-id": "a"},
		"tb": {"type": "scope", "scope": "tenant", "scope-id": "b"},
		"pa": {"type": "scope", "scope": "project", "scope-id": "a"},
	} {
		applyReceiver(c, webhookReceiver(name, labels), opAdd)
	}
	for _, tc := range []struct {
		source string
		want   []string
	}{
		{"a", []string{"global", "ta", "tb", "user"}}, {"b", []string{"global", "pa", "user"}},
		{"legacy", []string{"global", "user"}}, {"bad", []string{"global", "user"}},
	} {
		a.Labels["source"] = tc.source
		if tc.source == "legacy" {
			delete(a.Labels, "namespace")
		}
		keys := c.ScopeKeys(ctx, a)
		var got []string
		for _, r := range c.AutomaticReceivers(ctx, a, keys) {
			got = append(got, r.GetName())
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v want %v", tc.source, got, tc.want)
		}
	}
	c.tenantSidecar.Store(nil)
	a.Labels[constants.RuleLevel] = constants.RuleLevelNamespace
	a.Labels[constants.Namespace] = "a"
	if got := c.AutomaticReceivers(ctx, a, nil); len(got) != 2 {
		t.Fatalf("namespace fallback: %v", got)
	}
}

func TestScopeVerificationAndInvalidExtensions(t *testing.T) {
	c := testController(t)
	r := webhookReceiver("test", map[string]string{"type": "scope", "scope": "tenant", "scope-id": "x"})
	if got, err := c.GenerateReceivers(r, nil); err != nil || len(got) != 1 {
		t.Fatalf("scope verification: %v %v", got, err)
	}
	applyReceiver(c, r, opAdd)
	for _, raw := range []string{"null", "[]", "{", `{"x":null}`, `{"x":1}`} {
		r.Annotations = map[string]string{externalLabels: raw}
		r.ResourceVersion = "2"
		if _, err := c.GenerateReceivers(r, nil); err == nil {
			t.Errorf("accepted %s", raw)
		}
		applyReceiver(c, r, opUpdate)
		if len(c.receivers) != 0 {
			t.Error("invalid extension retained old receiver")
		}
	}
}

type silenceCache struct {
	cache.Cache
	selector labels.Selector
}

func (s *silenceCache) List(_ context.Context, _ client.ObjectList, opts ...client.ListOption) error {
	s.selector = (&client.ListOptions{}).ApplyOptions(opts).LabelSelector
	return nil
}

func TestScopeConfigAndSilenceIsolation(t *testing.T) {
	c := testController(t)
	id := scopeKey("tenant", "a")
	obj := webhookReceiver("ops", map[string]string{"type": "scope", "scope": "tenant", "scope-id": "a"})
	obj.Spec.Email = &v2beta2.EmailReceiver{To: []string{"ops@example.com"}}
	r := email.NewReceiver(id, obj).(*email.Receiver)
	configs := map[string]map[string]internal.Config{
		"a":           {"email/tenant": &email.Config{Common: &internal.Common{Name: "tenant"}}},
		defaultConfig: {"email/default": &email.Config{Common: &internal.Common{Name: "default"}}},
	}
	if !getMatchedConfig(r, configs) || r.Config == nil || r.Config.Name != "default" {
		t.Fatal("scope must use default config")
	}
	silences := &silenceCache{}
	c.cache = silences
	if _, err := c.GetActiveSilences(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if !silences.selector.Matches(labels.Set(obj.Labels)) ||
		silences.selector.Matches(labels.Set{"type": "tenant", "user": "a"}) ||
		silences.selector.Matches(labels.Set{"type": "scope", "scope": "project", "scope-id": "a"}) {
		t.Fatalf("wrong selector: %v", silences.selector)
	}
}

func TestKubeSphereNamespaceRouting(t *testing.T) {
	c := testController(t)
	c.tenantSidecar.Store(&v2beta2.Sidecar{Type: "kubesphere"})
	applyReceiver(c, webhookReceiver("global", map[string]string{"type": "global"}), opAdd)
	applyReceiver(c, webhookReceiver("alice", map[string]string{"type": "tenant", "user": "alice"}), opAdd)
	applyReceiver(c, webhookReceiver("scope", map[string]string{"type": "scope", "scope": "tenant", "scope-id": "a"}), opAdd)
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v2/tenant" || r.URL.Query().Get("namespace") != "app" {
			t.Errorf("unexpected lookup %s", r.URL)
		}
		w.Write([]byte(`["alice"]`))
	}))
	defer server.Close()
	c.sidecarURL = server.URL + "/api/v2"
	ctx := context.Background()
	for _, tc := range []struct {
		level, ns string
		want      int
	}{
		{"cluster", "app", 1}, {"global", "app", 1}, {"", "app", 1}, {"namespace", "", 1}, {"namespace", "app", 2},
	} {
		a := &template.Alert{Labels: template.KV{"rule_level": tc.level, "namespace": tc.ns}}
		got := c.AutomaticReceivers(ctx, a, c.ScopeKeys(ctx, a))
		if len(got) != tc.want || (len(got) == 1 && got[0].GetName() != "global") {
			t.Errorf("level %q ns %q: %v", tc.level, tc.ns, got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected only one namespace lookup, got %d", calls.Load())
	}
}
