package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-kit/kit/log/level"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubesphere/notification-manager/pkg/constants"
	"github.com/kubesphere/notification-manager/pkg/internal"
	"github.com/kubesphere/notification-manager/pkg/template"
	"github.com/kubesphere/notification-manager/pkg/utils"
)

const scopePrefix = "notification-manager/type/scope/"

func IsScope(key string) bool { return strings.HasPrefix(key, scopePrefix) }

func scopeKey(kind, id string) string {
	if kind == "" || id == "" || len(validation.IsValidLabelValue(kind)) > 0 || len(validation.IsValidLabelValue(id)) > 0 {
		return ""
	}
	return scopePrefix + kind + "/" + id
}

func (c *Controller) receiverID(labels map[string]string) string {
	if labels["type"] != "scope" {
		return c.getTenantID(labels)
	}
	if c.isGlobal(labels) || c.isDefaultConfig(labels) {
		return ""
	}
	if c.tenantReceiverSelector != nil {
		for k, v := range c.tenantReceiverSelector.MatchLabels {
			if actual, ok := labels[k]; ok && actual == v {
				return ""
			}
		}
	}
	return scopeKey(labels["scope"], labels["scope-id"])
}

var localClient = &http.Client{
	Timeout: 5 * time.Second,
	// Never forward alert contents outside the local sidecar.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *Controller) querySidecar(ctx context.Context, endpoint string, a *template.Alert, result interface{}) error {
	url, err := utils.UrlWithParameters(c.sidecarURL+"/"+endpoint, map[string]string{
		constants.Cluster: a.Labels[constants.Cluster], constants.Namespace: a.Labels[constants.Namespace],
	})
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		Labels      template.KV `json:"labels,omitempty"`
		Annotations template.KV `json:"annotations,omitempty"`
	}{a.Labels, a.Annotations})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := localClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sidecar returned HTTP %d", resp.StatusCode)
	}
	const maxSize = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return err
	}
	if len(data) > maxSize {
		return fmt.Errorf("sidecar response exceeds %d bytes", maxSize)
	}
	return json.Unmarshal(data, result)
}

// ScopeKeys returns only verified, typed scope keys. An unavailable sidecar
// must not turn a Router's explicit selection into a scope grant.
func (c *Controller) ScopeKeys(ctx context.Context, a *template.Alert) map[string]bool {
	if sc := c.tenantSidecar.Load(); sc == nil || sc.Type == "kubesphere" || c.scopeCount.Load() == 0 {
		return nil
	}
	var scopes map[string][]string
	if err := c.querySidecar(ctx, "scopes", a, &scopes); err != nil {
		_ = level.Error(c.logger).Log("msg", "Scope lookup failed", "alert", a.ID, "err", err)
		return nil
	}
	keys := make(map[string]bool)
	for kind, ids := range scopes {
		for _, id := range ids {
			key := scopeKey(kind, id)
			if key == "" {
				_ = level.Error(c.logger).Log("msg", "Invalid scope response", "alert", a.ID)
				return nil
			}
			keys[key] = true
		}
	}
	return keys
}

func (c *Controller) AutomaticReceivers(ctx context.Context, a *template.Alert, scopes map[string]bool) []internal.Receiver {
	ids := []string{globalTenantID}
	for key := range scopes {
		ids = append(ids, key)
	}
	ns := a.Labels[constants.Namespace]
	if sc := c.tenantSidecar.Load(); sc != nil {
		// KubeSphere resolves namespace access only. Cluster alerts can also
		// carry a namespace label, which must not grant access to them.
		if sc.Type == "kubesphere" && (ns == "" || a.Labels[constants.RuleLevel] != constants.RuleLevelNamespace) {
			return c.receiversForIDs(ids)
		}
		var tenants []string
		if err := c.querySidecar(ctx, "tenant", a, &tenants); err != nil {
			_ = level.Error(c.logger).Log("msg", "Tenant lookup failed", "alert", a.ID, "err", err)
		} else {
			for _, id := range tenants {
				// A tenant label value cannot contain a slash. Reject internal keys.
				if id != "" && !strings.Contains(id, "/") {
					ids = append(ids, id)
				}
			}
		}
	} else if ns != "" && !strings.Contains(ns, "/") && a.Labels[constants.RuleLevel] == constants.RuleLevelNamespace {
		ids = append(ids, ns)
	}
	return c.receiversForIDs(ids)
}

// RcvsFromNs preserves the namespace-only entry point for existing callers.
// Scope routing requires a full alert and is handled by the route stage.
func (c *Controller) RcvsFromNs(cluster string, namespace *string) []internal.Receiver {
	if namespace == nil || *namespace == "" {
		return c.receiversForIDs([]string{globalTenantID})
	}
	a := &template.Alert{Labels: template.KV{
		constants.Cluster: cluster, constants.Namespace: *namespace, constants.RuleLevel: constants.RuleLevelNamespace,
	}}
	return c.AutomaticReceivers(context.Background(), a, nil)
}
