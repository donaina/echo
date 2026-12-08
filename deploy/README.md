# Deploying Echo

Three ways to run the platform, in order of ceremony:

| Path | Use it for | Command |
|---|---|---|
| From source | development | `make up` |
| From images, one box | a demo, a pilot, a VPS | `make images-up` |
| Kubernetes | a cluster | `helm upgrade --install` |

All three need the same two things first: **keys** in `secrets/` and the
infrastructure (PostgreSQL, NATS JetStream, Redis) somewhere reachable.

## 1. Secrets

```bash
make keys        # secrets/jwt/auth.pem, secrets/caller/*.pem, secrets/trust/*.pub.pem
```

`secrets/` is gitignored. Never copy it into an image or a chart; it is mounted
or created as a Secret at deploy time. For the local stack `make up` also
creates `secrets/webhook.key`, the key that encrypts partner signing secrets.

## 2. From images

```bash
make images                       # payments/<service>:<git describe>, eight images
TAG=$(git describe --always --dirty) WEBHOOK_SECRET_KEY=$(cat secrets/webhook.key) \
  docker compose -f deploy/compose/docker-compose.yml --profile app up -d --wait
```

or `make images-up`, which does both. The `app` profile runs a one-shot
migration container per database-owning service and starts the eight services
when those exit cleanly. The gateway publishes `:8080`; everything else listens
on the compose network.

Seed the operator once, then use the API:

```bash
docker compose -f deploy/compose/docker-compose.yml --profile app run --rm \
  -e AUTH_OPERATOR_EMAIL=ops@echo.local \
  -e AUTH_OPERATOR_PASSWORD='operator password one' auth -seed-operator
```

### On a VPS

A single Linux box is enough for a pilot. What it needs:

- 2 vCPU and 2 GB of RAM (the eight services are small; Postgres is the tenant)
- Docker Engine 24+ with the compose plugin
- Ports 80/443 open, 8080 **not** open — TLS terminates in front

```bash
sudo apt-get update && sudo apt-get install -y docker.io docker-compose-v2 git
git clone <your fork> payments && cd payments
make keys
make images                      # builds on the box; ~2 minutes after the first
TAG=$(git describe --always --dirty) WEBHOOK_SECRET_KEY=$(cat secrets/webhook.key) \
  docker compose -f deploy/compose/docker-compose.yml --profile app up -d --wait
```

Then put a reverse proxy in front of `127.0.0.1:8080`. Caddy is the shortest:

```
payments.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Two operational notes:

- **The demo defaults are not production settings.** `CORE_MODE=mock`,
  `RAIL_MODE=sim`, the database passwords in the compose file, and the mail
  provider writing files are all placeholders; ADR 0010 and S9 list what a pilot
  still owes (pen test, restore drill, secret rotation).
- **Back up Postgres.** The ledger is append-only, which makes backups easy and
  the loss of them permanent. `pg_dump` nightly, and rehearse the restore.

## 3. Kubernetes

The chart deploys the same eight images and expects four Secrets in the target
namespace:

```bash
make k8s-secrets                 # from secrets/ and the local DB defaults
helm upgrade --install payments deploy/helm/payments \
  --set image.tag=$(git describe --always --dirty) --wait
```

- `payments-signing` — each caller's private key plus auth's token key
- `payments-trust` — the public halves, mounted at `/etc/echo/trust`
- `payments-db` — one `*_DATABASE_URL` per service
- `payments-config` — `WEBHOOK_SECRET_KEY`, `RAIL_INBOUND_TOKEN`

The chart does **not** deploy Postgres, NATS or Redis: point `nats.url`,
`redis.url` and the database URLs at the operator's. Probes are `/healthz` and
`/readyz` on each service's own port; metrics are exposed on the second port
for scraping. `make helm-lint` lints the chart with Helm in a container.
