# ts-autoserve

Publish local dev servers on your tailnet, automatically.

Start a dev server on your laptop and your phone can open it at
`https://<machine>.<tailnet>.ts.net:<port>/`. You don't run a command, remember
a port, or configure each project. Stop the server and the mapping goes away.

It's meant for developing from a phone. If you turn notifications on, the URL
arrives on Telegram (or any webhook) as soon as the server is up. Notifications
are off by default, and the daemon works fine without ever sending a message.

![A Vite dev server starts in one pane; in the other, ts-autoserve publishes it at https://laptop.example-tailnet.ts.net:5173/ and withdraws it when the server stops.](docs/demo.gif)

<sup>Recorded with [VHS](https://github.com/charmbracelet/vhs) from
[docs/demo.tape](docs/demo.tape). It runs in a container with no tailnet, so a
stand-in answers for tailscaled and the hostname is made up. The ts-autoserve
binary is the real one, built from this repo.</sup>

## How it works

A small daemon polls the machine's listening TCP sockets (`lsof` on macOS,
`ss` on Linux). When a port it cares about appears, it writes a `tailscale serve`
mapping through tailscaled's local API. When the port goes away, it removes the
mapping.

On a Linux machine without `ss`, such as Alpine with only busybox, or with an
`ss` that fails, the daemon reads `/proc/net/tcp` and `/proc/net/tcp6` itself
and finds the process behind each socket in `/proc/<pid>/fd`. Like `ss` run
without root, that names only your own processes.

Tailscale handles TLS and identity. Only devices in your tailnet can reach the
published ports, and only if your tailnet policy lets them.

### Which ports get published

Publishing everything that listens is a bad idea. A laptop runs plenty of local
infrastructure (editor bridges, sync daemons, debug ports) that has no business
on the network. Checking whether a port answers HTTP doesn't help either,
because those daemons answer HTTP too.

So a port is judged by two tests:

- **Is it a known dev-server port?** Covers 3000-3010, 5173-5183, 4200, 4321,
  8000-8010, 8080-8090, 6006, 8888, 19000-19006 and a few more.
- **Does its process descend from a coding agent?** Matches Claude Code,
  Codex, Cursor, Windsurf, Antigravity (`agy`), aider, opencode, goose, Devin,
  Copilot, Grok and anything else you add to the pattern.
  The test looks at process ancestry, so `npm run dev` started inside an agent
  counts on any port. Only the ancestors are matched, not the listening process
  itself, so a background daemon that happens to have an agent's name in its
  path doesn't count as a dev server.

The mode decides how the two tests combine. Set it with `mode:` in the config or
`-mode` on the command line:

| Mode | Publishes | Good for |
|---|---|---|
| `both` | a port that passes either test (the default) | a laptop you develop on |
| `dev` | only the known dev-server ports | predictability: nothing new is published unless you list the port |
| `agent` | only ports whose process descends from a coding agent | a machine where agents do the work and you want nothing else exposed |
| `all` | every port in `port_range` | short debugging sessions; noisy, so read [SECURITY.md](SECURITY.md) first |

`exclude_ports` always wins, whatever the mode. The defaults exclude Chrome's
remote-debugging port and a few others that would hand over more than a preview.

The agent test ignores the ephemeral range (`agent_ephemeral_from`, 49152 by
default). An agent's own RPC sockets live there and are replaced on every call,
so publishing them means a URL that dies before anyone opens it and a
notification each time; a dev server the agent starts binds a stable low port
and still gets through. A port in `dev_ports` is published even when it falls in
the range, and `agent_ephemeral_from: 0` turns the check off.

### Docker containers

When Docker runs on the machine, the daemon also asks the Docker Engine API, over
its unix socket, which ports running containers publish. Each published TCP
port is treated like a host port: the same mode decides whether it goes up, and
it is served at `https://<machine>.<tailnet>.ts.net:<port>/`, forwarding to
`127.0.0.1:<port>`. That's one host with one port per service, not a tailnet
machine per container. The container's name is the label in notifications and
in `status`.

The daemon follows Docker's event stream, so a container that starts or stops
is noticed right away rather than on the next poll. If the stream isn't
available, it lists the containers on every poll instead.

Which container ports count:

- **Published on all interfaces or on `127.0.0.1`.** `-p 3000:80` and
  `-p 127.0.0.1:3000:80` count; `-p 192.168.1.20:3000:80` and `-p [::1]:3000:80`
  don't. Serve forwards to `127.0.0.1`, and a port bound to one other address
  doesn't answer there. It's the same rule host servers follow.
- **Each port of a range on its own.** `-p 8000-8002:8000-8002` is three ports,
  each published, notified and withdrawn separately.
- **TCP only.** UDP ports and ports a container only exposes (`EXPOSE`, no `-p`)
  are skipped.
- **Host-network containers come from the host.** With `--network host`, Docker
  reports no ports; the server listens on the host itself, so the host source
  finds it and names it after its process. The label below doesn't reach those;
  use `exclude_ports`.
- **Never twice.** Docker's proxy process holds every published port on the host
  too, so the host source sees each container port as well. Docker's answer wins:
  the port is published once, under the container's name.
- **In `agent` mode, never.** A container's processes descend from Docker, not
  from the agent that ran `docker run`, so the ancestry test can't pass. `dev`,
  `both` and `all` treat container ports exactly like host ports.

To keep a container off the tailnet, label it `ts-autoserve.skip=true`
(`docker run -l ts-autoserve.skip=true ...`, or `labels:` in Compose). Its ports
are left alone, including the copy Docker's proxy holds on the host. Any value
other than `false`, `0`, `no` or `off` counts, an empty one included.

The socket is `docker.socket` from the config, else `DOCKER_HOST` when it's a
`unix://` address, else the first of `/var/run/docker.sock`,
`~/.docker/run/docker.sock` (Docker Desktop) and `$XDG_RUNTIME_DIR/docker.sock`
(rootless Docker) that exists. With none of them there, the daemon doesn't look
for containers. A `DOCKER_HOST` on another machine (`tcp://`, `ssh://`) is
ignored, since its ports aren't on this one. The user running ts-autoserve needs
access to the socket, which on Linux usually means the `docker` group. If Docker
is stopped or the socket refuses the daemon, it says so once in the log, keeps
publishing host ports, and container ports are withdrawn after the grace period
as if they had stopped. Until Docker answers again, a host port held by Docker's
proxy, or by a process the daemon can't name, isn't published either: only Docker
can say whether the container behind it opted out. `docker.enabled: false` turns
all of this off, and Docker's proxy ports count as plain host ports.

### Public ports (Funnel)

Everything above stays on the tailnet. To put a port on the public internet
through [Funnel](https://tailscale.com/kb/1223/funnel), list it by number in
`funnel_ports`:

```yaml
funnel_ports: ["8443"]
```

> [!WARNING]
> A Funnel port is reachable by **anyone on the internet who has the URL, with
> no login**. Tailscale adds TLS, not authentication. Read
> [SECURITY.md](SECURITY.md) first.

The rules are strict on purpose:

- **Per port, never by mode.** Only ports named in `funnel_ports` go public. A
  listed port is published whenever something listens on it, whatever the mode,
  unless `exclude_ports` lists it too (that's a config error) or its container
  opts out with `ts-autoserve.skip=true`.
- **443, 8443 or 10000 only.** Those are the ports Funnel serves, and the daemon
  publishes a server on the tailnet port it listens on, so the server itself has
  to listen on one of them (`vite --port 8443`). Any other port is a config
  error that says so. A range isn't accepted either.
- **Checked at startup.** Funnel needs HTTPS on the tailnet and the `funnel`
  node attribute in its policy, and the policy may open only some ports. The
  daemon checks this the way `tailscale funnel` does and refuses to start
  otherwise, rather than failing on the first publish.
- **Said out loud.** A warning goes to the log for each Funnel port at startup,
  the "up" notification ends with a line saying the URL is public, and `status`
  marks the port `public` (`"funnel": true` in JSON).
- **Off when you take it out.** Remove a port from the list and restart: a
  mapping the daemon re-adopts is written again, tailnet-only.
- **Not gone if the daemon is killed.** Nothing withdraws a Funnel mapping after
  `SIGKILL` or a crash until the daemon starts again. A start that is refused,
  over an invalid config for instance, withdraws what the last run left too. If
  tailscaled itself isn't answering, check `tailscale funnel status` later.
- **Checked against the serve config at startup.** The daemon reads what is
  really public, not only its state file. A public port its state file doesn't
  name is yours: it stays, and the log and a `warning` notification name it. No
  state file at all (a first run, or one deleted) counts as an empty one. With a
  state file that can't be read (corrupt, or no permission) nothing shows who
  opened it, so the daemon turns Funnel off for it and warns the same way. The
  tailnet mapping stays. If it was yours, open it again; from then on the file is
  rewritten and it is left alone.

### A name of its own (Tailscale Services, beta)

A port normally shares the machine's name and differs only by number.
[Tailscale Services](https://tailscale.com/kb/1552/tailscale-services) give a
service its own MagicDNS name and address. Map a port to one in `services`:

```yaml
services:
  "5173": web     # also at https://web.<tailnet>.ts.net/
```

When something listens on 5173 and passes the usual tests, it's published at
`https://<machine>.<tailnet>.ts.net:5173/` as always, and also as the service
`svc:web` on port 443 of `https://web.<tailnet>.ts.net/`. The daemon advertises
the service while the port is up and stops advertising it when the port goes
away. The notification and `status` show both URLs.

Whether this is worth it depends on your tailnet. What Services ask for:

- **A tagged machine.** Tailscale lets only tagged nodes host services. A
  laptop logged in as you isn't one; tagging it changes who owns it in the
  tailnet. The daemon checks this at startup and refuses to start with a
  `services` block on an untagged machine.
- **Services defined beforehand.** A service is created in the admin console
  (or through the API), and an admin approves each host, unless the policy's
  `autoApprovers` does it. A machine can't create one through its local API, so
  names can't be made up as servers appear. That's why `services` maps ports
  you choose to names you created, rather than naming every port by itself.
- **Port 443 on the service.** The service answers at its own name with no port
  number; each name serves one dev server.

Without those, keep the default: the machine's name plus the port. A service
can't also be a Funnel port. Only the services named in the config are
advertised or withdrawn; ones you advertise yourself are left as they are. If a
name in `services` already serves something else, the daemon leaves it, logs a
warning and publishes the port without it. The serve config doesn't say who made
a service, so one set up by hand exactly as the daemon would write it, same name
and same target, counts as the daemon's.

### Waiting for the server to answer

Many dev servers bind their port first and answer later, once the first build
is done. Publishing at bind time sends the phone a URL that fails with a 502
until then. So before publishing a new port, the daemon sends it one plain
`GET /` on `127.0.0.1`, the address Serve forwards to, and waits up to
`ready_timeout` (2 seconds) for a reply. Any reply counts, a 404 or a 403
included. A port that doesn't answer stays unpublished and is asked again on
the next poll; its notification goes out once it's published.

A server bound only to `::1` isn't published at all: Serve forwards to
`127.0.0.1`, which it doesn't answer, so the URL could never work. Some dev
servers do that when told to listen on `localhost`; bind to `127.0.0.1` or to all
interfaces instead (`vite --host 127.0.0.1`).

A poll asks at most 16 ports, the ones asked longest ago first, so it never waits
longer than one `ready_timeout`. A port that stays silent is asked on every poll
for its first minute, then less and less often, down to once every 5 minutes.

A port that never answers HTTP may still be worth publishing, so after
`ready_max_wait` (a minute) it's published anyway, with a warning in the log.
Not a Funnel port: one of those stays off until it answers, however long that
takes. `ready_max_wait: 0` waits forever, and `ready_timeout: 0` turns the probe
off and publishes on bind, as before 0.3. That goes for Funnel ports too, so
leave the probe on if you list any.

## Install

<details>
<summary><b>Let a coding agent install it</b> (a prompt to paste; it installs in <code>agent</code> mode)</summary>

The agent you already have open can do the whole thing:

```text
Install ts-autoserve on this machine so the dev servers you start are reachable
from my phone over Tailscale:

1. Download the ts-autoserve binary for this OS and CPU from
   https://github.com/breakzplatform/ts-autoserve/releases/latest
   (ts-autoserve_darwin_all.tar.gz on macOS, ts-autoserve_linux_amd64.tar.gz
   or ts-autoserve_linux_arm64.tar.gz on Linux), check it against
   checksums.txt, and put it in ~/.local/bin, making sure that is on PATH.
2. Run `ts-autoserve -once -dry-run -v` and show me what it would publish.
   If it fails because this user cannot change the serve config, stop and ask
   me to run `sudo tailscale set --operator=$USER` -- that needs my password,
   do not try it yourself.
3. Run `ts-autoserve service install -mode agent`. That publishes only ports
   opened by processes you started, and nothing else on my machine.
4. Run `ts-autoserve service status` and tell me the URL pattern my ports will
   appear at.

Do not add a Telegram token or any other credential unless I give you one.
```

`-mode agent` makes sense here. When an agent runs the installer, the servers
worth publishing are the ones it starts, and a port you opened yourself stays
off the tailnet until you say otherwise. If you want your own dev servers
published too, change `mode:` in the config to `both`.

</details>

You need Tailscale running on the machine, with
[HTTPS certificates](https://tailscale.com/docs/how-to/set-up-https-certificates)
turned on for your tailnet, since Serve uses them.

Download the binary for your platform from the
[latest release](https://github.com/breakzplatform/ts-autoserve/releases/latest)
and put it somewhere on your `PATH`:

```bash
# macOS: one universal binary for Apple Silicon and Intel
curl -fsSL https://github.com/breakzplatform/ts-autoserve/releases/latest/download/ts-autoserve_darwin_all.tar.gz | tar -xz ts-autoserve

# Linux on x86-64 (use ts-autoserve_linux_arm64.tar.gz on ARM)
curl -fsSL https://github.com/breakzplatform/ts-autoserve/releases/latest/download/ts-autoserve_linux_amd64.tar.gz | tar -xz ts-autoserve

mkdir -p ~/.local/bin && mv ts-autoserve ~/.local/bin/   # add it to PATH if it isn't
```

Each release lists SHA-256 sums in `checksums.txt`. The macOS binary isn't
notarized. That doesn't matter when you download it with `curl` as above, but if
you download it with a browser, macOS will refuse to run it until you clear the
quarantine flag with `xattr -d com.apple.quarantine ts-autoserve`.

To build it from source instead (Go 1.27 or newer):

```bash
go install github.com/breakzplatform/ts-autoserve/cmd/ts-autoserve@latest
```

Grant your user permission to change the serve config (once per machine):

```bash
sudo tailscale set --operator=$USER
```

See what it would do without changing anything:

```bash
ts-autoserve -once -dry-run
```

Then install it as a service (single command, no files to copy):

```bash
ts-autoserve service install     # launchd on macOS, systemd --user on Linux
ts-autoserve service status      # installed? running? which file, which config?
```

Once it runs, `ts-autoserve status` lists what it published, with each URL and
the process behind it (see [`status`](#status)).

To pick a mode other than `both` at install time:

```bash
ts-autoserve service install -mode agent   # publish only what an agent started
```

That writes `mode:` into the config file, where you can see it and change it
later without reinstalling. The installer never rewrites an existing config. If
yours already sets a different mode, the installer tells you and leaves the
choice to you.

The installer writes a service file that points at the binary you ran, starts
the service, and keeps it running. It comes back at login and restarts if it
dies. On a headless Linux box that nobody logs into, add
`sudo loginctl enable-linger $USER` so the user service starts at boot.

The files under `packaging/` are the same definitions, if you'd rather install
them by hand. Change the binary path in them to wherever you put it.

## Configure

Everything has a default, so the file is optional.

```yaml
mode: both          # dev | agent | both | all
interval: 5s        # how often to poll
grace: 2            # polls a port may be missing before it is withdrawn

dev_ports: ["3000-3010", "5173-5183", "8080-8090"]
exclude_ports: ["9222", "5000"]
port_range: ["3000-9999"]   # only used by mode "all"

agent_pattern: "claude|codex|cursor|windsurf|antigravity|\\bagy\\b|aider|opencode|goose|devin|copilot|\\bgrok\\b"
agent_ephemeral_from: 49152   # in agent mode, ignore ports from here up; 0 disables
ready_timeout: 2s    # a new port must answer HTTP within this to be published; 0 disables
ready_max_wait: 1m   # publish a port that never answers after this long; 0 waits forever; never for Funnel

funnel_ports: []     # public internet, unauthenticated; only 443, 8443, 10000 (see above)
services: {}         # "5173": web serves it at https://web.<tailnet>.ts.net/ too (see above)

docker:
  enabled: true      # leave out to use Docker when its socket exists; false never looks
  socket: /var/run/docker.sock   # default: DOCKER_HOST, then the usual places

# Optional. KEY=value lines read into the environment at startup, so token_env
# can name a variable kept in a file you already have. Variables set in the
# real environment win. Values may be quoted; $VAR is expanded.
env_file: ~/.secrets/env

# Optional. With this block absent, nothing is ever sent anywhere.
notify:
  telegram:
    enabled: true
    token_env: TELEGRAM_BOT_TOKEN   # keep the token out of the file
    chat_id: "123456789"
  webhook:
    enabled: false
    url: https://example.com/hook
```

The daemon looks for the file in this order:

1. `$XDG_CONFIG_HOME/ts-autoserve/config.yaml`
2. `~/.config/ts-autoserve/config.yaml`
3. the platform config dir (`~/Library/Application Support/ts-autoserve/config.yaml` on macOS)

`-config` overrides the search.

The daemon also keeps a state file at `$XDG_STATE_HOME/ts-autoserve/published.json`
(or `~/.local/state/ts-autoserve/published.json`) that records which mappings it
created. Don't edit it. If you delete it, the daemon forgets which mappings were
its own and won't clean up any of them. Releases before 0.3.0 keep `state.json`
there instead; it is read once after an upgrade and removed.

The webhook receives one JSON object per event:

```json
{"kind":"up","port":5173,"url":"https://laptop.example-tailnet.ts.net:5173/","proc":"node","source":"host","text":"node up on port 5173\nhttps://..."}
```

On a Funnel port it also carries `"public": true`, and on a port with a
service, `"service_url"`.

### Tokens and the service

A service doesn't inherit your shell's environment, so a token named by
`token_env` has to reach it another way:

- **Copied at install:** export the variable before running `service install`.
  The installer copies its current value into the service definition, which is
  mode 600.
- **Read from a file:** point `env_file:` at a `KEY=value` file you already keep.
  The daemon reads it at startup and nothing is copied, so rotating a token means
  editing that file and restarting the service.

### Changing the messages

Each kind of event has a [Go template](https://pkg.go.dev/text/template) for
its text. That text is what Telegram shows and what the webhook sends as `text`.
Set a template to replace the built-in one, or set it to `""` to stop sending
that kind of event.

```yaml
notify:
  messages:
    up: "🟢 {{.Label}} → {{.URL}}"         # built-in: "{{.Label}} up on port {{.Port}}\n{{.URL}}"
    down: ""                                # muted
    start: "back up, serving {{join .Ports}}"
```

A template sees `.Kind` (`up`, `down`, `start`), `.Port`, `.URL`, `.Proc`,
`.Source` (`host` or `docker`), `.Public` (true on a Funnel port), `.ServiceURL`
(the port's service name, when it has one), `.Ports` (on
`start`, every port already served) and `.Label` (the process or container name,
or "a local server"). The built-in `up` text adds a warning line when `.Public`
is true; a template of your own should too. `join` lists ports as `3000, 5173`.

If the receiving end expects a different JSON shape, `webhook.body` replaces the
whole body. It sees the same fields plus `.Text`, and `json` quotes a value
safely:

```yaml
notify:
  webhook:
    enabled: true
    url: https://discord.com/api/webhooks/...
    body: '{"content": {{json .Text}}}'
    content_type: application/json   # the default
```

## Commands and flags

```
ts-autoserve [flags]              run the daemon
ts-autoserve service install      install and start it as a user service
ts-autoserve service uninstall    stop the user service and remove it
ts-autoserve service status       is the service installed and running?
ts-autoserve status [-json]       published URLs and the process behind each
ts-autoserve version              print version (also -version)
```

A release binary reports the tag it was built from, stamped in with
`-ldflags "-X main.version=..."`. `go install ...@v0.3.0` reports the module
version, and a build from a checkout reports `dev+<commit>`.

With no command, it runs the daemon in the foreground, which is handy for
watching it work before you hand it to the OS.

| Flag | Meaning |
|---|---|
| `-config PATH` | config file (default: first path that exists, see above) |
| `-mode MODE` | `dev`, `agent`, `both` or `all`; overrides the config for this run, and on `service install` is written to the config |
| `-once` | single pass, then exit; refused while a daemon is running |
| `-dry-run` | report what would change, change nothing |
| `-v` | debug logging |
| `-json` | with `status`: print JSON instead of text |
| `-version` | print the version and exit, like `version` |

### `status`

`status` shows what this machine publishes right now: every HTTPS port
tailscaled serves, its URL, where it forwards to, who published it, and the
process listening behind it. It only reads; it never changes the serve config.

```console
$ ts-autoserve status
node: laptop.example-tailnet.ts.net
service: running (active)
published:
  https://laptop.example-tailnet.ts.net:3000/  ->  127.0.0.1:3000  (ts-autoserve)  node (pid 812)
  https://laptop.example-tailnet.ts.net:5173/  ->  127.0.0.1:5173  (ts-autoserve)  node (pid 913)
  https://laptop.example-tailnet.ts.net:8080/  ->  127.0.0.1:8080  (ts-autoserve)  container api, also https://api.example-tailnet.ts.net/
  https://laptop.example-tailnet.ts.net:8443/  ->  127.0.0.1:9000  (manual)        not listening
```

`ts-autoserve` marks a port this daemon published, `public` one open to the
internet through Funnel; `manual` is a mapping you set up yourself, which the daemon never touches. The process comes from the
same discovery the daemon uses (`lsof` on macOS, `ss` or `/proc` on Linux, and
Docker), looked up on the local port the mapping forwards to; a container's port
shows as `container <name>`. `not listening` means nothing local
listens there right now.

`status -json` prints the same report for scripts and agents:

```json
{
  "version": 1,
  "node": "laptop.example-tailnet.ts.net",
  "endpoints": [
    {
      "port": 3000,
      "url": "https://laptop.example-tailnet.ts.net:3000/",
      "proxy": "http://127.0.0.1:3000",
      "managed": true,
      "funnel": false,
      "service_url": "",
      "process": {"pid": 812, "name": "node"},
      "source": "host"
    },
    {
      "port": 8080,
      "url": "https://laptop.example-tailnet.ts.net:8080/",
      "proxy": "http://127.0.0.1:8080",
      "managed": true,
      "funnel": false,
      "service_url": "https://api.example-tailnet.ts.net/",
      "process": {"pid": 0, "name": "api"},
      "source": "docker"
    },
    {
      "port": 8443,
      "url": "https://laptop.example-tailnet.ts.net:8443/",
      "proxy": "http://127.0.0.1:9000",
      "managed": false,
      "funnel": false,
      "service_url": "",
      "process": null,
      "source": ""
    }
  ],
  "service": {
    "installed": true,
    "running": true,
    "detail": "active",
    "file": "/home/dev/.config/systemd/user/ts-autoserve.service"
  }
}
```

| Field | Type | Meaning |
|---|---|---|
| `version` | number | Schema version, `1`. It changes only when a field is removed or changes meaning; new fields can appear without it changing, so ignore keys you don't know. |
| `node` | string | This machine's MagicDNS name. |
| `endpoints` | array | Every HTTPS port tailscaled serves, sorted by port. Empty array when nothing is served. |
| `endpoints[].port` | number | The port on the tailnet. |
| `endpoints[].url` | string | Where to open it: `https://<node>:<port>/`. |
| `endpoints[].proxy` | string | Where the port forwards to, such as `http://127.0.0.1:3000`. Empty when the mapping is not a reverse proxy (static text or files). |
| `endpoints[].managed` | boolean | `true` if ts-autoserve published the port, `false` for a mapping set up by hand. |
| `endpoints[].funnel` | boolean | `true` when the port is also open to the public internet through Funnel. Added in 0.3.0. |
| `endpoints[].service_url` | string | The port's own name, such as `https://web.<tailnet>.ts.net/`, when a Tailscale Service serves the same local target. Empty otherwise. Added in 0.3.0. |
| `endpoints[].process` | object or null | The process listening on the local port in `proxy`. `null` when nothing local listens there, or when `proxy` is not a loopback address. Added in 0.2.0. |
| `endpoints[].process.pid` | number | Its process ID, `0` when the OS won't say (on Linux, only processes of the user running `status` are named) and for a container. |
| `endpoints[].process.name` | string | Its command name as `lsof` or `ss` reports it, or the container's name; empty when unknown. |
| `endpoints[].source` | string | Where that process was found: `host` for the machine's own sockets, `docker` for a port a container publishes. Empty when `process` is `null`. Added in 0.3.0. |
| `service.installed` | boolean | The launchd agent or systemd user unit exists. |
| `service.running` | boolean | It is running now. |
| `service.detail` | string | What launchd or systemd reports, such as `pid 42` or `active`. |
| `service.file` | string | Path of the service definition, whether or not it exists. |

`status` exits non-zero when tailscaled is unreachable. If listing local ports
fails, it prints a warning on stderr and reports every `process` as `null`.

## What it will not do

- **Touch mappings it didn't create.** A `tailscale serve` you set up by hand is
  left alone: the daemon never publishes over it or withdraws it, whether or not
  its server is running. The serve config doesn't record who made a mapping, so
  the daemon relies on its own state file. Anything it didn't write down as its
  own is yours, including a mapping you make while it's running. One exception:
  with a state file that can't be read, a public port not in `funnel_ports` has
  Funnel turned off, with a warning (see [Public ports](#public-ports-funnel)).
- **Expose anything publicly on its own.** It uses Serve (tailnet-only). Funnel
  is used only for the ports you list in `funnel_ports`, one by one.
- **Leave its own mappings behind, if it gets the chance.** On shutdown it
  withdraws what it published. On startup it clears what a previous run left
  behind, but only mappings that run recorded as its own, and only where the port
  has stopped listening or is no longer wanted. Killed without a restart
  (`SIGKILL`, a crash, a power cut), it leaves its mappings up, **Funnel
  included**, until the next start: see [SECURITY.md](SECURITY.md).

## How it compares

ts-autoserve doesn't do anything `tailscale serve` can't. It runs Serve for you,
as servers come and go. How it compares with doing that by hand, and with
[tsdproxy](https://github.com/almeidapaulopt/tsdproxy), the best-known tool that
automates Tailscale proxies (compared with its latest stable release, v2.3.4):

| | ts-autoserve | `tailscale serve` | tsdproxy |
|---|---|---|---|
| What you do per service | nothing | one command per port | add Docker labels, or an entry in a YAML list |
| Where it's reachable | `<machine>.<tailnet>.ts.net:<port>` | same | its own tailnet machine, `<name>.<tailnet>.ts.net` |
| When it's removed | when the port stops listening | when you turn it off (`--bg` survives reboots) | when the container stops or its list entry is removed |
| What it needs | operator permission on tailscaled | same | an auth key, an OAuth client or a login per proxy, plus the Docker socket for labels |
| Public (Funnel) | opt-in per port (`funnel_ports`) | with `tailscale funnel` | opt-in per port |
| Extras | Telegram or webhook notifications | Tailscale Services, for a name per service | dashboard, TCP/UDP, webhook notifications, REST API |

Use plain `tailscale serve --bg` when you have one or two ports that never
change. Use tsdproxy for long-running containers that deserve their own name and
device. ts-autoserve is for dev servers, which move ports, restart all day, and
aren't worth naming.

## Roadmap

- **v0.1:** host ports, macOS and Linux, Telegram and webhook notifications.
  Prebuilt binaries since v0.1.1.
- **v0.2:** `status` and `status -json`: each published URL with the process
  behind it, in text or in a documented JSON schema. The systemd unit is escaped
  properly, and the tailscaled client and the service installer have tests.
- **v0.3 (unreleased):** Docker containers with published ports, discovered
  through the Docker API and mapped the same way. That means one host with one
  port per service, not one tailnet device per container. A port goes up only
  once its server answers, Linux machines without `ss` read `/proc`, Funnel can
  be turned on port by port, and a port can have a Tailscale Service name.

## Security

Publishing ports automatically has risks. Read [SECURITY.md](SECURITY.md) before
running it on a machine that has more than dev servers on it.

## License

MIT. See [LICENSE](LICENSE).
