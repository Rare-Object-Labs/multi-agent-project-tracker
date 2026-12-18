# Launch Codex for a continuity project with a distinct actor.
# Project-scoped: does not edit ~/.codex/config.toml.
$env:CONTINUITY_ACTOR = 'codex-agent'
if (-not $env:TRACKER_TOKEN_FILE) {
  $env:TRACKER_TOKEN_FILE = Join-Path $HOME '.secrets/tracker-token'
}
& codex @args
exit $LASTEXITCODE
