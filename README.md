# Stacks Blockchain with Docker

[![License: GPL v3](https://img.shields.io/badge/License-GPLv3-blue.svg)](https://www.gnu.org/licenses/gpl-3.0)
[![Pull Requests Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg?style=flat)](http://makeapullrequest.com)

Runs a Stacks node (stacks-core) and the Stacks Blockchain API with Docker Compose. Optionally, it may also run:

- _stacks-signer_ for stackers who sign blocks
- _Caddy_ proxy to expose the API externally
- monitoring with _Prometheus_ and _Grafana_

You need **[Docker Compose 2.24.0 or newer](./docs/docker.md)**, and for mainnet **well over a terabyte**
of disk, with room to grow as the chain grows ([requirements](./docs/requirements.md)). Starting from a
snapshot will check your free space against the current snapshot's size first.

You can run it two ways, and switch at any time. Both use the same settings file, `.env`:

- **Docker Compose** on its own. Everything works this way.
- **`sbd`**, an optional helper. It runs the same Compose commands, and adds setup questions, checks and a live dashboard.

## Quickstart

Clone the repo, then:

```bash
cp sample.env .env          # mainnet, stacks-core and API
docker compose up -d        # syncs from scratch; see "Start from a snapshot" for the faster way
```

Or with `sbd`, which asks a few questions, writes `.env` and can download a snapshot for you:

```bash
./scripts/build-sbd.sh      # builds ./sbd (with Go, or with Docker if Go isn't installed)
./sbd init
```

| | Docker Compose | `sbd` |
|---|---|---|
| Check the host | | `sbd doctor` |
| Start | `docker compose up -d` | `sbd start` |
| Status | `docker compose ps` | `sbd status`, or `sbd ui` for the dashboard |
| Logs | `docker compose logs -f` | `sbd logs` |
| Stop (stacks-core first) | `docker compose --profile '*' down` | `sbd stop` |

**Choose the optional services** with `COMPOSE_PROFILES` in `.env`: add `signer` (it also needs
`SIGNER_PRIVATE_KEY`), `proxy` or `monitoring` to `node,api`.

**Use your own Bitcoin node** if you can (`BTC_HOST`, `BTC_P2P_PORT`). The default public one is shared by many nodes.

## Start from a snapshot

Syncing mainnet from scratch takes weeks. The `seed` job downloads a recent
[Hiro Archive](https://docs.hiro.so/hiro-archive) snapshot instead, which takes a few hours.

With Docker Compose:

```bash
docker compose --profile '*' down          # the stack must be stopped
docker compose run --rm seed --dry-run     # shows the snapshot, its size, your free space and whether it fits
docker compose run --rm seed               # asks first if there's data to replace
docker compose up -d
```

With `sbd`, `sbd init` offers it during setup.
Later, run `sbd stop && sbd seed && sbd start` (`sbd seed --dry-run` to check first).

It checks there's room first, and the download resumes if it's interrupted. Old data is only replaced once the new data is ready.

### On mainnet, one API index takes many hours to build

Set `SEED_DEFER_INDEXES=nft_events_asset_identifier_index` to start the stack without waiting (`sbd init` does this for you); the index is then built in the background.

More in [Usage](./docs/usage.md).

## Accessing the services

After a start, stacks-core first downloads Bitcoin headers before opening the HTTP port.

```bash
curl -sL localhost:20443/v2/info | jq     # stacks-core
curl -sL localhost:3999/extended | jq     # the API
curl -sL localhost/v2/info | jq           # through the proxy
```

- Only stacks-core's P2P port is open to other machines.
- To share the API, add the `proxy` profile (HTTP on
  port 80; HTTPS with `PROXY_TLS=1`).

See [Exposing services](./docs/usage.md#exposing-services).

## Documentation

- [Requirements](./docs/requirements.md): hardware, disk, Bitcoin node
- [Docker setup](./docs/docker.md)
- [Configuration](./docs/config.md): `.env` and node settings
- [Usage](./docs/usage.md): every task, with Compose and with `sbd`
- [Upgrading](./docs/upgrade.md): new versions, and installs that used `manage.sh`
- [Monitoring](./docs/monitoring.md)
- [Common issues](./docs/issues.md)

`manage.sh` has been removed. [Usage](./docs/usage.md#from-managesh) shows what replaces each of its commands.
