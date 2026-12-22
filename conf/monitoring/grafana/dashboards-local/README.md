# Your own Grafana dashboards

Put dashboard JSON files here. Grafana shows them in its **Local** folder; `git pull` never touches them
(git ignores everything here but this file), and they survive `docker compose down -v`.

- The files are the source: edit the file, then restart Grafana (`docker compose restart grafana`). Edits
  made in Grafana can't be saved over them.
- Each dashboard needs its own `uid`. To start from a shipped dashboard, copy its file from `../dashboards/`
  and change `uid` and `title`, or export a copy from Grafana (Share → Export → Save to file).
