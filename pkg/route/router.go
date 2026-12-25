package route

import (
	"context"

	"github.com/go-kit/kit/log"
	"github.com/go-kit/kit/log/level"
	"github.com/modern-go/reflect2"

	"github.com/kubesphere/notification-manager/apis/v2beta2"
	"github.com/kubesphere/notification-manager/pkg/controller"
	"github.com/kubesphere/notification-manager/pkg/internal"
	"github.com/kubesphere/notification-manager/pkg/stage"
	"github.com/kubesphere/notification-manager/pkg/template"
	"github.com/kubesphere/notification-manager/pkg/utils"
)

const (
	RouterFirst = "RouterFirst"
	RouterOnly  = "RouterOnly"
)

type routeStage struct {
	notifierCtl *controller.Controller
}

type packet struct {
	receiver internal.Receiver
	alerts   []*template.Alert
}

func NewStage(notifierCtl *controller.Controller) stage.Stage {
	return &routeStage{
		notifierCtl: notifierCtl,
	}
}

func (s *routeStage) Exec(ctx context.Context, l log.Logger, data interface{}) (context.Context, interface{}, error) {

	if reflect2.IsNil(data) {
		return ctx, nil, nil
	}

	input := data.([]*template.Alert)

	_ = level.Debug(l).Log("msg", "RouteStage: start", "seq", ctx.Value("seq"), "alert", len(input))

	routers, err := s.notifierCtl.GetActiveRouters(ctx)
	if err != nil {
		_ = level.Error(l).Log("msg", "RouteStage: get router failed", "error", "seq", ctx.Value("seq"), err.Error())
		return ctx, nil, err
	}

	m := make(map[string]*packet)
	policy := s.notifierCtl.GetRoutePolicy()
	for _, alert := range input {
		routed := s.rcvsFromRouter(alert, routers)
		scopes := s.notifierCtl.ScopeKeys(ctx, alert)
		rcvs := matchReceivers(policy, routed, scopes, func() []internal.Receiver {
			return s.notifierCtl.AutomaticReceivers(ctx, alert, scopes)
		})
		for _, rcv := range rcvs {
			hash := rcv.GetHash()
			if m[hash] == nil {
				m[hash] = &packet{receiver: rcv}
			}
			m[hash].alerts = append(m[hash].alerts, alert)
		}
	}

	if len(m) == 0 {
		return ctx, nil, nil
	}

	output := make(map[internal.Receiver][]*template.Alert)
	for _, p := range m {
		output[p.receiver] = p.alerts
	}

	return ctx, output, nil
}

func (s *routeStage) rcvsFromRouter(alert *template.Alert, routers []v2beta2.Router) []internal.Receiver {

	var rcvs []internal.Receiver
	for _, router := range routers {
		ok, _ := router.Spec.AlertSelector.Matches(alert.Labels)
		if !ok {
			continue
		}

		if len(router.Spec.Receivers.Name) > 0 || !utils.StringIsNil(router.Spec.Receivers.RegexName) {
			rcvs = append(rcvs, s.notifierCtl.RcvsFromName(router.Spec.Receivers.Name, router.Spec.Receivers.RegexName, router.Spec.Receivers.Type)...)
		}
		if router.Spec.Receivers.Selector != nil {
			rcvs = append(rcvs, s.notifierCtl.RcvsFromSelector(router.Spec.Receivers.Selector, router.Spec.Receivers.Type)...)
		}
		rcvs = append(rcvs, s.notifierCtl.RcvsFromTenant(router.Spec.Receivers.Channels)...)
	}

	return rcvs
}

func deduplication(rcvs []internal.Receiver) []internal.Receiver {

	m := make(map[string]internal.Receiver)
	for _, rcv := range rcvs {
		m[rcv.GetHash()] = rcv
	}

	var res []internal.Receiver
	for _, v := range m {
		res = append(res, v)
	}

	return res
}

// Check scoped Router candidates before deciding whether RouterFirst falls back.
func matchReceivers(policy string, routed []internal.Receiver, scopes map[string]bool, automatic func() []internal.Receiver) []internal.Receiver {
	var matches []internal.Receiver
	for _, r := range routed {
		if id := r.GetTenantID(); !controller.IsScope(id) || scopes[id] {
			matches = append(matches, r)
		}
	}
	if policy != RouterOnly && !(policy == RouterFirst && len(matches) > 0) {
		matches = append(matches, automatic()...)
	}
	return deduplication(matches)
}
