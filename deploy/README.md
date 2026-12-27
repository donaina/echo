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

Behind an edge the gateway must rate-limit on the client's address, not the proxy's.
The compose stack sets `GATEWAY_TRUSTED_PROXIES` to Docker's private ranges, which
covers Caddy on the same box; a different topology sets it to whatever network the
edge uses. With it empty the gateway does not believe forwarded headers, and every
client shares one bucket.

Behind Cloudflare, also set `GATEWAY_CLIENT_IP_HEADER=CF-Connecting-IP`. Without it
the gateway sees only Cloudflare's or the tunnel's address and clients share buckets.
Set it only when Cloudflare is the only way in (a tunnel, or a firewall that admits
only Cloudflare): Caddy, nginx and most ingresses pass a client's own copy of that
header through, and anyone who can reach them directly could choose their own bucket.

Two operational notes:

- **The demo defaults are not production settings.** `CORE_MODE=mock`,
  `RAIL_MODE=sim`, the database passwords in the compose file, and the mail
  provider writing files are all placeholders; ADR 0010 and S9 list what a pilot
  still owes (pen test, restore drill, secret rotation).
- **Back up Postgres.** The ledger is append-only, which makes backups easy and
  the loss of them permanent. Not with `pg_dump`: it copies one database at a time, and
  payments come back half made. Copy the whole server and follow its log, as in
  [restore-from-backup.md](runbooks/restore-from-backup.md); `make restore-drill`
  rehearses it. Back up `secrets/` too, separately.

### A shared box with an existing edge

When the box already runs another reverse proxy, do not take ports 80/443 for
Echo. Publish the gateway on loopback and let the edge in front of it proxy;
[`compose/vps.yml`](compose/vps.yml) does exactly that:

```bash
TAG=$(git describe --always --dirty) WEBHOOK_SECRET_KEY=$(cat secrets/webhook.key) \
  docker compose -f deploy/compose/docker-compose.yml \
                 -f deploy/compose/vps.yml --profile app up -d --wait
```

The images run as the distroless `nonroot` user (uid 65532), so the files in
`secrets/` must be readable by it:

```bash
sudo chgrp -R 65532 secrets
sudo chmod 750 secrets secrets/* secrets/*/*
sudo find secrets -type f -exec chmod 640 {} +
```

Notes from a box running Aeroplane (a self-hosted deploy manager) and a
Cloudflare tunnel:

- The live Caddyfile is the one inside the Caddy container's bind mount, usually
  `/opt/aeroplane/data/Caddyfile`, not `/data/Caddyfile` on the host.
- Aeroplane generates that file in full from its database; a block appended by
  hand survives until the next regeneration. Keep a copy and re-apply it after
  any deploy made through Aeroplane:

  ```
  payments.example.com {
    tls internal
    encode zstd gzip
    reverse_proxy 127.0.0.1:8090
  }
  ```

  Validate and reload with `docker exec <caddy> caddy validate|reload --config
  /data/Caddyfile --adapter caddyfile`.
- Behind the tunnel, start the stack with `GATEWAY_CLIENT_IP_HEADER=CF-Connecting-IP`
  (see above), or every client shares one rate-limit bucket.
- A Cloudflare tunnel needs an ingress entry for the hostname
  (`https://localhost:443`, `noTLSVerify: true`, `originServerName` set to the
  hostname, so Caddy picks the right site), and a DNS route:
  `cloudflared tunnel route dns <tunnel-id> payments.example.com`.

## 3. Kubernetes

The chart deploys the same eight images and expects five Secrets in the target
namespace:

```bash
make k8s-secrets                 # from secrets/ and the local DB defaults
helm upgrade --install payments deploy/helm/payments \
  --set image.tag=$(git describe --always --dirty) --wait
```

- `payments-signing` — each caller's private key plus auth's token key; a pod mounts
  only its own
- `payments-trust` — the callers' public halves, mounted at `/etc/echo/trust`
- `payments-jwt-public` — the token keys auth publishes in its JWKS. A caller key must
  never be here: its holder could mint user tokens, so auth refuses to start
- `payments-db` — one `*_DATABASE_URL` per service
- `payments-config` — `WEBHOOK_SECRET_KEY`, `RAIL_INBOUND_TOKEN`

The chart does **not** run migrations, and a service refuses to start on a database
behind its binary. Before the first install and before each upgrade, run each
database-owning service's image once with `-migrate` and its `*_DATABASE_URL`.

The chart does **not** deploy Postgres, NATS or Redis: point `nats.url`,
`redis.url` and the database URLs at the operator's. Probes are `/healthz` and
`/readyz` on each service's own port; metrics are exposed on the second port
for scraping. `make helm-lint` lints the chart with Helm in a container.
