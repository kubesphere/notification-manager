package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-kit/kit/log"
	"github.com/kubesphere/notification-manager/apis/v2beta2"
	"github.com/kubesphere/notification-manager/pkg/controller"
	"github.com/kubesphere/notification-manager/pkg/internal"
	"github.com/kubesphere/notification-manager/pkg/template"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReceiverExtensions(t *testing.T) {
	obj := &v2beta2.Receiver{ObjectMeta: metav1.ObjectMeta{Name: "ops", Annotations: map[string]string{
		"notification.kubesphere.io/external-labels":      `{"fleet":"east","cluster":"default"}`,
		"notification.kubesphere.io/external-annotations": `{"description":"regional","summary":"fallback"}`,
		"ignored": "secret",
	}}, Spec: v2beta2.ReceiverSpec{Email: &v2beta2.EmailReceiver{}, Webhook: &v2beta2.WebhookReceiver{}}}
	input := &template.Data{Alerts: template.Alerts{
		&template.Alert{Labels: template.KV{"cluster": "a"}, Annotations: template.KV{"summary": "preserve"}},
		&template.Alert{},
	}}
	receivers := controller.NewReceivers("a", obj)
	if len(receivers) != 2 {
		t.Fatal("missing receivers")
	}
	for _, r := range receivers {
		data := input.Clone()
		(&notifyStage{}).addExtensionLabels(r.Clone(), data)
		if data.CommonLabels["fleet"] != "east" ||
			data.CommonAnnotations["description"] != "regional" ||
			data.Alerts[0].Labels["cluster"] != "a" ||
			data.Alerts[0].Annotations["summary"] != "preserve" ||
			data.Alerts[1].Annotations["summary"] != "fallback" ||
			data.Alerts[1].Labels["cluster"] != "default" ||
			data.Alerts[0].Annotations["ignored"] != "" {
			t.Errorf("invalid extensions for %s: %+v", r.GetType(), data)
		}
	}
	if len(input.Alerts[0].Labels) != 1 || len(input.Alerts[0].Annotations) != 1 {
		t.Fatal("mutated shared alert")
	}
}

func TestWebhookReceiverIsolation(t *testing.T) {
	delivered := make(chan template.Data, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d template.Data
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		delivered <- d
	}))
	defer srv.Close()
	input := &template.Data{Alerts: template.Alerts{&template.Alert{ID: "one", Labels: template.KV{"cluster": "a"}}}}
	batch := make(map[internal.Receiver][]*template.Data)
	for _, name := range []string{"east", "west"} {
		obj := &v2beta2.Receiver{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			"notification.kubesphere.io/external-labels":      `{"fleet":"` + name + `"}`,
			"notification.kubesphere.io/external-annotations": `{"region":"` + name + `"}`,
		}}, Spec: v2beta2.ReceiverSpec{Webhook: &v2beta2.WebhookReceiver{URL: &srv.URL}}}
		for _, r := range controller.NewReceivers("a", obj) {
			batch[r] = []*template.Data{input}
		}
	}
	_, history, err := NewStage(&controller.Controller{}).Exec(context.Background(), log.NewNopLogger(), batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 2 {
		t.Fatalf("got %d requests", len(delivered))
	}
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		d := <-delivered
		a := d.Alerts[0]
		name := a.Labels["receiver"]
		if a.Labels["fleet"] != name || a.Annotations["region"] != name || d.CommonLabels["fleet"] != name {
			t.Fatalf("mixed receiver data: %+v", a)
		}
		seen[name] = true
	}
	if !seen["east"] || !seen["west"] || history.(map[string]*template.Alert)["one"].Labels["fleet"] != "" {
		t.Fatal("receiver data leaked or missing")
	}
}
