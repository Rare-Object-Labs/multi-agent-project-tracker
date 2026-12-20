# Contributing

- **Build from source:** `cp .env.example .env`, then
  `docker compose up -d --build --wait` (or `make deploy`), and
  `scripts/smoke.sh`.
- **Tests:** `make test` (Go + Postgres), `make test-docker` (containers only),
  and `cd continuity && npm test`.
- Keep changes focused, add tests for behavior changes, and never weaken or skip
  existing tests.
- Never commit real secrets, tokens, or real task/project data. Use fictional
  UUIDs and names in tests and docs; `.env` stays gitignored.
- Preserve the MIT license and upstream attribution
  ([chicagobuss/tracker](https://github.com/chicagobuss/tracker)).
- Security reports: see [SECURITY.md](SECURITY.md) - do not open a public issue.
