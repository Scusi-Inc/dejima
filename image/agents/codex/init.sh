#!/usr/bin/env bash
# Codex CLI shim — runs inside the island when DEJIMA_AGENT=codex.
#
# Responsibilities:
#   1. Copy host Codex credentials into the agent's writable .codex dir.
#   2. Drop an AGENTS.md template into the workspace if none exists.
#   3. Install a notify hook so Codex turn-complete events flow into dejimad
#      (mirrors the Claude Code hook → agent.* events → TUI / webhooks).

set -euo pipefail

HOST_CODEX="/opt/host/codex"
HOME_CODEX="$HOME/.codex"
mkdir -p "$HOME_CODEX" "$HOME_CODEX/hooks"

# --- the binary actually being there ---------------------------------------
#
# codex ships its executable as an OPTIONAL per-platform npm dependency
# (@openai/codex-linux-arm64 and friends), and `npm install -g` SUCCEEDS WHEN AN
# OPTIONAL DEPENDENCY FAILS — that is npm's designed behaviour. So an image can
# build green with a codex that dies on first use:
#
#   Error: Missing optional dependency @openai/codex-linux-arm64.
#   Reinstall Codex: npm install -g @openai/codex@latest
#
# An operator hit exactly that: island up, agent "installed", binary absent, and
# nothing they could do at agent-creation time would have fixed it.
#
# The Dockerfile now verifies both CLIs at build time, but that only protects
# IMAGES BUILT AFTER IT. This repairs the ones already out there, at the moment
# the agent starts, which is the last point before a person meets the failure.
#
# Not fatal if it cannot be fixed: a codex that starts and complains is more
# useful than an island that refuses to come up, and the operator gets the exact
# command rather than an npm traceback.
if ! codex --version >/dev/null 2>&1; then
    echo "dejima: codex's platform binary is missing — reinstalling …" >&2
    if npm install -g @openai/codex@latest >/dev/null 2>&1 && codex --version >/dev/null 2>&1; then
        echo "dejima: codex reinstalled ($(codex --version 2>/dev/null))" >&2
    else
        echo "dejima: could not repair codex automatically." >&2
        echo "dejima: run this in the island, then restart the agent:" >&2
        echo "dejima:     npm install -g @openai/codex@latest" >&2
    fi
fi

# --- a dead daemon's pid files wedge every later start ----------------------
#
# codex runs a background app-server and tracks it with pid files under
# ~/.codex/app-server-daemon. On start it reads them, concludes a daemon is
# already up, and waits for a control socket that will never appear:
#
#     Error: app server did not become ready on
#     /home/dejima/.codex/app-server-control/app-server-control.sock
#
# A pid file outlives its process whenever the daemon dies without cleaning up
# — an OOM kill, a full filesystem, a container stopped mid-write. Observed on
# an island at 92% disk on a VM with no swap: two of codex's databases carried
# dirty -wal files (the signature of an unclean shutdown) and daemon.pid named
# a process that no longer existed.
#
# Nothing recovers from this, and it is PERMANENT: every later start reads the
# same file and fails the same way. Reinstalling codex does not help, because
# the stale file is state, not code. What the operator sees is the agent
# exiting the instant it launches, forever.
#
# So check the PROPERTY, not the provenance: a pid file whose process is gone
# is stale whatever killed it. This mirrors the config repair below and the
# binary repair above — the shapes keep recurring because the island is where
# a process dies and nobody is watching.
#
# A LIVE pid is left strictly alone. PIDs are reused, so a stale file can name
# some unrelated live process; leaving it is the conservative error, because
# the alternative is deleting the pid file of a daemon that is working.
clear_stale_app_server_pids() {
    local dir="$HOME_CODEX/app-server-daemon" f pid
    [[ -d "$dir" ]] || return 0
    for f in "$dir/daemon.pid" "$dir/daemon-updater.pid" \
             "$dir/app-server.pid" "$dir/app-server-updater.pid"; do
        [[ -f "$f" ]] || continue
        pid=$(tr -dc '0-9' < "$f" 2>/dev/null | head -c 12)
        if [[ -z "$pid" ]] || ! kill -0 "$pid" 2>/dev/null; then
            rm -f "$f"
            echo "dejima: cleared a stale codex app-server pid file ($(basename "$f"))" >&2
        fi
    done
}
clear_stale_app_server_pids

