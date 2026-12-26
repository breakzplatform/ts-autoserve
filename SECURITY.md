# Security

ts-autoserve makes local services reachable from other machines without anyone
asking for it each time. That is the feature, and it is also the whole risk. This
document is the honest list.

## Threat model

Published ports are reachable by **every device and user in your tailnet**, and
by anyone those users have shared a device with. Tailscale terminates TLS and
applies your policy file; it does not add authentication to an app that has none.

Nothing goes on the public internet unless you list its port in `funnel_ports`.
No mode does it, a range can't do it, and the daemon refuses to start if the
tailnet doesn't allow Funnel on a listed port. A Funnel port is reachable by
anyone who has the URL, with no login: Tailscale adds TLS, not authentication.
The daemon logs a warning for each one at startup, and its "up" notification
says it is public.

When anything is uncertain, a port ends up not public. The daemon writes a port
to its state file before publishing it, and publishes nothing while it can't. A
publish or withdraw that fails is rolled back and retried until it works. At
startup it reads the real Funnel state from the serve config:

| Public port at startup | What happens |
|---|---|
| In the state file, server running, in `funnel_ports` | stays public |
| In the state file, no longer in `funnel_ports` | rewritten tailnet-only |
| In the state file, server stopped | withdrawn |
| Not in the state file, or no state file yet | yours: left alone, with a warning naming it |
| State file unreadable, in `funnel_ports`, server running | adopted, stays public, with a warning naming it |
| State file unreadable, in `funnel_ports`, server stopped | withdrawn, with a warning naming it |
| State file unreadable, not in `funnel_ports` | Funnel off, tailnet mapping kept, with a warning naming it |

**Killing the daemon without restarting it leaves its mappings up, Funnel
included.** `SIGKILL`, a crash, a power cut, or a service manager that gives up
restarting it: nothing is left running to withdraw them, and tailscaled keeps
serving what is in its serve config, across reboots too. They are cleaned up the
next time the daemon starts, and not before. A normal stop (`SIGTERM`, Ctrl-C,
`ts-autoserve service uninstall`) withdraws them, unless tailscaled refuses, in
which case the next start does. If you won't be starting it again, check with
`tailscale funnel status`, and close anything left with `tailscale funnel reset`,
which removes the rest of the serve config as well.

A first run and a deleted state file look the same. Since every fresh install
starts without one, a missing file counts as an empty record: a Funnel you
opened by hand before the first run is left alone. The cost is on the other
side: if the file of a daemon that died is deleted, its public ports are taken
for yours and stay up until you close them; the warning names each one.

## The main risks

### 1. Publishing something that is not a dev server

A laptop listens on more than dev servers. Some ports are catastrophic to share:

| Port | What it is | What sharing it means |
|---|---|---|
| 9222 | Chrome remote debugging | Full control of the browser: read cookies, sessions, any logged-in account. Excluded by default. |
| 4444 | WebDriver / Selenium | Drive the browser, same outcome. |
| 5900 | VNC | The desktop. |
| 6379, 27017, 5432, 3306 | Redis, Mongo, Postgres, MySQL | Usually no password on localhost. |
| 2375, 2376 | Docker API | Root on the host, in practice. |
| 8888 | Jupyter | Arbitrary code execution, if the token is weak or absent. |

This is why the default is an allowlist plus agent ancestry, not "every port".
`mode: all` removes that protection — use it only on a machine where you know
everything that listens, and keep `exclude_ports` current.

### 2. Dev servers assume localhost is private

A dev server is not a hardened server. It typically has no authentication, wide
open CORS, source maps, verbose stack traces, an HMR websocket that accepts any
origin, and `.env` values inlined into the bundle. Several framework dev servers
have shipped arbitrary-file-read bugs, on the theory that only the developer can
reach them. Publishing one on the tailnet moves it into reach of every device you
own — including any that is lost, shared, or compromised.

### 3. Tailnet reach is wider than people remember

"Tailnet only" means every device you own, every user in the tailnet, every
device shared into it, and any tagged CI node. If that is broader than you want
for a dev server, restrict it in the policy file with a grant that limits who can
reach this node's ports, rather than relying on the daemon.

### 4. Identity headers

Tailscale Serve injects `Tailscale-User-Login`, `Tailscale-User-Name` and
`Tailscale-User-Profile-Pic` into proxied requests. Two consequences: your app
learns who is calling (fine), and an app that *trusts* those headers must be sure
they cannot be spoofed by a request that did not come through Serve. If the same
app also listens on localhost directly, anything local can set those headers.

### 5. Agent mode broadens the surface

`mode: agent` and `mode: both` publish whatever an agent-spawned process is
listening on, including ports you never chose. An agent that starts an inspector,
a debug bridge, or a database container gets that port published too. Ancestry
matching is a heuristic: it skips the listening process itself to avoid matching
daemons named after agents, but it cannot tell a dev server from anything else an
agent happens to open. `exclude_ports` is the backstop.

### 6. It rewrites the serve config

The daemon needs operator permission (`tailscale set --operator=$USER`), which
lets it read and write the node's entire serve configuration. It performs a
read-modify-write per change, so a `tailscale serve` command run by hand at the
same moment can lose. Run it as your own user, never as root.

### 7. Notifications leak metadata

Every published URL, port and process name is sent to whatever notifier you
configure. That reveals what you are working on to Telegram, or to whoever
operates your webhook endpoint. Keep the Telegram token in an environment
variable (`token_env`) rather than the config file, and keep the config file
readable only by you (`chmod 600`).

## Hardening checklist

- Keep `mode` at `dev` or `both`; avoid `all`.
- Review `exclude_ports` for your machine — add database, debugger and admin
  ports before the first run, and check `-once -dry-run` output.
- Restrict who can reach the node's ports in your tailnet policy file.
- Do not run it on a machine that holds production credentials in a service
  that happens to listen on a dev port.
- Prefer `token_env` for the Telegram token; `chmod 600` the config.
- Do not list a port in `funnel_ports` unless the server behind it is fine to
  show to the whole internet, unauthenticated. A dev server with a debug page or
  an admin route is not. Remove the port from the list when you are done: on the
  next start, the daemon turns Funnel off for it.
- If the daemon was killed rather than stopped and won't be started again, check
  `tailscale funnel status`: its Funnel mappings are still up.

## Reporting a vulnerability

Open a private security advisory on the repository, or email dev@joseli.to.
Please do not open a public issue for a vulnerability.
