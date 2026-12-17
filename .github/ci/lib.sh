#!/usr/bin/env bash
# Shared helpers for .github/ci/*.sh. Source it; expects REPO and TMP to be set.

# Pinned value from sample.env (never the user's .env)
pin() { sed -n "s/^${1}=//p" "${REPO}/sample.env" | tail -1; }

# Throwaway signer key, valid secp256k1 scalar; only used to render a checkable Signer.toml
TEST_SIGNER_KEY="0000000000000000000000000000000000000000000000000000000000000001"

# copy_repo <dest>: tracked plus new (not ignored) files, so uncommitted work is tested as well;
# never .env, conf/*/Config.toml or persistent-data/
copy_repo() {
	mkdir -p "${1}"
	# skip index entries already deleted in the working tree
	(cd "${REPO}" && git ls-files -z --cached --others --exclude-standard \
		| while IFS= read -r -d '' f; do [ -e "${f}" ] && printf '%s\0' "${f}"; done \
		| xargs -0 tar cf -) | tar xf - -C "${1}"
}

# isolate <project> <file>: a compose override with the project's own network and volume names.
# compose.yaml fixes them (the `stacks` network, stacks-blockchain-docker_*-<network> volumes) so a
# user's stack keeps them across checkouts; without this, a test on a host with a real stack would join
# its network, and `down -v` would delete its Prometheus, Grafana and proxy volumes.
isolate() {
	cat > "${2}" <<EOF
networks:
  default: {name: ${1}}
volumes:
  prometheus-data: {name: ${1}_prometheus-data}
  grafana-data: {name: ${1}_grafana-data}
  proxy-data: {name: ${1}_proxy-data}
  proxy-config: {name: ${1}_proxy-config}
EOF
}

# render <workdir> <network> <profiles>
#   Copies the repo into <workdir> (copy_repo), creates .env from sample.env and runs the compose
#   `config` job, which renders conf/<network>/Config.toml (and Signer.toml with the signer profile)
#   exactly as `docker compose up` does.
render() {
	local work="${1}" network="${2}" profiles="${3}"
	copy_repo "${work}"
	{
		cat "${work}/sample.env"
		echo "NETWORK=${network}"
		echo "COMPOSE_PROFILES=${profiles}"
		echo "SIGNER_PRIVATE_KEY=${TEST_SIGNER_KEY}"
		echo "TESTNET_SIGNER_PRIVATE_KEY=${TEST_SIGNER_KEY}"
	} > "${work}/.env"
	isolate sbd-render "${work}/isolate.yaml"
	(cd "${work}" && docker compose -p sbd-render -f compose.yaml -f isolate.yaml run --rm --quiet-pull config \
		&& docker compose -p sbd-render -f compose.yaml -f isolate.yaml down >/dev/null 2>&1)
}
