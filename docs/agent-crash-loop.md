# An agent that exits instantly looks exactly like a dropped connection

**Status:** `init.sh` clears stale codex app-server pid files at agent start
(`image/agents/codex/init.sh`). The client-side half — telling a crash loop
apart from a flaky link — is NOT built. This file exists so the next person
does not spend the hours again.

## What the operator sees

```
[dejima] attached: burnout
[exited]

[dejima] connection lost — reconnecting… (Ctrl-C to give up)

[dejima] reconnected.
[exited]

[dejima] connection lost — reconnecting… (Ctrl-C to give up)
```

Forever. The reported problem was "codex agents keep saying connection lost",
and every instinct that follows from that sentence is wrong.

## Why every surface pointed at the wrong layer

`connection lost — reconnecting` is DEJIMA'S message about DEJIMA'S transport.
It is accurate and it is irrelevant: the link is fine, the agent process is
exiting the instant it launches, and the client is faithfully reconnecting to
a session that ends again immediately.

Worse, **the reconnect destroyed the evidence**. codex printed its real error
into the pane:

```
Error: app server did not become ready on
/home/dejima/.codex/app-server-control/app-server-control.sock
```

and the next reconnect scrolled it away within a second. The one line that
explained everything was on screen each cycle and unreadable every time.

Hours went into the layers the message implied — the model, the API key, the
egress proxy, auth, the inherited host config — and all of them were healthy.

## The cause, when it was finally seen

codex runs a background app-server and tracks it with pid files under
`~/.codex/app-server-daemon`. On start it reads them, concludes a daemon is
already running, and waits for a control socket that will never appear.

The pid file outlives its process whenever the daemon dies without cleaning
up. On the island in question: 92% disk, a VM with **no swap**, two of codex's
databases carrying dirty `-wal` files — the signature of an unclean shutdown —
and `daemon.pid` naming a process that no longer existed.

It is permanent. Every later start reads the same file. **Reinstalling codex
does not help**, which is its own trap, because the stale file is state rather
than code — the operator updated codex and got the identical failure.

## The diagnosis path that worked

`codex doctor`. One command, no disruption, and it printed the state plainly:

```
daemon.pid            (file)      ← exists
app-server.pid        (missing)
status                not running
```

A pid file for a process that is not running. That is the whole bug, and
reading logs for an hour did not surface it.

**Reach for the agent's own doctor before reading its logs.** Every agent here
ships one; none of them are in any Dejima runbook.

## What is fixed, and what is not

`init.sh` now clears a pid file whose process is gone, beside the existing
repairs for a missing platform binary and an unusable config. Same shape:
check the PROPERTY, not the provenance. A live pid is left strictly alone —
PIDs are reused, and deleting a working daemon's pid file to fix a broken one
is a strictly worse trade.

**Not fixed:** the client still cannot tell a crash loop from a flaky link. It
should. An agent session that ends within a few seconds of attach, several
times running, is not a dropped connection — reconnecting is the wrong
response and it erases the only diagnostic the operator had. The right
behaviour is to stop, say the agent is exiting on launch, and print the last
lines it wrote.

Until that exists, the manual version is: attach, let it fail once, and read
the pane BEFORE the reconnect lands. Or run the agent's launch command by hand
inside the island, where nothing scrolls it away.

## The conditions, which are Dejima's

The stale pid file is codex's bug. The dead daemon was ours: no swap on the
VM, no memory limit on the island, disk over 90%. A long-lived helper process
in that environment gets killed, and this failure class follows from that
rather than from anything codex did.