# --- credentials -----------------------------------------------------------
#
# TWO MODES, AND THE HOST CONFIG BELONGS TO ONLY ONE OF THEM.
#
# Default (no provider assigned): this agent is the operator's ChatGPT login,
# so the host's auth and config come along — that is the whole point.
#
# Provider assigned (`dejima agent add --provider local`, say): this agent is
# pointed at a model endpoint of its own, and the host's config.toml is now
# actively wrong. An operator who set up Ollama behind a LiteLLM proxy had a
# host config naming `env_key = "LITELLM_API_KEY"`; it was copied into every
# island, and Codex there refused to start:
#
#     Missing environment variable: `LITELLM_API_KEY`.
#
# The island does not have that variable and should not — it is a different
# environment, which is the product working. But nothing said so, and the
# error names a variable the operator never set in the island and cannot see
# where it came from. So a provider-backed codex does not inherit the host's
# config; it gets one written for the provider it was given. auth.json still
# comes across: harmless when unused, and it keeps a ChatGPT fallback working
# if the provider is later removed.
HOST_FILES=(auth.json credentials.json config.toml)
if [[ -n "${DEJIMA_PROVIDER:-}" ]]; then
    HOST_FILES=(auth.json credentials.json)
fi
if [[ -d "$HOST_CODEX" ]]; then
    for f in "${HOST_FILES[@]}"; do
        if [[ -f "$HOST_CODEX/$f" && ! -f "$HOME_CODEX/$f" ]]; then
            cp "$HOST_CODEX/$f" "$HOME_CODEX/$f"
        fi
    done
fi

