package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"time"

	inv "kubesphere.io/kubesphere-nexus/api/inventory/v1alpha1"
	tenantapi "kubesphere.io/kubesphere-nexus/api/tenant/v1alpha1"
)

const service = "container-service"

type alert struct {
	Labels      map[string]string
	Annotations map[string]string
}
type result struct {
	Scopes map[string][]string
	Users  []string
}
type resolver interface {
	Resolve(context.Context, alert, bool) (result, error)
}

type containerResolver struct {
	data *inventory
}

var unavailable = errors.New("Nexus inventory unavailable")

func sorted[T any](set map[string]T) []string {
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (r *containerResolver) Resolve(ctx context.Context, a alert, scopes bool) (result, error) {
	out := result{Scopes: map[string][]string{}, Users: []string{}}
	l := a.Labels
	fleet := l["fleet"]
	if fleet == "" {
		return out, nil
	}
	if l["cluster"] == "" {
		return out, errors.New("invalid cluster")
	}
	d := r.data
	if !d.ready() {
		return out, unavailable
	}
	matches, err := d.clusters.ByIndex(byCluster, clusterKey(fleet, l["cluster"]))
	if err != nil || len(matches) > 1 {
		return out, unavailable
	}
	if len(matches) == 0 {
		return out, nil
	}
	c := matches[0].(*inv.ClusterProjection)
	if uid := l["cluster_uid"]; uid != "" && uid != c.Spec.ExternalID {
		return out, nil
	}
	target, personal := l["user_uid"]
	if personal && (scopes || target == "") {
		return out, nil
	}
	items, err := d.tenants.ByIndex(byProjection, c.Name)
	if err != nil {
		return out, unavailable
	}
	if len(items) == 0 {
		return out, nil
	}
	if scopes {
		ids := map[string]bool{}
		for _, item := range items {
			ids[string(item.(*tenantapi.Tenant).UID)] = true
		}
		out.Scopes["tenant"] = sorted(ids)
		return out, nil
	}
	out.Users, err = d.viewers(ctx, c.Name, objects[tenantapi.Tenant](items), target)
	return out, err
}

func readAlert(req *http.Request) (alert, error) {
	var a alert
	q, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return a, err
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return a, err
	}
	if len(body) == 0 {
		a.Labels = map[string]string{"source": service}
	} else {
		// Reject null values as well as non-strings, especially for routing keys.
		var payload struct{ Labels, Annotations map[string]*string }
		if err = json.Unmarshal(body, &payload); err != nil {
			return a, err
		}
		a.Labels = map[string]string{}
		a.Annotations = map[string]string{}
		for _, pair := range []struct {
			src map[string]*string
			dst map[string]string
		}{{payload.Labels, a.Labels}, {payload.Annotations, a.Annotations}} {
			for k, v := range pair.src {
				if v == nil {
					return a, errors.New("null field")
				}
				pair.dst[k] = *v
			}
		}
	}
	if values, ok := q["cluster"]; ok {
		if v, exists := a.Labels["cluster"]; len(values) != 1 || (exists && v != values[0]) {
			return a, errors.New("conflicting cluster query")
		}
		a.Labels["cluster"] = values[0]
	}
	return a, nil
}

func handler(resolvers map[string]resolver) http.Handler {
	mux := http.NewServeMux()
	lookup := func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(405)
			return
		}
		req.Body = http.MaxBytesReader(w, req.Body, 1<<20)
		a, err := readAlert(req)
		r := resolvers[a.Labels["source"]]
		if err != nil || r == nil {
			log.Print("invalid alert or unknown source")
			http.Error(w, "invalid alert or unknown source", 400)
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), 4*time.Second)
		defer cancel()
		out, err := r.Resolve(ctx, a, req.URL.Path == "/api/v2/scopes")
		if err != nil {
			status := 400
			if errors.Is(err, unavailable) {
				status = 503
			}
			log.Print(err)
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if req.URL.Path == "/api/v2/scopes" {
			json.NewEncoder(w).Encode(out.Scopes)
		} else {
			json.NewEncoder(w).Encode(out.Users)
		}
	}
	mux.HandleFunc("/api/v2/scopes", lookup)
	mux.HandleFunc("/api/v2/tenant", lookup)
	return mux
}
