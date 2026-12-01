# Common tasks. Run "make help" for the list.

.PHONY: help test test-e2e up blueprint down logs

help:
	@grep -E '^[a-z0-9-]+:.*##' $(MAKEFILE_LIST) | sed -E 's/:.*## /\t/'

test: ## Unit tests (no Docker or database needed), with the race detector
	go vet ./... && go test -race -count=1 ./...

test-e2e: ## End-to-end checks against the running platform (make up first)
	cd test && python3 demo_check.py

up: ## Start the platform locally (Traefik, Authentik, PostgreSQL, orchestrator)
	cd deploy && ./scripts/init-env.sh && docker compose up -d --build
	@echo "First start only: wait until https://auth.lab.localhost answers, then run 'make blueprint'."

blueprint: ## Load users, groups and the proxy provider into Authentik (once)
	cd deploy && docker compose exec -T authentik-worker ak apply_blueprint /blueprints/custom/platform.yaml

down: ## Stop the instances and the platform (data is kept; Open starts an instance again)
	docker ps -q --filter label=orchestrator.instance | xargs -r docker stop
	cd deploy && docker compose down

logs: ## Follow the orchestrator's log
	cd deploy && docker compose logs -f orchestrator