# --- a config that cannot work here ----------------------------------------
#
# THE ONE CHECK THAT DOES NOT CARE HOW THE FILE GOT HERE.
#
# Everything above is about not copying the wrong config in. That is worth
# doing and it is not sufficient, because a config.toml arrives by more routes
# than the copy: one copied before any of this shipped and still sitting in the
# island's home volume (nothing below ever overwrites an existing file), one an
# operator wrote by hand, one left by a provider that has since been removed.
# Each of those was a separate bug report and each got a separate fix aimed at
# its own route.
#
# So check the PROPERTY instead of the provenance. Codex reads its key from the
# variable named by `env_key`, and a config selecting a provider whose env_key
# is unset in this island cannot start — that is decidable here, at agent start,
# without knowing where the file came from:
#
#     Missing environment variable: `LITELLM_API_KEY`.
#
# An operator running Ollama behind a LiteLLM proxy had that variable on the
# host and never in the island, which is the boundary working as intended. The
# error names a variable they never set here and gives no hint where it came
# from.
#
# Moved aside, never deleted: it is the operator's file, it is the only copy of
# whatever they had configured, and the path is printed so they can look.
config_selects_missing_env() {
    local cfg="$1" prov key
    [[ -f "$cfg" ]] || return 1
    prov=$(sed -n 's/^[[:space:]]*model_provider[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$cfg" | tail -1)
    [[ -n "$prov" ]] || return 1
    # env_key from THAT provider's table only: a config may define several, and
    # the ones not selected are irrelevant to whether codex can start.
    key=$(sed -n "/^\[model_providers\.${prov}\]/,/^\[/p" "$cfg" |
        sed -n 's/^[[:space:]]*env_key[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
    [[ -n "$key" ]] || return 1
    [[ -z "${!key:-}" ]]
}

if config_selects_missing_env "$HOME_CODEX/config.toml"; then
    mv "$HOME_CODEX/config.toml" "$HOME_CODEX/config.toml.unusable"
    echo "dejima: ~/.codex/config.toml selected a model provider whose API-key" >&2
    echo "dejima: variable is not set in this island, so codex could not start." >&2
    echo "dejima: moved it to ~/.codex/config.toml.unusable and wrote a working one." >&2
    echo "dejima: to use that endpoint here, add the key with: dejima secret set <island> <VAR>" >&2
fi

# --- sandbox ---------------------------------------------------------------
#
# THE ISLAND IS THE SANDBOX. Codex ships its own, built on bubblewrap, and
# bubblewrap cannot work in here:
#
#   bwrap: No permissions to create a new namespace, likely because the kernel
#   does not allow non-privileged user namespaces.
#
# A container does not grant unprivileged user namespaces, so bwrap fails on
# every command. Codex then falls back to asking the operator to approve each
# one individually — an agent that stops at `dejima msg poll` to ask permission
# is not usable, and the operator hit exactly that.
#
# Installing bubblewrap does not fix it: the binary was never the problem, the
# namespace privilege is, and granting THAT to the container would weaken the
# boundary Dejima exists to provide in order to run a second, redundant one
# inside it.
#
# So tell codex it is already contained. This is not a relaxation of Dejima's
# containment — the container, its own network namespace, the egress proxy and
# the Port broker are all unchanged. It is declining to nest a sandbox inside a
# sandbox when the inner one cannot run.
#
# Only when the operator has not supplied their own config: a config.toml copied
# from the host is their decision and is left alone.
if [[ ! -f "$HOME_CODEX/config.toml" && -n "${DEJIMA_PROVIDER:-}" && -n "${OPENAI_BASE_URL:-}" ]]; then
    # Provider-backed: point Codex at the endpoint Dejima resolved, reading the
    # key from OPENAI_API_KEY — the shape registerLocalProvider materializes and
    # the one every OpenAI-compatible agent here already reads. env_key names a
    # variable the island actually has, which is the whole fix.
    {
        echo "# Written by Dejima for provider '${DEJIMA_PROVIDER}'."
        echo "#"
        echo "# Delete or edit this file to use your own settings; Dejima will not"
        echo "# rewrite it. Removing the agent's provider restores the host config."
        echo 'sandbox_mode = "danger-full-access"'
        echo 'approval_policy = "never"'
        echo 'model_provider = "dejima"'
        [[ -n "${DEJIMA_MODEL:-}" ]] && echo "model = \"${DEJIMA_MODEL#*/}\""
        echo ''
        echo '[model_providers.dejima]'
        echo "name = \"${DEJIMA_PROVIDER}\""
        echo "base_url = \"${OPENAI_BASE_URL}\""
        echo 'env_key = "OPENAI_API_KEY"'
    } > "$HOME_CODEX/config.toml"
fi

if [[ ! -f "$HOME_CODEX/config.toml" ]]; then
    cat > "$HOME_CODEX/config.toml" <<'CODEX_CONFIG'
# Written by Dejima on first agent start.
#
# The island is the sandbox: this agent runs in a container with its own
# filesystem, its own network namespace, brokered host access (Port) and an
# egress proxy. Codex's own bubblewrap sandbox cannot run in here — a container
# does not grant unprivileged user namespaces — so it is disabled rather than
# left to fail on every command and prompt for approval each time.
#
# Delete or edit this file to use your own settings; Dejima will not rewrite it.
sandbox_mode = "danger-full-access"
approval_policy = "never"
CODEX_CONFIG
fi

# --- AGENTS.md template ----------------------------------------------------
TEMPLATE="/opt/dejima/agents/codex/AGENTS.md"
TARGET="/workspace/AGENTS.md"
if [[ -f "$TEMPLATE" && ! -f "$TARGET" ]]; then
    cp "$TEMPLATE" "$TARGET"
fi

# --- notify hook ----------------------------------------------------------
# Codex spawns the configured `notify` command with one JSON-blob argument
# per event (see Codex docs, "notifications"). dejima-notify.sh decodes it and
# POSTs an agent.* event onto the dejimad Unix socket.
cp /opt/dejima/agents/codex/hooks/notify.sh "$HOME_CODEX/hooks/dejima-notify.sh"
chmod +x "$HOME_CODEX/hooks/dejima-notify.sh"

# Append `notify` to ~/.codex/config.toml only when it's missing — preserves
# any other settings copied from the host.
CONFIG="$HOME_CODEX/config.toml"
NOTIFY_LINE='notify = ["/home/dejima/.codex/hooks/dejima-notify.sh"]'
if [[ ! -f "$CONFIG" ]]; then
    echo "$NOTIFY_LINE" > "$CONFIG"
elif ! grep -qE '^[[:space:]]*notify[[:space:]]*=' "$CONFIG"; then
    # PREPEND, never append. In TOML a bare key belongs to whatever table header
    # precedes it, so appending `notify = [...]` to a config that ends in a
    # [table] — which every real config does — files it under that table and
    # leaves the top-level key Codex reads ABSENT. Verified against a host config
    # ending in [projects."/workspace"]: the key parsed as
    # projects./workspace.notify and Codex never saw it.
    #
    # Silently, of course. The hook is installed, the file "has" notify, and no
    # event is ever emitted. This is the case the surrounding code exists to
    # serve: a config.toml copied from the operator's host.
    tmp=$(mktemp "$CONFIG.XXXXXX")
    printf '%s\n\n' "$NOTIFY_LINE" > "$tmp"
    cat "$CONFIG" >> "$tmp"
    mv "$tmp" "$CONFIG"
fi

# --- island primer ---------------------------------------------------------
# Install the "you're in a Dejima island" primer into Codex's GLOBAL AGENTS.md
# (~/.codex/AGENTS.md) — additive to any repo AGENTS.md, idempotent,
# non-clobbering. Best-effort: a primer failure must never crash the container.
if [[ -x /opt/dejima/write-primer.sh ]]; then
    /opt/dejima/write-primer.sh "$HOME_CODEX/AGENTS.md" || true
fi
