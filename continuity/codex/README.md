# Codex actor scoping

B's historical checkpoint and task result are attributed to `chatgpt`. That
history is **not** rewritten. Future Codex sessions should identify as
`codex-agent` instead.

Codex loads configuration from `~/.codex/config.toml` (global). This workflow
does not modify that file. Instead it uses two project-scoped mechanisms:

1. `CONTINUITY_ACTOR` is read only by the continuity CLI (precedence: `--actor`
   flag, `CONTINUITY_ACTOR`, project `continuity.json` `actor`, legacy
   `TRACKER_ACTOR`, then `opencode-agent`).
2. The launchers below set `CONTINUITY_ACTOR=codex-agent` for the Codex process
   and its children.

```powershell
# PowerShell
./codex-agent.ps1 --cd C:/path/to/project
```

```bash
# POSIX shell
./codex-agent.sh --cd /path/to/project
```

This affects checkpoint writes made through the continuity workflow. A direct
Tracker MCP call still uses whatever `X-Actor` header that MCP connection was
configured with; changing that connection is outside this repository's scope
and must not be done by editing unrelated global configuration.

No token is read or embedded here; `continuity.json` keeps only a token file
path.
