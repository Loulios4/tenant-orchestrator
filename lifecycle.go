package main

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// The manager creates, starts and deletes instances. A request never waits
// for Docker: it records what should happen in the database, the work runs
// in a background goroutine, and the user meanwhile sees a waiting page.
// Work is done when it is asked for, plus one pass at start-up for work
// that a shutdown interrupted. An instance runs only after it was opened:
// one that is found not running at start-up is stopped and waits for the
// next Open.

// Manager owns the lifecycle of all instances.
type Manager struct {
	cfg     Config
	store   *Store
	docker  *Docker
	catalog *Catalog
	log     *slog.Logger

	// ctx lives as long as the process. Background work uses it instead of
	// the HTTP request's context: a start must go on after the request has
	// been answered.
	ctx context.Context
	wg  sync.WaitGroup // lets Wait block until all background work has ended
}

// Open returns the owner's instance of app and creates it if it does not
// exist yet. It returns at once; the start runs in the background.
func (m *Manager) Open(ctx context.Context, app App, owner Owner) (Instance, error) {
	prefix := ""
	if owner.Kind == "group" {
		prefix = "g-" // a user and a group with the same name never collide
	}
	name := app.Slug + "-" + prefix + slugify(owner.Name)

	inst, created, err := m.store.EnsureInstance(ctx, app.Slug, owner, name)
	if err != nil {
		return Instance{}, err
	}
	if created {
		m.log.Info("instance created", "instance", inst.Name)
		m.background(func() { m.start(inst) })
		return inst, nil
	}
	// Opening from the portal is an explicit wish, so it also starts a
	// stopped instance and retries a failed one. Only the request that
	// changes the status starts it.
	if changed, err := m.store.MoveStatus(ctx, inst.ID, StatusStarting, StatusStopped, StatusFailed); err != nil {
		return inst, err
	} else if changed {
		m.background(func() { m.start(inst) })
	}
	return inst, nil
}

// Delete removes an instance together with its data, in the background.
func (m *Manager) Delete(ctx context.Context, inst Instance) error {
	changed, err := m.store.MoveStatus(ctx, inst.ID, StatusDeleting, StatusRunning, StatusStopped, StatusFailed)
	if changed {
		m.background(func() { m.remove(inst) })
	}
	return err
}

// Resume runs once at start-up, before any request is served. It finishes
// work that the last shutdown interrupted and stops every running instance
// that Traefik can no longer reach, for example after "make down" or a host
// restart. Instances that still serve are left alone: their containers do
// not depend on the orchestrator.
func (m *Manager) Resume(ctx context.Context) error {
	instances, err := m.store.Instances(ctx)
	if err != nil {
		return err
	}
	for _, inst := range instances {
		switch inst.Status {
		case StatusStarting:
			m.background(func() { m.start(inst) })
		case StatusDeleting:
			m.background(func() { m.remove(inst) })
		case StatusRunning:
			serving, err := m.docker.Serving(ctx, inst.Name)
			if err != nil {
				m.log.Warn("cannot check instance", "instance", inst.Name, "error", err)
				continue
			}
			if serving {
				continue
			}
			// Remove what is left of it, keep the data. The next Open starts
			// it the same way as the first one.
			if err := m.docker.Down(ctx, inst.Name, false); err != nil {
				m.log.Warn("cannot clean up instance", "instance", inst.Name, "error", err)
			}
			if err := m.store.SetStatus(ctx, inst.ID, StatusStopped, ""); err != nil {
				return err
			}
			m.log.Info("instance not running, marked as stopped", "instance", inst.Name)
		}
	}
	return nil
}

// Wait blocks until every background goroutine has returned.
func (m *Manager) Wait() { m.wg.Wait() }

// background runs fn in a new goroutine and counts it for Wait.
func (m *Manager) background(fn func()) { m.wg.Go(fn) }

func (m *Manager) start(inst Instance) {
	ctx := m.ctx
	app, ok := m.catalog.App(inst.App)
	if !ok {
		m.store.SetStatus(ctx, inst.ID, StatusFailed, "The application is no longer offered.")
		return
	}

	began := time.Now()
	env := map[string]string{}
	for k, v := range app.Env {
		env[k] = strings.ReplaceAll(v, "${INSTANCE_URL}", "https://"+m.cfg.InstanceHost(inst.Name))
	}
	err := m.docker.Up(ctx, inst.Name, app, env)

	if ctx.Err() != nil {
		return // shutting down; Resume continues on the next start-up
	}
	if err != nil {
		// Clean up, keep the data, and show the reason. The instance stays
		// "failed" until the user opens it again from the portal.
		m.docker.Down(ctx, inst.Name, false)
		m.store.SetStatus(ctx, inst.ID, StatusFailed, err.Error())
		m.log.Warn("instance failed", "instance", inst.Name, "reason", err)
		return
	}
	m.store.SetStatus(ctx, inst.ID, StatusRunning, "")
	m.log.Info("instance started", "instance", inst.Name, "took", time.Since(began).Round(time.Millisecond))
}

func (m *Manager) remove(inst Instance) {
	if err := m.docker.Down(m.ctx, inst.Name, true); err != nil {
		m.log.Warn("delete incomplete", "instance", inst.Name, "error", err)
		return
	}
	if err := m.store.DeleteInstance(m.ctx, inst.ID); err != nil {
		m.log.Error("cannot delete record", "instance", inst.Name, "error", err)
		return
	}
	m.log.Info("instance deleted", "instance", inst.Name)
}

// slugify turns a name into a DNS-safe label part: "Family & Friends"
// becomes "family-friends".
func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	out := b.String()
	if len(out) > 24 {
		out = out[:24]
	}
	if out = strings.Trim(out, "-"); out == "" {
		out = "x"
	}
	return out
}
