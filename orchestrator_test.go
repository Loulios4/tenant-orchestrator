package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// The tests cover the rules that need neither Docker nor a database:
// access, the gate's decisions, the routing configuration and the catalog.
// Each test is a table of examples and one loop over it.

var (
	alice  = User{UID: "uid-alice", Username: "alice", Groups: []Group{{ID: "gid-family", Name: "family"}}}
	bob    = User{UID: "uid-bob", Username: "bob", Groups: []Group{{ID: "gid-friends", Name: "friends"}}}
	notes  = App{Slug: "notes", Personal: true, Group: true}
	alices = Instance{ID: "1", Name: "notes-alice", OwnerKind: "user", OwnerID: "uid-alice"}
	family = Instance{ID: "2", Name: "notes-g-family", OwnerKind: "group", OwnerID: "gid-family"}
)

func TestAccessRules(t *testing.T) {
	renamed := alice
	renamed.Username = "alice-new" // a rename in Authentik keeps the UID

	tests := []struct {
		name      string
		user      User
		inst      Instance
		owner     bool
		canDelete bool
	}{
		{"owner of personal instance", alice, alices, true, true},
		{"owner after rename (UID counts, not name)", renamed, alices, true, true},
		{"stranger", bob, alices, false, false},
		{"group member may open, not delete", alice, family, true, false},
		{"stranger to the group", bob, family, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsOwner(tt.user, tt.inst); got != tt.owner {
				t.Errorf("IsOwner = %v, want %v", got, tt.owner)
			}
			if got := CanDelete(tt.user, tt.inst); got != tt.canDelete {
				t.Errorf("CanDelete = %v, want %v", got, tt.canDelete)
			}
		})
	}

	if got := len(Owners(alice, notes)); got != 2 {
		t.Errorf("alice may open notes as %d owners, want 2 (personal and family)", got)
	}
}

// fakeStore stands in for the database in the gate test.
type fakeStore map[string]Instance

func (f fakeStore) InstanceByName(_ context.Context, name string) (Instance, error) {
	if inst, ok := f[name]; ok {
		return inst, nil
	}
	return Instance{}, ErrNotFound
}

func TestGateDecisions(t *testing.T) {
	running, starting, broken := alices, alices, alices
	running.Status = StatusRunning
	starting.Name, starting.Status = "new-alice", StatusStarting
	broken.Name, broken.Status = "broken-alice", StatusFailed
	stopped := alices
	stopped.Name, stopped.Status = "stopped-alice", StatusStopped
	store := fakeStore{running.Name: running, starting.Name: starting, broken.Name: broken, stopped.Name: stopped}

	tests := []struct {
		name   string
		user   *User
		host   string
		status int
	}{
		{"no identity", nil, "notes-alice.lab.localhost", 401},
		{"unknown address", &alice, "nothing-here.lab.localhost", 404},
		{"other domain", &alice, "notes-alice.example.org", 404},
		{"stranger learns nothing", &bob, "notes-alice.lab.localhost", 403},
		{"stranger learns nothing, even while starting", &bob, "new-alice.lab.localhost", 403},
		{"owner, running", &alice, "notes-alice.lab.localhost", 200},
		{"owner, starting: waiting page", &alice, "new-alice.lab.localhost", 503},
		{"owner, failed: reason shown", &alice, "broken-alice.lab.localhost", 503},
		{"owner, stopped: start it from the portal", &alice, "stopped-alice.lab.localhost", 503},
		{"stranger learns nothing, even while stopped", &bob, "stopped-alice.lab.localhost", 403},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate := &Gate{Domain: "lab.localhost", Store: store, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

			req := httptest.NewRequest("GET", "/authz", nil)
			req.Header.Set("X-Forwarded-Host", tt.host)
			if tt.user != nil {
				req.Header.Set(headerUID, tt.user.UID)
				req.Header.Set(headerUsername, tt.user.Username)
			}
			rec := httptest.NewRecorder()
			gate.ServeHTTP(rec, req)

			if rec.Code != tt.status {
				t.Errorf("status = %d, want %d", rec.Code, tt.status)
			}
		})
	}
}

func TestRoutes(t *testing.T) {
	cfg := Config{Domain: "lab.localhost", PortalHost: "apps", InternalURL: "http://orchestrator:8081"}
	catalog := &Catalog{apps: map[string]App{"notes": {Slug: "notes", Port: 3000}}}
	starting := alices
	starting.App, starting.Status = "notes", StatusStarting

	d := BuildRoutes(cfg, catalog, []Instance{starting})

	router, ok := d.HTTP.Routers["orch-inst-notes-alice"]
	if !ok {
		t.Fatal("an instance must have its route from the moment it is created")
	}
	if !slices.Equal(router.Middlewares, []string{mwAuthentik, mwGate}) {
		t.Errorf("instance route middlewares = %v, want Authentik first, then the gate", router.Middlewares)
	}
	if !slices.Equal(d.HTTP.Middlewares[mwAuthentik].ForwardAuth.AuthResponseHeaders, TrustedHeaders) {
		t.Error("Traefik must overwrite exactly the headers the orchestrator reads")
	}
	if url := d.HTTP.Services["orch-inst-notes-alice"].LoadBalancer.Servers[0].URL; url != "http://orch-notes-alice-app:3000" {
		t.Errorf("backend = %s", url)
	}
}

func TestCatalog(t *testing.T) {
	good := []byte(`
apps:
  whoami: {personal: true, image: traefik/whoami, port: 80}`)
	if _, err := ParseCatalog(good, "apps"); err != nil {
		t.Errorf("valid catalog rejected: %v", err)
	}

	bad := map[string]string{
		"reserved name": "apps:\n  apps: {personal: true, image: x, port: 80}",
		"no owner kind": "apps:\n  a: {image: x, port: 80}",
		"no image":      "apps:\n  a: {personal: true, port: 80}",
		"bad port":      "apps:\n  a: {personal: true, image: x, port: 70000}",
		"bad name":      "apps:\n  Notes_App: {personal: true, image: x, port: 80}",
	}
	for name, text := range bad {
		if _, err := ParseCatalog([]byte(text), "apps"); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
}

func TestSlugify(t *testing.T) {
	for in, want := range map[string]string{"Family & Friends": "family-friends", "alice": "alice", "---": "x"} {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeployCatalogIsValid(t *testing.T) {
	c, err := LoadCatalog("deploy/config/catalog.yaml", "apps", "auth")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Apps()) != 3 {
		t.Errorf("deploy catalog has %d apps, want 3", len(c.Apps()))
	}
}

func TestFreeSubnet(t *testing.T) {
	first, _ := freeSubnet(nil)
	used := []netip.Prefix{first, netip.MustParsePrefix("10.210.0.16/28"), netip.MustParsePrefix("172.17.0.0/16")}
	next, err := freeSubnet(used)
	if err != nil || first.String() != "10.210.0.0/28" || next.String() != "10.210.0.32/28" {
		t.Errorf("first = %s, next = %s, err = %v", first, next, err)
	}
}

// The portal page links to Authentik's sign-out address.
func TestPortalHasSignOut(t *testing.T) {
	cfg := Config{Domain: "lab.localhost", AuthHost: "auth"}
	rec := httptest.NewRecorder()
	renderPage(rec, 200, "portal", map[string]any{"User": alice, "SignOutURL": cfg.SignOutURL()})
	want := `href="https://auth.lab.localhost/outpost.goauthentik.io/sign_out"`
	if !strings.Contains(rec.Body.String(), want) {
		t.Errorf("portal page has no sign-out link %s", want)
	}
}
