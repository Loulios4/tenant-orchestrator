// Command orchestrator provides isolated application instances on demand.
// It creates an instance per user or per group when it is first opened, and
// checks on every request that the visitor may open that particular instance.
// It runs behind Traefik, with Authentik as the identity provider and
// PostgreSQL for its state.
//
// The whole program is one package. Read the files in this order:
//
//	main.go       settings and wiring (this file)
//	catalog.go    which applications are offered (YAML file)
//	identity.go   who is asking, and the access rules
//	store.go      the instances, in PostgreSQL
//	docker.go     network, volume and container of an instance
//	lifecycle.go  creating, starting and deleting instances
//	gate.go       per-request access check called by Traefik
//	routes.go     routing configuration polled by Traefik
//	portal.go     the page where users open their applications
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Config is everything the orchestrator needs to know about its surroundings.
type Config struct {
	Domain      string // instances get <name>.<Domain>
	PortalHost  string // first label of the portal's host name
	AuthHost    string // first label of Authentik's host name
	DatabaseURL string
	CatalogPath string

	// How Traefik reaches the orchestrator's two listeners (see run).
	ExternalURL string
	InternalURL string

	TraefikContainer    string // gets attached to every instance network
	AuthentikForwardURL string // Authentik's ForwardAuth endpoint
}

func loadConfig() (Config, error) {
	c := Config{
		Domain:              os.Getenv("DOMAIN"),
		PortalHost:          env("PORTAL_HOST", "apps"),
		AuthHost:            env("AUTH_HOST", "auth"),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		CatalogPath:         env("CATALOG_PATH", "/etc/orchestrator/catalog.yaml"),
		ExternalURL:         env("EXTERNAL_URL", "http://orchestrator:8080"),
		InternalURL:         env("INTERNAL_URL", "http://orchestrator:8081"),
		TraefikContainer:    env("TRAEFIK_CONTAINER", "traefik"),
		AuthentikForwardURL: env("AUTHENTIK_FORWARD_URL", "http://authentik-server:9000/outpost.goauthentik.io/auth/traefik"),
	}
	if c.Domain == "" || c.DatabaseURL == "" {
		return c, errors.New("DOMAIN and DATABASE_URL are required")
	}
	return c, nil
}

// InstanceHost is the full host name of an instance, e.g. notes-alice.lab.localhost.
func (c Config) InstanceHost(name string) string { return name + "." + c.Domain }

// PortalURL is the address of the portal.
func (c Config) PortalURL() string { return "https://" + c.PortalHost + "." + c.Domain + "/" }

// SignOutURL ends the session with Authentik's proxy. Authentik then runs
// the provider's invalidation flow, which also signs the user out of
// Authentik itself, so the next visit asks for a password again.
func (c Config) SignOutURL() string {
	return "https://" + c.AuthHost + "." + c.Domain + "/outpost.goauthentik.io/sign_out"
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("orchestrator stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	// ctx is cancelled on Ctrl+C or "docker stop". Background work watches
	// it, so the program can shut down cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	catalog, err := LoadCatalog(cfg.CatalogPath, cfg.PortalHost, cfg.AuthHost)
	if err != nil {
		return err
	}
	store, err := OpenStore(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer store.Close()

	docker, err := NewDocker(cfg.TraefikContainer)
	if err != nil {
		return err
	}
	defer docker.Close()

	manager := &Manager{cfg: cfg, store: store, docker: docker, catalog: catalog, log: log, ctx: ctx}
	// Finish interrupted work; mark instances that no longer run as stopped.
	if err := manager.Resume(ctx); err != nil {
		return err
	}

	// Two listeners. The external one serves the portal and is published
	// through Traefik. The internal one answers Traefik's own questions
	// (may this request pass? which routes exist?) and is never routed from
	// outside: only Traefik shares a network with the orchestrator.
	portal := &Portal{Config: cfg, Store: store, Manager: manager, Catalog: catalog, Log: log}
	external := &http.Server{Addr: ":8080", Handler: portal.Handler()}

	internalMux := http.NewServeMux()
	internalMux.Handle("/authz", &Gate{Domain: cfg.Domain, PortalURL: cfg.PortalURL(), Store: store, Log: log})
	internalMux.Handle("GET /traefik", RoutesHandler(cfg, store, catalog, log))
	internal := &http.Server{Addr: ":8081", Handler: internalMux}

	// Each server runs in its own goroutine (a function running at the same
	// time as the rest) and reports through the channel if it stops.
	failed := make(chan error, 2)
	for _, srv := range []*http.Server{external, internal} {
		go func() {
			if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		}()
	}
	log.Info("orchestrator ready", "portal", cfg.PortalURL())

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err = <-failed:
	}

	// Stop accepting requests, then wait for starts in progress. Instances
	// keep running: they do not depend on this process.
	grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	external.Shutdown(grace)
	internal.Shutdown(grace)
	stop()
	manager.Wait()
	return err
}
