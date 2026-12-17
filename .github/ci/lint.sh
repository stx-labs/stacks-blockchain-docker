#!/usr/bin/env bash
# Lint compose.yaml (dclint), every YAML file (yamllint) and the Dockerfiles (hadolint), each in a
# pinned image. Their settings: .dclintrc.yaml, .yamllint.yaml, .hadolint.yaml.
set -euo pipefail

REPO="$(cd -- "$(dirname "${0}")/../.." >/dev/null 2>&1 ; pwd -P)"
DCLINT=zavoloklom/dclint:3.1.0
YAMLLINT=1.38.0
PYTHON=python:3.13-alpine
HADOLINT=hadolint/hadolint:v2.15.1

fail=0
echo "== dclint compose.yaml"
docker run --rm -v "${REPO}:/app" -w /app "${DCLINT}" compose.yaml || fail=1
echo "== yamllint"
docker run --rm -e PIP_DISABLE_PIP_VERSION_CHECK=1 -v "${REPO}:/w" -w /w "${PYTHON}" \
	sh -c "pip install -q --root-user-action=ignore yamllint==${YAMLLINT} && yamllint -f parsable ." || fail=1
echo "== hadolint"
for f in "${REPO}"/tools/*/Dockerfile; do
	echo "-- ${f#"${REPO}"/}"
	docker run --rm -i -v "${REPO}/.hadolint.yaml:/.config/hadolint.yaml:ro" "${HADOLINT}" < "${f}" || fail=1
done
[ "${fail}" -eq 0 ] && echo "lint: ok"
exit "${fail}"
