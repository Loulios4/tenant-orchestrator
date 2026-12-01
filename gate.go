package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
)

// The gate answers the question Traefik asks before every request to an
// instance: may this request go through?
//
// Traefik calls it through its ForwardAuth middleware. A 2xx answer lets the
// request continue to the instance; any other answer, body included, goes to
// the user instead. So the gate both controls access (only the owner or a
// member of the owning group gets through, also when the address is typed
// in directly) and shows a waiting page while the instance is starting.
//
// The gate is on the path of every request, so it does very little: read
// headers, one indexed database lookup, a few comparisons. The application's
// traffic itself never passes through the orchestrator.

// instanceFinder is all the gate needs from the store. Depending on this
// small interface instead of the concrete Store lets the tests hand the
// gate a fake.
type instanceFinder interface {
	InstanceByName(ctx context.Context, name string) (Instance, error)
}

// Gate is an http.Handler for Traefik's ForwardAuth requests.
type Gate struct {
	Domain    string
	PortalURL string
	Store     instanceFinder
	Log       *slog.Logger
}

// Decision is the gate's answer: an HTTP status and the page to show.
type Decision struct {
	Status int
	Title  string
	Detail string
	Wait   bool // show the self-reloading waiting page
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d := g.decide(r)
	if d.Status == http.StatusOK {
		w.WriteHeader(http.StatusOK)
		return
	}
	if d.Wait {
		w.Header().Set("Retry-After", "2")
	}
	w.Header().Set("Cache-Control", "no-store")
	renderPage(w, d.Status, "message", map[string]any{
		"Title": d.Title, "Detail": d.Detail, "Refresh": d.Wait, "PortalURL": g.PortalURL,
	})
}

// decide applies the rules. It reads only headers that Traefik sets.
func (g *Gate) decide(r *http.Request) Decision {
	user, ok := UserFromHeaders(r.Header)
	if !ok {
		return Decision{Status: http.StatusUnauthorized, Title: "Sign-in required"}
	}
	name, ok := g.instanceName(r.Header.Get("X-Forwarded-Host"))
	if !ok {
		return Decision{Status: http.StatusNotFound, Title: "There is no application at this address."}
	}
	inst, err := g.Store.InstanceByName(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		return Decision{Status: http.StatusNotFound, Title: "There is no application at this address."}
	}
	if err != nil {
		g.Log.Error("gate: lookup failed", "instance", name, "error", err)
		return Decision{Status: http.StatusServiceUnavailable, Title: "Temporarily unavailable, try again."}
	}

	// Ownership first: a stranger learns nothing about the instance, not
	// even whether it runs.
	if !IsOwner(user, inst) {
		return Decision{Status: http.StatusForbidden, Title: "This application belongs to someone else."}
	}

	switch inst.Status {
	case StatusRunning:
		return Decision{Status: http.StatusOK}
	case StatusStarting:
		return Decision{Status: http.StatusServiceUnavailable, Title: "Starting your application…", Wait: true}
	case StatusFailed:
		return Decision{Status: http.StatusServiceUnavailable, Title: "The application could not start. Try again from the portal.", Detail: inst.Detail}
	case StatusStopped:
		return Decision{Status: http.StatusServiceUnavailable, Title: "The application is stopped. Open it from the portal to start it."}
	default: // being deleted
		return Decision{Status: http.StatusNotFound, Title: "There is no application at this address."}
	}
}

// instanceName takes "notes-alice" out of "notes-alice.lab.localhost". The
// name is looked up as a whole and never taken apart into app and owner.
func (g *Gate) instanceName(host string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	name, found := strings.CutSuffix(strings.ToLower(host), "."+g.Domain)
	if !found || name == "" || strings.Contains(name, ".") {
		return "", false
	}
	return name, true
}
