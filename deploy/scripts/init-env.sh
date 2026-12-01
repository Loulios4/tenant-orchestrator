#!/usr/bin/env sh
# Generates deploy/.env with random secrets. Keeps an existing file.
set -eu
cd "$(dirname "$0")/.."
[ -f .env ] && { echo ".env already exists"; exit 0; }
r() { openssl rand -hex "$1"; }
cat > .env <<EOT
DOMAIN=lab.localhost
AUTHENTIK_PG_PASS=$(r 24)
AUTHENTIK_SECRET_KEY=$(r 40)
AUTHENTIK_BOOTSTRAP_PASSWORD=$(r 12)
AUTHENTIK_BOOTSTRAP_TOKEN=$(r 32)
DEMO_USER_PASSWORD=$(r 10)
ORCHESTRATOR_PG_PASS=$(r 24)
EOT
chmod 600 .env
echo "created .env"
