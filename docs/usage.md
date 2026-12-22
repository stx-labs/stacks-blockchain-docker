# Usage

Everything is in [`compose.yaml`](../compose.yaml), and plain `docker compose` from the repo root is
enough to run it. All settings are in `.env`: `NETWORK` picks the network and `COMPOSE_PROFILES` the
services.

`sbd` is an optional helper that runs the same commands. It adds setup questions, checks and a
dashboard, and `sbd plan <command>` prints what a command would do without running it. You can mix
the two freely.

### Getting `sbd`

Build it from source:

```bash
./scripts/build-sbd.sh     # writes ./sbd
sudo install -m 0755 sbd /usr/local/bin/sbd     # optional: put it on your PATH
```

It uses Go 1.27 or newer if you have it, and Docker otherwise.

## Commands

| Task | Docker Compose | `sbd` |
|---|---|---|
| First setup | `cp sample.env .env`, then edit it | `sbd init` |
| Start | `docker compose up -d` | `sbd start` |
| Add `proxy` or `monitoring`, also while running | add it to `COMPOSE_PROFILES`, then `docker compose up -d` | `sbd start --with monitoring` |
| Apply what an update changed, while running | `docker compose up -d` (recreates only the services whose definition changed) | `sbd start` |
| Change network, add the signer, or remove a service | edit `NETWORK`, `COMPOSE_PROFILES`, then `docker compose --profile '*' down` and `docker compose up -d` | `sbd restart --network testnet --with signer` |
| Stop (stacks-core first) | `docker compose --profile '*' down` | `sbd stop` |
| Restart | `docker compose --profile '*' down`, then `docker compose up -d` | `sbd restart` |
| Restart one service (e.g. after a config change) | `docker compose up -d --no-deps --force-recreate stacks-blockchain` | `sbd restart node` |
| Status | `docker compose --profile '*' ps --all` | `sbd status` |
| Follow the logs | `docker compose logs -f --tail 100` | `sbd logs` |
| One service's logs | `docker compose logs -f --tail 100 <service>` | `sbd logs <service>` |
| Save the logs to files | see [Logs](#logs) | `sbd logs export` |
| Pull the images in `.env` | `docker compose pull --ignore-buildable` | `sbd pull` |
| Update one service | set its version in `.env`, then `docker compose pull <service>`, `docker compose run --rm config`, `docker compose up -d --no-deps --force-recreate <service>` | `sbd update <service>` |
| Update everything to the tested versions | see [Upgrading](./upgrade.md) | `sbd update --all` |
| Write `Config.toml` now (`up` does it too) | `docker compose run --rm config` | `sbd config render` |
| Start from a snapshot | `docker compose run --rm seed` | `sbd seed` |
| Delete this network's data | `docker compose run --rm reset --yes` | `sbd reset` |
| Download BNS data | `docker compose run --rm bns` | `sbd bns` |
| Upgrade postgres to a new major | `docker compose run --rm pg-upgrade` | `sbd db upgrade` |
| Change a setting | edit `.env` | `sbd env set KEY=VALUE` |
| Check the host and stack | | `sbd doctor` |
| Dashboard | | `sbd ui` |
| Convert a `manage.sh` install | add `COMPOSE_PROFILES` to `.env`, then `docker compose run --rm config suggest --apply` ([details](./upgrade.md#an-install-from-before-the-compose-layout)) | `sbd migrate` |

Seed, reset, BNS and postgres upgrades need the stack stopped. They refuse to run otherwise, with or
without `sbd`.

## Services

| Profile | Runs | Notes |
|---|---|---|
| `node` | stacks-core, the Stacks node | always on |
| `api` | the API and its postgres database | always on. stacks-core waits for the API to take each block |
| `signer` | stacks-signer | needs `SIGNER_PRIVATE_KEY` (`TESTNET_SIGNER_PRIVATE_KEY` on testnet) |
| `proxy` | Caddy, on port 80 | shares the API with other machines (below) |
| `monitoring` | Prometheus and Grafana | see [Monitoring](./monitoring.md) |

After removing a profile, stop with `docker compose --profile '*' down` (or `sbd stop`). A plain
`down` leaves that profile's containers running.

stacks-core's service keeps its older name, `stacks-blockchain` (as in `docker compose logs
stacks-blockchain`), so existing installs and scripts keep working. In `sbd`, `node` works too.

## Exposing services

By default, services are only reachable from localhost (`127.0.0.1`), except stacks-core's P2P port, which other nodes use.

| To | Do |
|---|---|
| Share the API | add `proxy` to `COMPOSE_PROFILES`. It also serves stacks-core's `/v2/*` routes |
| Use HTTPS | `PROXY_TLS=1`. With `PROXY_DOMAIN=api.example.org` you get a Let's Encrypt certificate: the name must point at this host, and ports 80 and 443 must be reachable from the internet. Without a domain, the certificate is self-signed |
| Open the API or RPC port directly | `API_BIND_ADDR=0.0.0.0` / `RPC_BIND_ADDR=0.0.0.0` |
| Use the database from this host | `POSTGRES_LOCAL=1` (on `127.0.0.1:5432`), or `docker compose exec postgres psql -U postgres` (or your `PG_USER`) |
| See Grafana or metrics from elsewhere | an SSH tunnel, e.g. `ssh -L 3000:127.0.0.1:3000 <host>` |

## Dashboard

`sbd ui` shows the stack live in the terminal, however it was started. The header ends with the
commit the checkout is at; PROBLEMS says when `sbd` was built from another one and needs rebuilding.

- **Services:** version, state, health, uptime, CPU, memory, disk activity, restarts. With
  `SBD_UI_CHECK_RELEASES=1`, the stacks-core, signer and API versions are green when current and yellow with ↑
  when a newer release is out (`u` updates it, see [Upgrading](./upgrade.md#one-service-or-several)). If the check can't reach GitHub, the
  versions just show uncoloured.
- **Chain:** stacks-core's and the API's heights, whether it's synced, peers.
- **Host:** disk and memory use, load, and the last hour of CPU and blocks.
- **PoX:** the stacking cycle, its phase, STX stacked, and signatures on the latest block.
- **Signer** (if running): blocks accepted and rejected, and response time.
- **Problems:** anything that needs a look, such as a container down, no new blocks, the API falling
  behind, no peers, a Bitcoin height that has stopped moving, or (with the release check) a newer
  release.

Keys: `l` opens a service's log (`w` shows only warnings and errors), `s`/`x`/`r`/`p` start, stop,
restart and pull, `u` updates (when a newer version is out), `e` saves the logs, and `q` quits and leaves
the stack running.

"Synced" means the latest block is under 5 minutes old. To compare with a public node instead, set
`SBD_UI_REFERENCE_API=https://api.hiro.so`. Without it, the dashboard makes no outside calls.

## Stopping

stacks-core stops first and gets up to `STACKS_SHUTDOWN_TIMEOUT` seconds (20 minutes) to finish cleanly.
Don't add `-t` to `down`: it would cut that short.

## Logs

`sbd logs export` saves each container's log, gzipped, to `exported-logs/<time>/`. Name services to
save only those (`sbd logs export api`), and use `--since 24h` for recent lines only. Without `sbd`, for
each service:

```bash
mkdir -p exported-logs/<time>
docker compose --profile '*' logs --no-color --no-log-prefix --timestamps <service> | gzip > exported-logs/<time>/<container>.log.gz
ls -lh exported-logs/<time>
```

## Delete this network's data

Empties the chainstate, API database and signer data for this network. It lists them and asks first.

```bash
docker compose --profile '*' down
docker compose run --rm reset      # --yes skips the question
# sbd: sbd stop && sbd reset
```

## Start from a snapshot

Restores the chainstate and API database from a [Hiro Archive](https://docs.hiro.so/hiro-archive)
snapshot instead of syncing from scratch. The stack must be stopped.

```bash
docker compose --profile '*' down
docker compose run --rm seed --dry-run     # shows the snapshot, its size, your free space and whether it fits
docker compose run --rm seed
# archives you already have, in SEED_DOWNLOAD_DIR:
docker compose run --rm seed --chainstate <file>.tar.zst --pgdump <file>.dump
# sbd: sbd stop && sbd seed && sbd start
```

On mainnet, one API index takes many hours to build. To start the stack without waiting, set
`SEED_DEFER_INDEXES=nft_events_asset_identifier_index` (or pass `--defer-index`; `sbd init` sets it on
mainnet). The index is then built in the background (`docker compose logs -f build-indexes`). Until
it's done, NFT queries by asset are slow, and **don't run `VACUUM` or `ANALYZE` on `nft_events`**: that
cancels the build and it starts over.

Before downloading, the seed checks there's room for the downloads and the restored data, and stops if
there isn't (`--force` tries anyway). `scripts/seed-chainstate.sh` runs the same job.

## Upgrade postgres to a new major

After raising `POSTGRES_VERSION` in `.env` (e.g. 16 to 17), upgrade the database before starting. The
new version can't read the old files.

```bash
docker compose --profile '*' down
docker compose run --rm pg-upgrade --dry-run   # versions, size and free space
docker compose run --rm pg-upgrade             # asks first
# sbd: sbd stop && sbd db upgrade
```

It builds the new database next to the old one and only swaps it in when everything has worked. It
uses a copy-on-write clone if your filesystem supports it, otherwise a full copy if there's room. If
not, it suggests `--mode link`, which needs no space, but you can't go back to the old database
afterwards. It can upgrade from the previous major (16 to 17); for older ones, start from a snapshot
instead.

## Download BNS data

Only needed when syncing **from scratch** with `BNS_IMPORT_DIR` set in `.env`. A snapshot already has
it.

```bash
docker compose run --rm bns     # sbd: sbd bns
```

## From `manage.sh`

`manage.sh` has been removed. Its commands map to:

| `./manage.sh` | Docker Compose | `sbd` |
|---|---|---|
| `-n <network> -a start [-f signer,proxy,monitoring]` | set `NETWORK` and `COMPOSE_PROFILES`, then `docker compose up -d` | `sbd start --network <network> --with signer` |
| `-a stop` | `docker compose --profile '*' down` | `sbd stop` |
| `-a restart` | `docker compose --profile '*' down`, then `docker compose up -d` | `sbd restart` |
| `-a logs` | `docker compose logs -f` | `sbd logs` |
| `-a pull` | `docker compose pull --ignore-buildable` | `sbd pull` |
| `-a reset` | `docker compose run --rm reset` | `sbd reset` |
| `bns` | `docker compose run --rm bns` | `sbd bns` |
| `status` | `docker compose ps` | `sbd status` |

To convert an install that used it, see [Upgrading](./upgrade.md#an-install-from-before-the-compose-layout).
Event replay (`-a export` / `-a import`) is gone too: start from a snapshot instead.
