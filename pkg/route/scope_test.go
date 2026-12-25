package route

import (
	"testing"

	"github.com/kubesphere/notification-manager/pkg/internal"
	"github.com/kubesphere/notification-manager/pkg/internal/webhook"
)

func TestScopedRouter(t *testing.T) {
	key := "notification-manager/type/scope/tenant/a"
	scoped := &webhook.Receiver{Common: &internal.Common{TenantID: key, Hash: "scope"}}
	other := &webhook.Receiver{Common: &internal.Common{TenantID: "user", Hash: "user"}}
	for _, tc := range []struct {
		policy        string
		allowed, auto bool
		want          int
	}{
		{"All", true, true, 2},
		{"All", false, true, 1},
		{RouterFirst, true, false, 1},
		{RouterFirst, false, true, 1},
		{RouterOnly, true, false, 1},
		{RouterOnly, false, false, 0},
	} {
		called := false
		got := matchReceivers(tc.policy, []internal.Receiver{scoped, scoped}, map[string]bool{key: tc.allowed}, func() []internal.Receiver {
			called = true
			if tc.allowed {
				return []internal.Receiver{scoped, other}
			}
			return []internal.Receiver{other}
		})
		if called != tc.auto || len(got) != tc.want {
			t.Errorf("%+v got %d auto=%v", tc, len(got), called)
		}
		for _, r := range got {
			if !tc.allowed && r == scoped {
				t.Fatal("scope bypass")
			}
		}
	}
}
