# Requirements

- [Docker](./docker.md) 20.10.12 or newer, with Compose 2.24.0 or newer
- [git](https://git-scm.com/downloads)

`sbd doctor` checks the software, memory, CPUs and how full your disks are. It only warns; nothing is
blocked.

## Host

| | Testnet | Mainnet, stacks-core only | Mainnet, stacks-core and API |
|---|---|---|---|
| Memory for Docker | 4 GB | 4 GB | 8 GB or more |
| CPUs | 2 | 2 | 4 or more |
| Disk | tens of GB | over half a terabyte | well over a terabyte |

The chain grows constantly, so leave plenty of room to spare. Starting from a snapshot needs extra
space for its downloads while it runs; they're deleted afterwards. The seed checks the current
snapshot's size against your free space before it starts: `docker compose run --rm seed --dry-run`
shows the numbers and whether they fit.

To keep the data on another disk, set `DATA_ROOT` in `.env` (or `STACKS_DATA_DIR`, `POSTGRES_DATA_DIR`
and `SIGNER_DATA_DIR` for each part).

## Bitcoin node

**Use your own Bitcoin node if you can**, and set `BTC_HOST` and `BTC_P2P_PORT` to it.
The default, `bitcoin.mainnet.stacks.org`, is shared by many nodes and is often busy,
which can make the first sync much slower.

A pruned Bitcoin node works if you start from a snapshot. Syncing from scratch needs every Bitcoin block
starting from block 666,050.

## Behind a NAT

Behind a NAT, stacks-core connects out to other nodes, but they can't connect in. That works without any
setup, but stacks-core depends only on the peers it found, so occasionally it can fall behind for a few
minutes. Allowing connections in on the P2P port (20444) gives it more peers.

To let other nodes connect in:

1. Forward TCP port 20444 (`STACKS_CORE_P2P_PORT`) on your router to this host.
2. Set `STACKS_P2P_ADDRESS` in `.env` to the address they should use, e.g. `<your public IP>:20444`.
3. Delete stacks-core's list of peers, which still has the old address, then start again. stacks-core
   rebuilds it in a few seconds:
   ```bash
   sbd stop
   sudo rm -f persistent-data/mainnet/stacks-blockchain/*/peer.sqlite*
   sbd start
   ```
   On testnet, use `persistent-data/testnet/...`.
   **If you set `DATA_ROOT` or `STACKS_DATA_DIR`, use that path instead**

Other nodes connecting in then show up under `inbound` in `curl -s localhost:20443/v2/neighbors`.

## Docker Desktop (Mac, Windows)

Docker Desktop reads and writes your files much more slowly than Linux does, and a blockchain does a lot
of both. Testnet is fine, but use Linux for mainnet. On Windows, keep the checkout inside WSL, not on
`C:\`.
