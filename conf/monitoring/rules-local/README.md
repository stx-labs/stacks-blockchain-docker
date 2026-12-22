# Your own Prometheus alert rules

Put rule files (`*.yml`) here. Prometheus loads them next to the shipped ones in `../rules/`; `git pull`
never touches them (git ignores everything here but this file).

Check a file before restarting Prometheus (`docker compose restart prometheus`): an invalid rule file stops
it from starting.

    docker compose run --rm --no-deps --entrypoint promtool prometheus check rules /etc/prometheus/rules-local/<file>.yml

To change a shipped alert, copy it here under another name rather than editing `../rules/stacks.yml`.
