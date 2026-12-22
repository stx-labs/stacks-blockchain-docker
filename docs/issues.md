# Common issues

`sbd doctor` checks the usual causes first: the Compose version, Docker, `.env`, how full your disks are,
memory, and services left running.

## stacks-core makes no progress and has no outbound peers

If stacks-core's log keeps saying "missing affirmed anchor stacks block", and
`curl -s localhost:20443/v2/neighbors` shows no outbound peers, your stacks-core is probably older than
a hard fork the network has activated: the other nodes no longer talk to it. Update to the current
release: `git pull`, then `sbd update --all` (see [Upgrading](./upgrade.md)).

## The API stays "unhealthy" while syncing from scratch

At first, the API logs "Unable to load PoX constants … No such chain tip", and its health check fails.
That's expected: the API waits until stacks-core has processed its first blocks, and starts once it has.

## "Connection broken; retrying" in stacks-core's log

stacks-core can't keep a connection to its Bitcoin node. With the default, `bitcoin.mainnet.stacks.org`,
that's usually because it's shared by many nodes and busy; stacks-core keeps retrying. Point `BTC_HOST` at
your own Bitcoin node if you can.

## Postgres: "No space left on device"

```
pq: could not resize shared memory segment "/PostgreSQL.2058389254" to 12615680 bytes: No space left on device
```

Despite the message, this is about memory, not disk. Raise `PG_SHMSIZE` in `.env` (default `256MB`).

## Port already in use

Something else on the host is using the port. Find it (e.g. `ss -ltnp | grep 3999`), then stop it or
change the port in `.env`.

## HTTPS works from outside, but not from your own network

Your domain points at your public IP, and many routers don't route traffic from inside back to it. Test
from outside (a phone on mobile data). For use at home, point the name at the host's local address in your
local DNS, or turn on "NAT loopback" on the router.

## Containers won't start

Docker sometimes gets stuck. Restart it and try again, e.g. `sudo systemctl restart docker`.

## The API and stacks-core are out of step

If stacks-core stops syncing and the API logs something like
`DB does not contain a parent block at height 1970`, the API's database no longer matches the chain. Start
both again from the same snapshot:

```bash
docker compose --profile '*' down
docker compose run --rm seed
docker compose up -d
# sbd: sbd stop && sbd seed && sbd start
```

To sync from scratch instead, run `docker compose run --rm reset` (or `sbd reset`) before starting.

## BNS data

Only needed when syncing from scratch: uncomment `BNS_IMPORT_DIR` in `.env` and run
`docker compose run --rm bns` (or `sbd bns`) first. A snapshot already includes it.
