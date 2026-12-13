# `yah` Project Security Policy

A **security issue** is any suspected (real
or unconfirmed) violation of the stated
threat model or any other property implied
or explicitly stated in this document. It
is **always better** to file a false positive
than it is to hide a false negative.

Any potential security issue **MUST** be
flagged to the MAINTAINER / USER as soon as
it is discovered: File a new issue in this
project's GitHub issue tracker using the
`vulnerability` label.

This project uses `internal/security` to
fence symbols or subroutines that have any
implied or explicit security implications
to make it more obvious during code review
that a change touches security-sensitive
code. Uses of this package are subject to
additional security review subagents as
are direct edits to this package.

This project is deployed inside of a private
Tailscale network (tailnet). By convention,
we do not allow it to be accessible over the
public internet. In this document, we say
**yahnet** as a short-hand for this tailnet
and its configured ACLs.

## Threat Model

A **host** is a physical or virtual machine
that exists on the yahnet. By default, hosts
are trusted. The USER is trusted to not run
agents on hosts which are trusted.

A host carrying any one of the following
tags is **untrusted**:

- `tag:yah-sandbox`
- `tag:inference`
- `tag:forge`
- `tag:mote`

A host **MUST NOT** carry both an untrusted
tag and a trusted `yah` role tag (which are
`tag:yah-proxy`, `tag:yah-supermarket`, 
`tag:yah-privileged`, or `tag:yah-mirror`).

An **agent** is any program that uses model
inference to drive tool execution.

Agents **MUST** run only on hosts tagged with
`tag:yah-sandbox` or `tag:mote`. Being untrusted
does not, by itself, permit a host to run agents.

### Hosts

A *trusted* host **MUST NOT** run agentic
programs ever, no matter what. These hosts
MAY run services which untrusted hosts are
permitted to communicate with.

Trusted hosts MAY initiate communication
with trusted hosts in any manner they want.
Similarly, untrusted hosts MAY initiate any
communication with untrusted hosts in any
manner they want. 

Trusted hosts MAY initiate connections to
untrusted hosts on any port. Responses are
untrusted input. Neither these responses nor
requests to `:9001` may enable arbitrary code
execution on trusted hosts or unauthorized
access to trusted interfaces.

Untrusted hosts MUST NOT initiate connections
to trusted hosts on ports other than `:9001`.

### Harness

The `yah` harness is trusted. The USER that
drives the harness is similarly trusted. We
do not invent security issues between these
layers.

## Tailscale ACLs

yahnet is configured with the following
Tailscale ACLs that create the security
boundaries we rely on:

```json
"grants": [
    // Administrative access, including yahd on TCP 9998.
    {
        "src": [
            "autogroup:admin",
            "tag:yah-privileged",
        ],
        "dst": ["*"],
        "ip":  ["*"],
    },

    // Human-facing services.
    {
        "src": ["autogroup:member"],
        "dst": [
            "tag:yah-privileged",
            "tag:yah-proxy",
            "tag:yah-supermarket",
        ],
        "ip": ["tcp:9999"],
    },

    // Proxy: Module downloads, logs, and generation records.
    {
        "src": ["tag:yah-proxy"],
        "dst": ["tag:yah-mirror", "tag:yah-supermarket"],
        "ip":  ["tcp:9001"],
    },
    {
        "src": ["tag:yah-proxy"],
        "dst": ["tag:yah-supermarket"],
        "ip":  ["tcp:9999"],
    },

    // Command center: sandbox yahd, including upgrades.
    {
        "src": ["tag:yah-proxy"],
        "dst": ["tag:yah-sandbox"],
        "ip":  ["tcp:9998"],
    },

    // Sandbox session connections.
    {
        "src": ["tag:yah-proxy", "tag:yah-supermarket"],
        "dst": ["tag:yah-sandbox"],
        "ip":  ["tcp:10000-10099"],
    },

    // Sandbox access to application services and releases.
    {
        "src": ["tag:yah-sandbox"],
        "dst": [
            "tag:yah-mirror",
            "tag:yah-proxy",
            "tag:yah-supermarket",
        ],
        "ip": ["tcp:9001"],
    },

    // Supermarket: Untrusted service access and release downloads.
    {
        "src": ["tag:yah-supermarket"],
        "dst": ["tag:yah-mirror", "tag:yah-proxy"],
        "ip":  ["tcp:9001"],
    },

    // Supermarket: Gerrit notifications via the trusted chat broker.
    {
        "src": ["tag:yah-supermarket"],
        "dst": ["tag:yah-proxy"],
        "ip":  ["tcp:9999"],
    },

    // Sandbox and mote connectivity.
    {
        "src": ["tag:yah-sandbox"],
        "dst": ["tag:mote"],
        "ip":  ["*"],
    },
    {
        "src": ["tag:mote"],
        "dst": ["tag:mote", "tag:yah-sandbox"],
        "ip":  ["*"],
    },

    // Gomote access: https://github.com/thatnealpatel/yah/issues/1508
    {
        "src": ["tag:yah-proxy"],
        "dst": ["tag:mote"],
        "ip":  ["tcp:10000-10099"],
    },
    {
        "src": ["tag:mote"],
        "dst": ["tag:yah-proxy"],
        "ip":  ["tcp:9001"],
    },
],
```

### `tag:yah-sandbox`

Many sandbox machines can exist; they
are permitted to reach the untrusted
endpoints on both the proxy and the
supermarket.

A sandbox machine **MUST NOT** be
able to cause arbitrary code execution
on a trusted host.

### `tag:yah-proxy`

The proxy is the sole secret-bearing
machine in the Tailnet. It holds all
of the credentials required for any
authenticated action on the internet.

Session registration is served only on
the untrusted port (`:9001`); session
discovery and chat brokering are served
only on the trusted port (`:9999`).

### `tag:yah-supermarket`

The supermarket is a trusted machine
that stores untrusted data. It never
runs agents and permits privileged
and sandbox machines access to all
untrusted data.

It facilicates the backing store and
a 7-day retention store for YFS.

### `tag:yah-mirror`

This is a trusted machine that uses
its untrusted endpoint as a private
Go module proxy.
