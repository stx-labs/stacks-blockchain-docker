# Configuration

All settings are read from `.env`, which starts as a copy of [`sample.env`](../sample.env). `sample.env` also explains each setting.

*Note*:

To move the stacks-core, signer and API images to the versions in `sample.env` (checked together by CI), `git pull`, then `sbd update --all`
([Upgrading](./upgrade.md)).

`sbd init` asks for `PG_USER`, and generates `AUTH_TOKEN`, `PG_PASSWORD` (and with monitoring, `GRAFANA_ADMIN_PASSWORD`).

How the services reach each other (their names and internal ports) is
fixed in `compose.yaml` and is not directly configurable.

## stacks-core and signer settings

`conf/<network>/Config.toml` (stacks-core) and `Signer.toml` (the signer) are **generated** on every start from `.env` and the templates in `conf/<network>/`. **Don't edit them: the next start overwrites them.**

To persist custom config settings, set them in the following files, which take precedence over generated settings:

- `conf/<network>/Config.overrides.toml` for stacks-core.
- `conf/<network>/Signer.overrides.toml` for the signer.

stacks-core checks the config, and stops with a message if a setting is rejected.

stacks-core sends each block to the API (and to the signer, if running), and waits until it's taken. So
if the API is down, stacks-core pauses until it's back (see `API_OBSERVER_TIMEOUT_MS` below).

