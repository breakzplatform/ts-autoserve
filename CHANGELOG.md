# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.3.0] - 2026-12-25

### Added

- Docker containers. When Docker's socket is there, the ports running
  containers publish are read from the Docker Engine API and published like host
  ports, under the container's name. Docker's event stream wakes the daemon when
  a container starts or stops, and containers are listed again at least once a
  minute; without it, they are listed on every poll.
  Ports bound to all interfaces or to 127.0.0.1 count, a port range counts port
  by port, and a host-network container is found through the host. A port
  Docker's proxy also holds on the host is published once. The label
  `ts-autoserve.skip=true` keeps a container off the tailnet. The `docker`
  block in the config (`enabled`, `socket`) chooses whether and where to look.
  When Docker is stopped or refuses the socket, host ports keep working and
  container ports are withdrawn after the grace period; the failure is logged
  when it starts and when it ends. Meanwhile a host port held by Docker's proxy,
  or by a process that can't be named, isn't published, since only Docker knows
  whether its container opted out.
- A port is published only once its server answers. The daemon sends a new port
  one `GET /` on 127.0.0.1 and waits `ready_timeout` (2s) for any reply; a dev
  server that binds before its first build is done is asked again on the next
  poll, so the notification no longer brings a URL that fails with a 502. A
  port that never answers is published after `ready_max_wait` (1m) anyway, except
  a Funnel port, which waits until it answers. A poll asks at most 16 ports, and
  a port that stays silent is asked less often as time goes by.
  `ready_timeout: 0` restores publishing on bind.
- On Linux without `ss` (Alpine with only busybox, for one), or when `ss`
  fails, listening ports are read from `/proc/net/tcp` and `/proc/net/tcp6`,
  and the process behind each from `/proc/<pid>/fd`. The daemon used to fail
  every poll there.
- `funnel_ports`: Funnel, port by port. A port listed there is published on
  the public internet as well as the tailnet. Only 443, 8443 and 10000 are
  accepted, one per entry, with an error naming them otherwise; the daemon
  checks at startup that the tailnet allows Funnel on each and refuses to start
  if not; it logs a warning per port, the "up" notification says the URL is
  public, and `status` shows `public` (`"funnel"` in `-json`). A mapping
  re-adopted after the list changed is written again, so a port taken off the
  list stops being public. At startup the daemon also reads the real Funnel
  state from the serve config: a public port the state file does not name, or
  found on a first run with no state file, is left alone, and with a state file
  that can't be read it has Funnel turned off; either way a `warning`
  notification names the port.
- `services`: a port can also get its own MagicDNS name through Tailscale
  Services (beta). `"5173": web` serves it at `https://web.<tailnet>.ts.net/`
  while it is published and advertises `svc:web` in the meantime. Services must
  exist in the admin console and the machine must be a tagged node; the daemon
  checks the tag at startup. The notification carries `service_url`, and so
  does `status`.
- `-version`, the same as the `version` command.
- `status` names where each process was found: `"source": "host"` or
  `"docker"` in `-json`, and `container <name>` in the text. The field is new,
  so the schema stays at version 1.

### Changed

- A server bound only to `::1` or to another loopback address such as
  `127.0.1.1` is no longer published. Serve forwards to `127.0.0.1`, so the URL
  could never work. Bind to `127.0.0.1` or to all interfaces.
- With Docker running, a port whose process can't be named (another user's, or
  Docker's own proxy, when the daemon isn't root) is published 10 seconds later,
  so Docker can claim it first, and never through Funnel. While Docker refuses
  the daemon, it isn't published at all; 0.2.1 did. `docker.enabled: false`
  brings that back, except for the containers' own skip label.
- A mapping that was edited by hand since the daemon published it is the
  user's: it is no longer rewritten or withdrawn. The same goes for one whose
  Funnel was turned on by hand between two runs.
- The state file names each part of what is published (the mapping, its Funnel,
  its service, the advertisement), is written before that part goes up and
  trimmed only after it is gone. A daemon killed at any point leaves the next
  run enough to clean up. It is a new file, `published.json`; the `state.json`
  0.2.1 wrote is read once and removed. To go back to 0.2.1, stop the daemon
  first: 0.2.1 cannot clean up after a 0.3.0 that was killed.
