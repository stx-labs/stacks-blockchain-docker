#!/usr/bin/env bash
# The repo's own rules for compose.yaml (AGENTS.md), checked on what Compose renders, for both networks
# with every profile and POSTGRES_LOCAL=1:
#
#   - nothing is exposed by default: published ports bind to 127.0.0.1, except stacks-core's P2P port
#     and the proxy (its profile is the choice to serve HTTP)
#   - every image has an exact version, also when .env doesn't set it; a version default in
#     compose.yaml matches sample.env's
#   - privileged mode, host PID or network, devices and host /var/run only for the exporters that need them
#   - every variable compose.yaml reads is in sample.env and mentioned in the docs (an older name kept as
#     a fallback, ${NEW:-${OLD:-default}}, only in the docs)
set -euo pipefail

REPO="$(cd -- "$(dirname "${0}")/../.." >/dev/null 2>&1 ; pwd -P)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
export USER_ID=1000

for n in mainnet testnet; do
	cp "${REPO}/sample.env" "${TMP}/.env"
	NETWORK="${n}" COMPOSE_PROFILES='*' POSTGRES_LOCAL=1 docker compose --env-file "${TMP}/.env" \
		-f "${REPO}/compose.yaml" config --format json > "${TMP}/${n}.json"
	## No versions in .env: the defaults in compose.yaml decide
	grep -vE '^[A-Z_]+_VERSION=' "${REPO}/sample.env" > "${TMP}/.env"
	NETWORK="${n}" COMPOSE_PROFILES='*' POSTGRES_LOCAL=1 docker compose --env-file "${TMP}/.env" \
		-f "${REPO}/compose.yaml" config --format json > "${TMP}/${n}-defaults.json"
done

python3 -I - "${REPO}" "${TMP}" <<'EOF'
import json, os, re, sys

repo, tmp = sys.argv[1], sys.argv[2]
fails = []

# Published ports: (service, container port) allowed on every address
open_ports = {("stacks-blockchain", 20444), ("proxy", 80), ("proxy", 443)}
# Services that may run privileged, share the host's PID or network, or mount host paths under /var/run
host_access = {"cadvisor", "node-exporter"}

for net in ("mainnet", "testnet"):
    for which in ("", "-defaults"):
        svcs = json.load(open(os.path.join(tmp, f"{net}{which}.json")))["services"]
        for name, s in sorted(svcs.items()):
            image = s.get("image", "")
            repo_part, _, tag = image.rpartition(":")
            if not repo_part or "/" in tag or tag == "latest":
                fails.append(f"{net}{which}: {name}: image {image!r} has no exact version")
            if which:
                continue
            for p in s.get("ports", []):
                ip = p.get("host_ip") or "0.0.0.0"
                if ip != "127.0.0.1" and (name, p["target"]) not in open_ports:
                    fails.append(f"{net}: {name}: port {p['target']} published on {ip}, not 127.0.0.1")
            if name not in host_access:
                if s.get("privileged") or s.get("pid") == "host" or s.get("network_mode") == "host" or s.get("devices"):
                    fails.append(f"{net}: {name}: privileged, host PID/network or devices")
                for v in s.get("volumes", []):
                    if v.get("type") == "bind" and v.get("source", "").startswith(("/var/run", "/run/docker")):
                        fails.append(f"{net}: {name}: mounts {v['source']} from the host")

# Variables: ${VAR} and ${VAR:-default}, not $${...} (escaped for the container's shell)
compose = open(os.path.join(repo, "compose.yaml")).read()
sample = open(os.path.join(repo, "sample.env")).read()
docs = open(os.path.join(repo, "README.md")).read() + "".join(
    open(os.path.join(repo, "docs", f)).read() for f in sorted(os.listdir(os.path.join(repo, "docs"))) if f.endswith(".md"))
# A setting's older name, read as the fallback of its current one (${NEW:-${OLD:-default}}): kept out of
# sample.env on purpose, but still mentioned in the docs
legacy = {"STACKS_BLOCKCHAIN_VERSION": "STACKS_CORE_VERSION"}
for m in re.finditer(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*)(?::?[-?]([^}]*))?\}", compose):
    var, default = m.group(1), m.group(2)
    nested = re.match(r"\$\{([A-Z][A-Z0-9_]*):?-(.*)$", default or "")
    if nested and nested.group(1) in legacy:
        old, default = nested.group(1), nested.group(2)
        if legacy[old] != var:
            fails.append(f"{old}: listed as the older name of {legacy[old]}, but read as {var}'s fallback")
        if not re.search(rf"\b{old}\b", docs):
            fails.append(f"{old}: the older name of {var}, not mentioned in README.md or docs/")
    s = re.search(rf"^#? ?{var}=(.*)$", sample, re.M)
    if not s:
        fails.append(f"{var}: read by compose.yaml, missing from sample.env")
    elif var.endswith("_VERSION") and default is not None and default != s.group(1).strip():
        fails.append(f"{var}: compose.yaml's default {default!r} differs from sample.env's {s.group(1).strip()!r}")
    if not re.search(rf"\b{var}\b", docs):
        fails.append(f"{var}: read by compose.yaml, not mentioned in README.md or docs/")

for f in sorted(set(fails)):
    print("FAIL", f)
print("compose rules:", "ok" if not fails else f"{len(set(fails))} failed")
sys.exit(1 if fails else 0)
EOF
