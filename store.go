package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The database records which instances exist, who owns them and what the
// orchestrator is doing with them. State changes are single conditional
// UPDATE statements: of two concurrent requests exactly one makes the
// change, without any locks in Go code.

// Status of an instance.
const (
	StatusStarting = "starting" // its container is being created
	StatusRunning  = "running"  // its container runs
	StatusFailed   = "failed"   // the start failed; Detail says why
	StatusStopped  = "stopped"  // container and network removed, data kept; Open starts it
	StatusDeleting = "deleting" // container, network and data are being removed
)

// Instance is one deployment of an application for one owner.
type Instance struct {
	ID        string
	App       string
	OwnerKind string // "user" or "group"
	OwnerID   string // stable ID from Authentik
	OwnerName string
	// Name is unique. It is the first label of the host name
	// (notes-alice.lab.localhost) and the base of all Docker object names.
	Name   string
	Status string
	Detail string // error text shown to the user
}

const schema = `
CREATE TABLE IF NOT EXISTS instances (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    app        text NOT NULL,
    owner_kind text NOT NULL CHECK (owner_kind IN ('user', 'group')),
    owner_id   text NOT NULL,
    owner_name text NOT NULL,
    name       text NOT NULL,
    status     text NOT NULL,
    detail     text NOT NULL DEFAULT '',
    -- An owner has at most one instance of each application. This
    -- constraint, not program code, is what makes duplicates impossible.
    CONSTRAINT instances_owner_key UNIQUE (app, owner_kind, owner_id),
    CONSTRAINT instances_name_key UNIQUE (name)
)`

// Store is the PostgreSQL-backed state. Safe for concurrent use.
type Store struct {
	pool *pgxpool.Pool
}

// OpenStore connects (waiting while the database container starts) and
// creates the table if it does not exist yet.
func OpenStore(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		if err = pool.Ping(ctx); err == nil {
			break
		}
		if attempt == 60 {
			return nil, fmt.Errorf("database not reachable: %w", err)
		}
		time.Sleep(time.Second)
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{pool: pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

const selectInstance = `SELECT id::text, app, owner_kind, owner_id, owner_name, name, status, detail FROM instances `

func scanInstance(row pgx.Row) (Instance, error) {
	var i Instance
	err := row.Scan(&i.ID, &i.App, &i.OwnerKind, &i.OwnerID, &i.OwnerName, &i.Name, &i.Status, &i.Detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// ErrNotFound is returned when an instance does not exist.
var ErrNotFound = errors.New("not found")

// EnsureInstance returns the instance of app owned by owner, creating it
// if it does not exist. created tells which of the two happened. Any number
// of concurrent calls yield exactly one instance: INSERT ... ON CONFLICT DO
// NOTHING inserts nothing when the (app, owner) pair already exists.
func (s *Store) EnsureInstance(ctx context.Context, app string, owner Owner, name string) (inst Instance, created bool, err error) {
	const insert = `
		INSERT INTO instances (app, owner_kind, owner_id, owner_name, name, status)
		VALUES ($1, $2, $3, $4, $5, 'starting')
		ON CONFLICT ON CONSTRAINT instances_owner_key DO NOTHING`

	// The preferred name may already belong to someone else (a user called
	// "g-family" and the group "family"). Then a short hash is appended.
	sum := sha256.Sum256([]byte(app + owner.Kind + owner.ID))
	for _, candidate := range []string{name, name + "-" + hex.EncodeToString(sum[:3])} {
		tag, err := s.pool.Exec(ctx, insert, app, owner.Kind, owner.ID, owner.Name, candidate)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "instances_name_key" {
			continue
		}
		if err != nil {
			return inst, false, err
		}
		inst, err = scanInstance(s.pool.QueryRow(ctx, selectInstance+
			`WHERE app = $1 AND owner_kind = $2 AND owner_id = $3`, app, owner.Kind, owner.ID))
		return inst, tag.RowsAffected() == 1, err
	}
	return inst, false, fmt.Errorf("no free name for instance %q", name)
}

func (s *Store) Instance(ctx context.Context, id string) (Instance, error) {
	return scanInstance(s.pool.QueryRow(ctx, selectInstance+`WHERE id = $1`, id))
}

// InstanceByName is the lookup on every request (an index from UNIQUE).
func (s *Store) InstanceByName(ctx context.Context, name string) (Instance, error) {
	return scanInstance(s.pool.QueryRow(ctx, selectInstance+`WHERE name = $1`, name))
}

func (s *Store) Instances(ctx context.Context) ([]Instance, error) {
	rows, err := s.pool.Query(ctx, selectInstance+`ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Instance, error) { return scanInstance(row) })
}

// SetStatus records the result of a start.
func (s *Store) SetStatus(ctx context.Context, id, status, detail string) error {
	_, err := s.pool.Exec(ctx, `UPDATE instances SET status = $2, detail = $3 WHERE id = $1`, id, status, detail)
	return err
}

// MoveStatus changes the status only if it is currently one of from. It
// reports whether this call made the change; a second concurrent caller
// gets false, so the work that follows is done once.
func (s *Store) MoveStatus(ctx context.Context, id, to string, from ...string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE instances SET status = $2, detail = '' WHERE id = $1 AND status = ANY($3)`, id, to, from)
	return tag.RowsAffected() > 0, err
}

func (s *Store) DeleteInstance(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM instances WHERE id = $1`, id)
	return err
}
