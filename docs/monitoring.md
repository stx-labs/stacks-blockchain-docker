# Monitoring

Optional Prometheus and Grafana, to see at a glance whether the chain, the containers and the host's
disk are healthy.

## Turn it on

Set a Grafana password and add `monitoring` to the profiles in `.env`:

```bash
GRAFANA_ADMIN_PASSWORD=<a strong password>
COMPOSE_PROFILES=node,api,monitoring
```

Then `docker compose up -d`, or `sbd start --with monitoring`, which also sets a password if there's none.
Either works on a running stack: stacks-core and the API keep running.

| | Address | |
|---|---|---|
| Grafana | http://127.0.0.1:3000 | user `admin`, password `GRAFANA_ADMIN_PASSWORD` (applied on every start) |
| Prometheus | http://127.0.0.1:9090 | targets and alerts |

Both are only reachable from this host. From another machine, use an SSH tunnel:
- `ssh -L 3000:127.0.0.1:3000 <host>`
- then open Grafana at [http://127.0.0.1:3000](http://127.0.0.1:3000).

## Dashboards

Grafana has three dashboards in the **Stacks** folder:

- **stacks-core:** heights, how far the API and signer are behind, peers, block rate, alerts.
- **Stacks containers:** CPU, memory, disk and network per container.
- **Stacks host:** disk space, memory and load.

The stacks-core panels stay empty for the first few minutes, while it downloads Bitcoin headers.

### Your own dashboards

The shipped dashboards are read-only, and updates (`git pull`) replace them. Don't edit their files in
`conf/monitoring/grafana/dashboards/`. To change one, either:

- **Save a copy in Grafana** ("Save as"). It's kept in Grafana's volume, so updates leave it alone, but it
  doesn't get the shipped improvements, and `docker compose down -v` deletes it.
- **Keep it as a file** in `conf/monitoring/grafana/dashboards-local/`. Git ignores that folder, so updates
  and `down -v` leave it alone; Grafana shows it in a **Local** folder. Give it its own `uid`
  ([details](../conf/monitoring/grafana/dashboards-local/README.md)).

Prometheus collects from stacks-core, the API, the signer (if running), postgres, the containers and the
host, and keeps 30 days of data (`PROMETHEUS_RETENTION`).

## Alerts

Alerts show in Prometheus (Alerts) and on the stacks-core dashboard:

| Alert | When |
|---|---|
| `StacksTipStalled` | no new Stacks block for 10 minutes |
| `StacksBurnchainStalled` | no new Bitcoin block for 2.5 hours |
| `StacksNoPeers` | no peers for 15 minutes |
| `StacksApiBehindNode` | the API more than 10 blocks behind for 10 minutes |
| `StacksSignerBehindNode` | the signer more than 5 blocks behind for 15 minutes |
| `StacksSignerRejecting` | the signer rejects more than half the proposals for 30 minutes |
| `StacksTargetDown` | something can't be scraped for 15 minutes |
| `ContainerRestarting`, `ContainerMemoryHigh` | a container keeps restarting, or uses over 90% of memory |
| `HostDiskSpaceLow` | a disk has less than 10% free |

Your own alert rules go in `conf/monitoring/rules-local/` (ignored by git, loaded next to the shipped ones).
Don't edit `conf/monitoring/rules/stacks.yml`: updates replace it
([details](../conf/monitoring/rules-local/README.md)).

### Notifications

To get alerts by webhook or email, set:

```bash
MONITORING_ALERTS=1
GRAFANA_ALERT_WEBHOOK_URL=https://ntfy.sh/<topic>    # any webhook: ntfy, chat bridges, incident tools
GRAFANA_ALERT_EMAIL=ops@example.org                  # also needs GRAFANA_SMTP_HOST, GRAFANA_SMTP_USER, GRAFANA_SMTP_PASSWORD, GRAFANA_SMTP_FROM
```

It needs at least one of the two, or the stack won't start. Notifications repeat every 4 hours while an
alert is firing.

## Options

| Setting | Default | |
|---|---|---|
| `MONITORING_GRAFANA` | `1` | `0` runs Prometheus without Grafana |
| `MONITORING_CONTAINER_METRICS` | `1` | `0` turns off per-container metrics (cAdvisor needs privileged mode) |
| `PROMETHEUS_RETENTION` | `30d` | how long data is kept |
| `PROMETHEUS_APP_SCRAPE_INTERVAL` | `15s` | how often stacks-core, the API and the signer are read |
| `GRAFANA_PORT` | `3000` | Grafana's port on this host |
| `PROMETHEUS_PORT` | `9090` | Prometheus's port on this host |
| `PROMETHEUS_VERSION` | the version in `sample.env` | Prometheus's image version |
| `GRAFANA_VERSION` | the version in `sample.env` | Grafana's image version |
| `CADVISOR_VERSION` | the version in `sample.env` | cAdvisor's image version (per-container metrics) |
| `NODE_EXPORTER_VERSION` | the version in `sample.env` | node-exporter's image version (host metrics) |
| `POSTGRES_EXPORTER_VERSION` | the version in `sample.env` | postgres-exporter's image version |

Use `0` and `1`, not `true` and `false`.

Mainnet and testnet keep separate metrics and Grafana settings, so a host that runs one and then the
other shows each network's own history. `docker compose down -v` deletes them for the network in
`.env`.

On Docker Desktop, the host figures describe Docker's virtual machine, not your computer.
