package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
)

// Traefik polls one URL of the orchestrator (its "HTTP provider") and gets
// the complete routing configuration. It is computed from the database on
// every poll, so there is no second copy of the state (no files) that could
// drift from the truth.
//
// A route exists as long as the instance record exists, whatever its
// status. Whether a request may pass is decided per request by
// the gate, not by adding and removing routes.

// The types mirror the part of Traefik's dynamic configuration used here.
// The `json:"..."` tags give the field names Traefik expects.
type Dynamic struct {
	HTTP struct {
		Routers     map[string]Router     `json:"routers"`
		Services    map[string]Backend    `json:"services"`
		Middlewares map[string]Middleware `json:"middlewares"`
	} `json:"http"`
}

type Router struct {
	Rule        string    `json:"rule"`
	EntryPoints []string  `json:"entryPoints"`
	Middlewares []string  `json:"middlewares"`
	Service     string    `json:"service"`
	Priority    int       `json:"priority,omitempty"`
	TLS         *struct{} `json:"tls"`
}

type Backend struct {
	LoadBalancer struct {
		Servers []Server `json:"servers"`
	} `json:"loadBalancer"`
}

type Server struct {
	URL string `json:"url"`
}

type Middleware struct {
	ForwardAuth struct {
		Address             string   `json:"address"`
		TrustForwardHeader  bool     `json:"trustForwardHeader,omitempty"`
		AuthResponseHeaders []string `json:"authResponseHeaders,omitempty"`
	} `json:"forwardAuth"`
}

const (
	mwAuthentik = "orch-authentik" // check 1: who is this?
	mwGate      = "orch-gate"      // check 2: may they open this instance?
)

// BuildRoutes computes the configuration for the given instances.
func BuildRoutes(cfg Config, catalog *Catalog, instances []Instance) Dynamic {
	var d Dynamic
	d.HTTP.Routers = map[string]Router{}
	d.HTTP.Services = map[string]Backend{"orch-portal": backend(cfg.ExternalURL)}
	d.HTTP.Middlewares = map[string]Middleware{}

	var authentik Middleware
	authentik.ForwardAuth.Address = cfg.AuthentikForwardURL
	authentik.ForwardAuth.TrustForwardHeader = true
	// Traefik copies exactly these headers from Authentik's answer into the
	// request, replacing whatever the client sent under the same names.
	authentik.ForwardAuth.AuthResponseHeaders = TrustedHeaders
	d.HTTP.Middlewares[mwAuthentik] = authentik

	var gate Middleware
	gate.ForwardAuth.Address = cfg.InternalURL + "/authz"
	d.HTTP.Middlewares[mwGate] = gate

	route := func(rule string, middlewares []string, service string, priority int) Router {
		return Router{Rule: rule, EntryPoints: []string{"websecure"}, Middlewares: middlewares,
			Service: service, Priority: priority, TLS: &struct{}{}}
	}

	// The portal, behind sign-in.
	d.HTTP.Routers["orch-portal"] = route(host(cfg.PortalHost, cfg.Domain), []string{mwAuthentik}, "orch-portal", 0)
	// Any other host under the domain goes to the portal with the lowest
	// priority: it shows "nothing here", and it bridges the second or two
	// before Traefik has picked up the route of a brand-new instance.
	d.HTTP.Routers["orch-fallback"] = route("HostRegexp(`^[a-z0-9-]+\\."+regexp.QuoteMeta(cfg.Domain)+"$`)",
		[]string{mwAuthentik}, "orch-portal", 1)

	// One route per instance, guarded by both checks.
	for _, inst := range instances {
		app, ok := catalog.App(inst.App)
		if !ok {
			continue
		}
		key := "orch-inst-" + inst.Name
		d.HTTP.Routers[key] = route(host(inst.Name, cfg.Domain), []string{mwAuthentik, mwGate}, key, 0)
		d.HTTP.Services[key] = backend(fmt.Sprintf("http://%s:%d", ContainerName(inst.Name), app.Port))
	}
	return d
}

func host(label, domain string) string { return "Host(`" + label + "." + domain + "`)" }

func backend(url string) Backend {
	var b Backend
	b.LoadBalancer.Servers = []Server{{URL: url}}
	return b
}

type instanceLister interface {
	Instances(ctx context.Context) ([]Instance, error)
}

// RoutesHandler serves the configuration to Traefik.
func RoutesHandler(cfg Config, store instanceLister, catalog *Catalog, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		instances, err := store.Instances(r.Context())
		if err != nil {
			// An error makes Traefik keep the configuration it already has,
			// which is better than an empty one.
			log.Error("routes: cannot list instances", "error", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(BuildRoutes(cfg, catalog, instances))
	})
}
