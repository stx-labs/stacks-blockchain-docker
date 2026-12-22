# Changelog

What changes for you when you update this repo (`git pull`), newest first. There are no release tags:
each entry is dated by when it reached the default branch. **Action required** marks what you must do;
everything else applies on its own at the next start.

## Not yet on the default branch

- Your own Grafana dashboards and alert rules have a place that updates don't touch:
  `conf/monitoring/grafana/dashboards-local/` and `conf/monitoring/rules-local/` (ignored by git). If you
  edited the shipped dashboard or rule files, move your changes there ([Monitoring](./docs/monitoring.md)).
- The docs, `sbd`, the alerts and the Grafana dashboard say stacks-core for the node's software; the
  dashboard "Stacks node" is now "stacks-core". The service keeps its name, `stacks-blockchain`.

## 2026-12-18

- **No downloadable binaries or `sbd` image any more.** Build `sbd` from the checkout with
  `./scripts/build-sbd.sh`. Without Go, it builds in Docker, now for your system and CPU (a Mac used to
  get a Linux binary). **Action required** only if you used a downloaded `sbd` or the
  `ghcr.io/.../sbd` image: build it instead.

## 2026-12-17

- **`.env` only holds what you'd change.** How the services reach each other is fixed in `compose.yaml`.
  These settings are no longer read, and can be deleted from your `.env`: `DOCKER_NETWORK`, `GIT_TAG`,
  `NODE_ENV`, `PG_HOST`, `PG_PORT`, `STACKS_CHAIN_ID_DEFAULT`, `V2_POX_MIN_AMOUNT_USTX`,
  `STACKS_CORE_EVENT_PORT`, `STACKS_CORE_EVENT_HOST`, `STACKS_BLOCKCHAIN_API_HOST`,
  `STACKS_BLOCKCHAIN_API_DB`, `STACKS_CORE_RPC_HOST`, `STACKS_SIGNER_PORT`, `RUST_BACKTRACE`,
  `BTC_RPC_USER`, `BTC_RPC_PASS`, `BTC_RPC_PORT`, `TBTC_RPC_PORT`. The host ports and `PG_SHMSIZE` stay
  settings.
- `sbd start --with monitoring` (or `proxy`) adds it to a running stack without stopping stacks-core, and
  generates `GRAFANA_ADMIN_PASSWORD` if it's empty. Adding the signer, removing a service or changing
  network still needs `sbd restart`.
- Every image has an exact default version, also when `.env` doesn't set one (stacks-core, the signer and
  the API used to fall back to `latest`).
- `conf/proxy/` and its `Caddyfile` were created as root; the next start hands them back to you.
- `PG_USER` sets the database user (asked by `sbd init`). Set it before the first start or seed: changing
  it later doesn't change the database.
- `sbd ui`: a VERSION column, an optional check for newer releases (`SBD_UI_CHECK_RELEASES=1`), and a
  warning when the running stack differs from the checkout.
- **Action required: stacks-core 4.1.0 is the Epoch 4.1 hard fork** (pinned with signer 4.1.0 and API
  9.10.2). A node on an older version stops following the network once the fork activates: `git pull`,
  then `sbd update --all`, or set the versions in `.env` and restart ([Upgrading](./docs/upgrade.md)).

## 2026-11-13

- **The Compose layout replaces `manage.sh`, which is removed.** **Action required** for an install made
  with `manage.sh`: convert it with `sbd migrate`, or by hand
  ([Upgrading](./docs/upgrade.md#an-install-from-before-the-compose-layout)).
  [Usage](./docs/usage.md#from-managesh) lists what replaces each `manage.sh` command.

Earlier changes: see the git history.