Any older hand-edited `Config.toml` is kept as `Config.toml.legacy`; `sbd migrate` moves your settings from it into `Config.overrides.toml` ([Upgrading](./upgrade.md#an-install-from-before-the-compose-layout)).

The templates come from stacks-core's own samples (`conf/upstream/`). Update them with `tools/sync-upstream-conf.sh`.

## Settings you may want to change

| Setting | What it does | Default |
|---|---|---|
| `NETWORK` | `mainnet` or `testnet` | `mainnet` |
| `COMPOSE_PROFILES` | The services to run: `node,api`, plus any of `signer`, `proxy`, `monitoring` | `node,api` |
| `DATA_ROOT` | Where the data goes | `./persistent-data` |
| `STACKS_DATA_DIR` | Stacks blockchain data | under `DATA_ROOT` |
| `POSTGRES_DATA_DIR` | Postgres data | under `DATA_ROOT` |
| `SIGNER_DATA_DIR` | Signer data | under `DATA_ROOT` |
| `BTC_HOST` | The Bitcoin node to follow. *Use your own if you can* | `bitcoin.mainnet.stacks.org` |
| `BTC_P2P_PORT` | P2P port of the Bitcoin node | `8333` |
| `TBTC_HOST` | The Bitcoin testnet node to follow | `bitcoin.regtest.hiro.so` |
| `TBTC_P2P_PORT` | P2P port of the Bitcoin testnet node | `18444` |
| `STACKS_P2P_ADDRESS` | The address other nodes can reach yours on (`host:port`). Leave it empty behind NAT ([details](./requirements.md#behind-a-nat)) | empty |
| `SIGNER_PRIVATE_KEY` | Mainnet signer's key, if you run one | empty |
| `TESTNET_SIGNER_PRIVATE_KEY` | Testnet signer's key, if you run one | empty |
| `AUTH_TOKEN` | Shared secret between stacks-core and the signer. `sbd init` generates one | `1234` |
| `API_BIND_ADDR` | Address the API (3999) listens on. `0.0.0.0` opens it to other machines | `127.0.0.1` |
| `RPC_BIND_ADDR` | Address stacks-core's RPC (20443) listens on. `0.0.0.0` opens it to other machines | `127.0.0.1` |
| `STACKS_BLOCKCHAIN_API_PORT` | The API's port on this host. Change it if other software uses it | `3999` |
| `STACKS_CORE_RPC_PORT` | stacks-core's RPC port on this host | `20443` |
| `STACKS_CORE_P2P_PORT` | stacks-core's P2P port, open to other nodes | `20444` |
| `NODE_METRICS_PORT` | stacks-core's metrics port on this host | `9153` |
| `SIGNER_METRICS_PORT` | The signer's metrics port on this host | `9154` |
| `PROXY_HTTP_PORT` | The proxy's HTTP port | `80` |
| `PROXY_HTTPS_PORT` | The proxy's HTTPS port. Keep 443: the HTTP redirect and Let's Encrypt both expect it | `443` |
| `PROXY_BIND_ADDR` | The address the proxy listens on. `0.0.0.0` is every interface | `0.0.0.0` |
| `PROXY_TLS` | `1` adds HTTPS on `PROXY_HTTPS_PORT`, and HTTP then redirects to it ([details](./usage.md#exposing-services)) | off |
| `PROXY_DOMAIN` | With `PROXY_TLS=1`, the domain to get a Let's Encrypt certificate for. It must point at this host, and ports 80 and 443 must be reachable from the internet. Empty: a self-signed certificate | empty |
| `PROXY_ACME_EMAIL` | Optional: the email Let's Encrypt writes to about expiring certificates | empty |
| `PG_USER` | The Postgres database user. **Set before the first start or seed**: after that, edits do not change the database | `postgres` |
| `PG_PASSWORD` | The Postgres database password. **Set before the first start or seed**: after that, edits do not change the database | `postgres` |
| `PG_DATABASE` | The Postgres database name. Any name works, also when starting from a snapshot | `postgres` |
| `PG_SCHEMA` | The schema the API uses | `public` |
| `PG_SHMSIZE` | Postgres's shared memory. Raise it if postgres logs "No space left on device" ([details](./issues.md#postgres-no-space-left-on-device)) | `256MB` |
| `POSTGRES_LOCAL` | `1` lets tools on this host reach the database (e.g. `psql`) | `0` |
| `POSTGRES_LOCAL_PORT` | Local Postgres port if `POSTGRES_LOCAL` is set to `1` | `5432` |
| `GRAFANA_ADMIN_PASSWORD` (and other monitoring settings) | See [Monitoring](./monitoring.md) | |
| `SBD_UI_REFERENCE_API` | `sbd ui`: compare with a public node's height, e.g. `https://api.hiro.so` | empty |
| `SBD_UI_CHECK_RELEASES` | `sbd ui`: `1` checks hourly for newer stacks-core, signer and API releases | empty |
| `SEED_DEFER_INDEXES` | API indexes (comma-separated) to build in the background after the stack starts, instead of during a snapshot's restore. `sbd init` sets the slow NFT index on mainnet ([details](./usage.md#start-from-a-snapshot)) | empty |
| `SEED_DOWNLOAD_DIR` | Where snapshots are downloaded, and where your own archives are looked for. Downloads are deleted after a successful seed | `./persistent-data/seed-downloads` |
| `SEED_CONNECTIONS` | Parallel connections per file while downloading a snapshot. 4 fills a 1 Gbit/s link | `4` |
| `SEED_RESTORE_JOBS` | Parallel jobs restoring the API database from a snapshot | the CPU count, at most 8 |
| `SEED_PG_MAINTENANCE_MEM` | Memory postgres may use per index build while restoring a snapshot | `1GB` |
| `STACKS_CORE_VERSION` | stacks-core image version (`STACKS_BLOCKCHAIN_VERSION` before, still read). To change it: `sbd update stacks-blockchain --version <version>` | the version in `sample.env` |
| `STACKS_SIGNER_VERSION` | stacks-signer image version. Keep it on stacks-core's version, updating stacks-core first: `sbd update stacks-signer --version <version>` | the version in `sample.env` |
| `STACKS_BLOCKCHAIN_API_VERSION` | stacks-blockchain-api image version. To change it: `sbd update stacks-blockchain-api --version <version>` | the version in `sample.env` |
| `CADDY_VERSION` | The proxy's image version (Caddy) | the version in `sample.env` |
| `NGINX_VERSION` | The image version for `POSTGRES_LOCAL` (nginx) | the version in `sample.env` |
| `POSTGRES_VERSION` | The postgres major. Raising it needs a database upgrade ([details](./usage.md#upgrade-postgres-to-a-new-major)) | `17` |
| `STACKS_LOG_DEBUG` | Verbose stacks-core logs | `0` |
| `STACKS_LOG_JSON` | JSON stacks-core logs | `0` |
| `STACKS_SHUTDOWN_TIMEOUT` | Seconds stacks-core gets to stop cleanly. Keep the default | `1200` |
| `API_OBSERVER_TIMEOUT_MS` | How long stacks-core waits for the API to take a block. Keep it at 60 s or more | `60000` |
| `STACKS_API_ENABLE_FT_METADATA` | Store fungible token metadata in the API (commented out) | off |
| `STACKS_API_ENABLE_NFT_METADATA` | Store NFT metadata in the API (commented out) | off |
| `BNS_IMPORT_DIR` | Import legacy BNS data when syncing from scratch (commented out) | `/bns-data` |