- When the daemon refuses to start (an invalid config, a port Funnel does not
  allow, `services` on an untagged machine) or fails while starting, it first
  withdraws what the last run left up.
- A Funnel port goes at once, without the grace period, when a source fails and
  no other one still reports it.
- Only one daemon runs per state file. A second one, `-once` included, exits
  with an error; `-dry-run` still works next to a running service.
- `-once` exits with an error, naming the ports, when it could not withdraw
  something the last run left up.

### Fixed

- When a port is listed twice, once for IPv4 and once for IPv6, the IPv4 socket
  counts, because that is the server Serve reaches. Between two sockets of one
  family, the one that names its process wins. The result no longer depends on
  the order `ss` or `lsof` printed them in.
- A process can no longer pass for another PID by naming itself like the `ss`
  output (`x",pid=1`).
- A negative `interval` is refused at startup; it made the daemon panic.
- `-dry-run` without `-once` took down the mappings of the running service when
  it stopped, or when their servers did. It now changes nothing, as documented.

## [0.2.1] - 2026-11-06

### Security

- The default `exclude_ports` now covers the Docker API (2375-2376), MySQL,
  WebDriver/Selenium (4444), Postgres, VNC, Redis and MongoDB. In `agent` and
  `both` modes, an agent that started one of them used to get it published to
  the tailnet, although SECURITY.md lists them as ports never to share. A
  config file that sets `exclude_ports` still replaces the whole list.

## [0.2.0] - 2026-10-26

### Added

- `ts-autoserve status`, with `-json` for scripts and agents: the node's
  MagicDNS name, the HTTPS ports and URLs tailscaled serves, whether
  ts-autoserve or a person published each one, the process (pid and command
  name) listening behind it, and whether the user service is running. It never
  changes the serve config. The JSON schema is documented in the README and
  starts at version 1.

### Fixed

- `service install` on Linux escapes what it writes into the systemd unit. A
  binary path with a space, or a token containing a quote, a backslash or `%`,
  produced a unit that systemd read differently. On both platforms, a value
  with a line break or another control character, or an invalid variable name,
  is now refused before anything is written.

## [0.1.1] - 2026-09-29

### Added

- Prebuilt binaries on every release: a universal binary for macOS and amd64
  and arm64 builds for Linux, with SHA-256 checksums. Installing no longer
  needs Go.
- A demo GIF in the README, and a comparison with `tailscale serve` and
  tsdproxy.

## [0.1.0] - 2026-09-20

First tagged release. The daemon watches for local dev servers and publishes
them on the tailnet, without per-project setup.

### Added

- Daemon that detects listening dev servers and publishes each one on the
  tailnet, withdrawing the mapping when the server stops.
- `service install`, `service uninstall` and `service status` subcommands; a
  single command sets the daemon up as a user service, on macOS too.
- Four publish policies, `dev`, `agent`, `both` and `all`, chosen at install
  time and overridable for a single run with `-mode`.
- Agent mode: a port is published when its process descends from a coding
  agent, including Antigravity (agy) and grok. Ports in the ephemeral range are
  ignored, so an agent's own RPC sockets never become a URL that dies seconds
  later.
- IPv6 listeners are found, including the interface zone macOS writes
  (`[::1%lo0]:5173`), which used to make an IPv6-only dev server invisible.
- Optional notifications, off by default, to Telegram or a webhook. The text of
  each event kind is a Go template, and `webhook.body` replaces the whole JSON
  body for receivers that expect another shape, such as Discord or ntfy.
- `env_file` in the configuration: a `KEY=value` file read at startup, so
  `token_env` can name a variable you already keep in one place.
- The config file is searched in XDG order first, so `~/.config` works the same
  on macOS and Linux.
- A version without `-ldflags`: `go install` reports the module version the
  toolchain recorded, or `dev+<commit>` from a checkout.
- Mappings made by hand are left alone. The daemon records what it published in
  a state file and withdraws nothing else, so a `tailscale serve` you set up
  yourself survives its startup and its shutdown.

[Unreleased]: https://github.com/breakzplatform/ts-autoserve/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/breakzplatform/ts-autoserve/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/breakzplatform/ts-autoserve/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/breakzplatform/ts-autoserve/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/breakzplatform/ts-autoserve/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/breakzplatform/ts-autoserve/releases/tag/v0.1.0
