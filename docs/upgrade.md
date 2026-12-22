# Upgrades

The image versions are set in `.env`: `STACKS_CORE_VERSION`, `STACKS_SIGNER_VERSION`,
`STACKS_BLOCKCHAIN_API_VERSION` and `POSTGRES_VERSION`. An older `.env` names the first one
`STACKS_BLOCKCHAIN_VERSION`: that still works, and `sbd update` or `sbd migrate` renames it.

## New versions

The easiest way is to take the versions pinned in `sample.env`, which CI checks together:

```bash
git pull
sbd plan update --all     # shows what changes
sbd update --all          # sets the versions, pulls and restarts
```

It keeps any version you've set newer, and doesn't touch `POSTGRES_VERSION`. It doesn't apply a version
you set yourself in `.env`: for that, use `sbd update <service>` ([One service, or several](#one-service-or-several)), or
`sbd pull && sbd restart` for everything.

Without `sbd`, set the versions in `.env`, then:

```bash
docker compose pull --ignore-buildable
docker compose --profile '*' down
docker compose up -d
```

On start, stacks-core and the API update their data. Some of these updates can't be undone: to go back to
an older version you need a backup or a snapshot. Some API releases migrate the database on their first
start, which can take a while on mainnet. Keep the signer and stacks-core versions the same.
`sbd update` refuses to go back to an older version unless you add `--allow-downgrade`, and so do
`sbd start` and `sbd restart` when `.env` was set back below what runs: an older stacks-core may not
start on data a newer one migrated (4.1.0 after 4.1.1 loops on "Parse error").

Read the release notes before upgrading. Some stacks-core releases are **hard forks**: they must be
installed before a given block, or stacks-core forks away from the network (stacks-core 4.1.0, for
example). To see when a new release is out, run `sbd ui` with `SBD_UI_CHECK_RELEASES=1`.

## One service, or several

To update just the API or the signer, and leave the rest running:

```bash
# set STACKS_BLOCKCHAIN_API_VERSION in .env, then
docker compose pull stacks-blockchain-api
docker compose run --rm config
docker compose up -d --no-deps --force-recreate stacks-blockchain-api
# sbd: sbd update stacks-blockchain-api --version <version>
```

While the API restarts, stacks-core waits, then catches up. `sbd update` works on a running service:
`stacks-blockchain`, `stacks-blockchain-api`, `stacks-signer` or `proxy` (or `node`, `api`, `signer`).
It won't update the signer past stacks-core's version: update stacks-core first, or both together. When
the signer isn't running, updating stacks-core sets the signer's version to match, so it starts in step
when you turn it on.

Several services in one go restart together, so stacks-core restarts once:
`sbd update node=4.1.1 signer=4.1.1 api=9.11.0`. Before replacing anything, `sbd update` checks the
config with the new stacks-core and signer; if a check fails, the old versions keep running.

In `sbd ui`, `u` does the same: it offers the newest of the version this repo pins and, with
`SBD_UI_CHECK_RELEASES=1`, the latest release, and `a` updates them all at once. It asks first and links
the release notes: read them, some releases are hard forks.

## A new postgres major

Raise `POSTGRES_VERSION`, then upgrade the database before starting. See
[Usage](./usage.md#upgrade-postgres-to-a-new-major).

```bash
docker compose --profile '*' down
docker compose run --rm pg-upgrade
docker compose up -d
# sbd: sbd stop && sbd db upgrade && sbd start
```

## A new major API version

If a new API major can't update its database, start again from a snapshot made with it:

```bash
docker compose --profile '*' down
# set the new versions in .env
docker compose run --rm seed --dry-run    # shows the matching snapshot
docker compose run --rm seed
docker compose up -d
# sbd: sbd stop && sbd seed && sbd start
```

If there's no matching snapshot yet, the seed says so. Wait for one, or sync from scratch.

## An install from before the compose layout

If you used `manage.sh`, `sbd migrate` converts your install. Your data stays where it is.

```bash
git pull
./scripts/build-sbd.sh
./sbd plan migrate        # shows what it will do
./sbd migrate
./sbd start
```

It:

- stops the old stack, stacks-core first;
- adds `COMPOSE_PROFILES` to `.env`, and lists the old settings you can delete;
- keeps the API and RPC ports open to other machines, as before (`API_BIND_ADDR` / `RPC_BIND_ADDR=0.0.0.0`).
  New installs keep them on this host only;
- moves your own settings from a hand-edited `Config.toml` to `Config.overrides.toml`. The old file is
  kept as `Config.toml.legacy`;
- adds the newer optional settings to `.env`, commented out, so you can see them.

Without `sbd`:

```bash
docker stop -t 1200 stacks-blockchain       # stacks-core first, with time to stop cleanly
docker compose -p compose-files down
# add COMPOSE_PROFILES=node,api to .env, and API_BIND_ADDR=0.0.0.0 and RPC_BIND_ADDR=0.0.0.0 to keep the ports open
docker compose run --rm config suggest --apply
docker compose up -d
```

Other changes from the old layout:

- The proxy is now Caddy (HTTP on port 80, HTTPS with `PROXY_TLS=1`). `NGINX_PROXY_PORT` is now
  `PROXY_HTTP_PORT`. To remove the old nginx container: `docker compose --profile '*' down --remove-orphans`.
- `POSTGRES_LOCAL=1` replaces `EXPOSE_POSTGRES`, and only opens postgres to this host.
- Monitoring is only reachable from this host.
- Event replay (`-a export` / `-a import`) is gone: use a snapshot instead.
