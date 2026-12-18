#!/usr/bin/env sh
# Launch Codex for a continuity project with a distinct actor.
# Project-scoped: does not edit ~/.codex/config.toml.
export CONTINUITY_ACTOR=codex-agent
: "${TRACKER_TOKEN_FILE:=$HOME/.secrets/tracker-token}"
export TRACKER_TOKEN_FILE
exec codex "$@"
