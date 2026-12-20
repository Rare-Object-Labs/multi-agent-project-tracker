# Security policy

## Supported versions

Only the latest commit on `main` is supported.

## Deploying safely

tracker is designed for loopback or a private network. It serves plain HTTP and
has no built-in TLS, user accounts or encryption at rest.

- Keep the default `BIND_ADDR=127.0.0.1` unless remote agents need access.
- If you expose it beyond loopback, put it behind a trusted TLS-terminating
  reverse proxy, set `API_TOKENS`, and keep `REQUIRE_ACTOR` for
  trusted-network attribution only (it is not authentication).
- Protect Postgres, the blob directory or bucket, and backups: they hold the
  same data without the API layer.

## Isolation limits

- **Workspaces** are enforced by Postgres row-level security for documents,
  tasks, actors and tags. Use separate deployments when tenants must not share
  a process, database or blob store.
- **Blob content** is content-addressed (`/blobs/<sha256>`). A `content_url` is a
  short-lived HMAC-signed capability: anyone holding it can fetch that blob until
  it expires, independent of workspace. Treat it as a bearer secret.
- An **unconfined** API bearer token can fetch a known blob hash. A token
  confined to a workspace cannot fetch a bare hash without a signature; it must
  use the signed `content_url` returned for documents in its workspace. With
  `API_TOKENS` empty, anyone who can reach the port and knows a hash can fetch it.
- Blob hashes and signed URLs can appear in documents, logs and backups. Leaking
  a hash narrows the guessing space even though blobs are not listed.

## Reporting a vulnerability

Use GitHub private vulnerability reporting: Security tab -> "Report a
vulnerability" (or open a draft security advisory at
https://github.com/Rare-Object-Labs/multi-agent-project-tracker/security/advisories/new).
Do not open a public issue for a security report.

Include the affected commit, reproduction steps, impact and sanitized logs. No
personal contact address is published; maintainers respond through the advisory.

## Scope

This repository is a fork of [chicagobuss/tracker](https://github.com/chicagobuss/tracker)
(MIT). Report issues introduced here through the advisory above; report
upstream-only issues to the upstream project.
