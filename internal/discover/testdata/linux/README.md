# Linux socket fixtures

Output of `ss -lntpH` and `/proc/net/tcp` for the parsers in `linux.go`.

The distro directories are real captures. Each ran in a container of that
image, after installing the distro's own `ss` package (`iproute2` on Debian,
`iproute` on Fedora, `iproute2-ss` on Alpine) and Python. As root, one Python
process listened on 127.0.0.1:5173, 0.0.0.0:8080 and the container's own
address on 9000 (0.0.0.0 on Fedora, whose image has no `hostname`); a second
one, run by an unprivileged user (uid 1000), listened on 127.0.0.1:3001.

| directory | ss | file |
|---|---|---|
| `debian-12` | iproute2 6.1.0 | `ss-root.txt` as root, `ss-user.txt` as uid 1000 |
| `fedora-41` | iproute2 6.10.0 | same |
| `alpine-3.20` | iproute2 6.9.0 | same |
| `alpine-3.20-busybox` | none | busybox has no `ss`, so only `/proc/net/tcp` |

Even root sees no process for the other user's socket: Docker drops
CAP_SYS_PTRACE, which reading another user's `/proc/<pid>/fd` needs.

The kernel the captures ran on had IPv6 compiled out, so `handwritten/` covers
what they could not: IPv6 and wildcard addresses, a socket shared by two
processes and an interface zone in `ss`, and `/proc/net/tcp6` written by hand
from the kernel's format (each 32-bit word in host byte order, little-endian
here).
