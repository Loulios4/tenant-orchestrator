package main

import (
	_ "embed"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
)

// The portal is where users open their applications. Pages are rendered on
// the server with html/template; there is no JavaScript.

//go:embed pages.html
var pagesHTML string

// The page templates are compiled into the binary (go:embed above) and
// parsed once at start-up.
var pages = template.Must(template.New("").Parse(pagesHTML))

func renderPage(w http.ResponseWriter, status int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	pages.ExecuteTemplate(w, name, data)
}

// Portal serves the user interface.
type Portal struct {
	Config  Config
	Store   *Store
	Manager *Manager
	Catalog *Catalog
	Log     *slog.Logger
}

// Handler builds the routing table. Since Go 1.22 the standard router
// understands methods and path parameters, so no web framework is needed.
func (p *Portal) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", p.signedIn(p.home))
	mux.HandleFunc("POST /open", p.signedIn(p.open))
	mux.HandleFunc("POST /instances/{id}/delete", p.signedIn(p.delete))
	mux.HandleFunc("/", p.signedIn(p.fallback))
	// Refuses state-changing requests sent by other web sites (cross-site
	// request forgery). Part of the standard library since Go 1.25.
	return http.NewCrossOriginProtection().Handler(mux)
}

// signedIn wraps a handler so that it receives the current user. A request
// without identity headers did not pass Authentik and is refused.
//
// The returned function "remembers" next: it is a closure.
func (p *Portal) signedIn(next func(http.ResponseWriter, *http.Request, User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFromHeaders(r.Header)
		if !ok {
			http.Error(w, "sign-in required", http.StatusUnauthorized)
			return
		}
		next(w, r, u)
	}
}

// row is one place where an instance can exist for the user: an
// application combined with one possible owner (personal, or a group).
type row struct {
	App       App
	Owner     Owner
	Label     string
	Instance  *Instance // nil until opened for the first time
	URL       string
	CanDelete bool
}

func (p *Portal) home(w http.ResponseWriter, r *http.Request, u User) {
	if !strings.HasPrefix(r.Host, p.Config.PortalHost+".") {
		p.fallback(w, r, u)
		return
	}
	instances, err := p.Store.Instances(r.Context())
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}

	var rows []row
	refresh := false // reload the page while something is changing
	for _, app := range p.Catalog.Apps() {
		for _, owner := range Owners(u, app) {
			rw := row{App: app, Owner: owner, Label: "personal"}
			if owner.Kind == "group" {
				rw.Label = "group " + owner.Name
			}
			for _, inst := range instances {
				if inst.App == app.Slug && inst.OwnerKind == owner.Kind && inst.OwnerID == owner.ID {
					rw.Instance = &inst
					rw.URL = "https://" + p.Config.InstanceHost(inst.Name) + "/"
					rw.CanDelete = CanDelete(u, inst)
					refresh = refresh || inst.Status == StatusStarting || inst.Status == StatusDeleting
				}
			}
			rows = append(rows, rw)
		}
	}
	renderPage(w, http.StatusOK, "portal", map[string]any{
		"User": u, "Rows": rows, "Refresh": refresh, "SignOutURL": p.Config.SignOutURL(),
	})
}

// open creates the instance if needed, then sends the user to its address.
func (p *Portal) open(w http.ResponseWriter, r *http.Request, u User) {
	app, ok := p.Catalog.App(r.FormValue("app"))
	if !ok {
		http.Error(w, "unknown application", http.StatusNotFound)
		return
	}
	// The owner comes from the form, so check it against what this user
	// may actually choose. Never trust a value only because the form sent it.
	var owner *Owner
	for _, o := range Owners(u, app) {
		if o.Kind == r.FormValue("kind") && o.ID == r.FormValue("owner") {
			owner = &o
		}
	}
	if owner == nil {
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	inst, err := p.Manager.Open(r.Context(), app, *owner)
	if err != nil {
		p.Log.Error("open failed", "app", app.Slug, "error", err)
		http.Error(w, "could not open the application", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "https://"+p.Config.InstanceHost(inst.Name)+"/", http.StatusSeeOther)
}

// delete removes a personal instance with its data.
func (p *Portal) delete(w http.ResponseWriter, r *http.Request, u User) {
	inst, err := p.Store.Instance(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "unknown instance", http.StatusNotFound)
		return
	}
	if !CanDelete(u, inst) {
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	if err := p.Manager.Delete(r.Context(), inst); err != nil {
		http.Error(w, "the request failed", http.StatusInternalServerError)
		return
	}
	p.Log.Info("instance deletion requested", "user", u.Username, "instance", inst.Name)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// fallback answers hosts that have no route of their own. One case is not
// an error: an instance created a moment ago, whose route Traefik has not
// polled yet. Its owner gets a page that reloads itself.
func (p *Portal) fallback(w http.ResponseWriter, r *http.Request, u User) {
	label, _, _ := strings.Cut(r.Host, ".")
	if inst, err := p.Store.InstanceByName(r.Context(), label); err == nil && IsOwner(u, inst) {
		renderPage(w, http.StatusServiceUnavailable, "message", map[string]any{
			"Title": "Preparing your application…", "Refresh": true, "PortalURL": p.Config.PortalURL(),
		})
		return
	}
	renderPage(w, http.StatusNotFound, "message", map[string]any{
		"Title": "There is no application at this address.", "PortalURL": p.Config.PortalURL(),
	})
}
