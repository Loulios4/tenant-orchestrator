# tenant-orchestrator
Návrh orchestrátora pre multitenantné poskytovanie aplikačných inštancií na požiadanie.

An orchestrator written in Go that gives every user or group its own isolated
instance of a containerised application, created on demand. It runs behind
**Traefik**, uses **Authentik** as the identity provider and keeps its state in
**PostgreSQL**.

```
 browser ──► Traefik ──► instance containers
               │ 1. who is this?            ──► Authentik
               │ 2. may they open this one? ──► orchestrator (gate.go)
               │ which routes exist?        ──► orchestrator (routes.go)
                                                 │
                                    PostgreSQL ◄─┴─► Docker Engine
```

## Features

- Catalog of applications in YAML (`deploy/config/catalog.yaml`).
- An instance is created the first time its owner opens the application in
  the portal: personal, or for one of the user's groups. Concurrent requests
  still give one instance (`UNIQUE` constraint in the database).
- Every request to an instance passes two checks: Authentik (who is this?)
  and the orchestrator's gate (does this instance belong to them?).
- Routes for Traefik are computed from the database (HTTP provider).
- Each instance gets its own network, to which only Traefik is attached, and
  a volume for its data.
- A start that fails ends as `failed` with the end of the application's log.
- After a restart the orchestrator finishes starts and deletions it had
  begun. Instances that no longer run (after `make down` or a host restart)
  are marked `stopped`, keep their data and start again on the next Open in
  the portal. Instances that still run do not depend on the orchestrator.
- Sign out from the portal ends both the proxy session and the Authentik
  session and returns to the portal's sign-in, so another user can sign in.

## Run

Requirements: Docker with Compose, Go 1.27 (only for `make test`), Python 3
(only for `make test-e2e`). The platform listens on ports 80 and 443.

```bash
make up          # builds the image, starts Traefik, Authentik, PostgreSQL, orchestrator
make blueprint   # test users alice, bob, carol; groups family, friends
```

Open <https://apps.lab.localhost> (self-signed certificate). The password of the
test users is `DEMO_USER_PASSWORD` in `deploy/.env`, which `make up` generates
with random secrets. alice and carol are in the group family, bob in friends.

```bash
make test        # unit tests: access rules, gate decisions, routes, catalog, subnets
make test-e2e    # main user scenarios, checked against the running platform
make logs        # follow the orchestrator's log
make down        # stop the instances and the platform, keep data
```