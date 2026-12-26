package discover

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Host reads listening TCP sockets from the OS: lsof on macOS/BSD, ss on Linux
// (or /proc, where there is no ss).
//
// Only binds Serve can reach count: it forwards to 127.0.0.1, so that address and
// wildcards. A server bound to one LAN address is deliberately not ours to
// publish, and one bound only to ::1 would be published broken.
type Host struct {
	// HideDockerProxy leaves out Docker's proxy processes, for when Docker is in
	// use but its socket was not found: nothing can say whether the container
	// behind one opted out.
	HideDockerProxy bool
}

func (Host) Name() string { return "host" }

func (h Host) Listeners(ctx context.Context) ([]Listener, error) {
	var ls []Listener
	var err error
	switch runtime.GOOS {
	case "linux":
		ls, err = h.fromLinux(ctx)
	default:
		ls, err = h.fromLsof(ctx)
	}
	if h.HideDockerProxy {
		ls = slices.DeleteFunc(ls, Listener.DockerProxy)
	}
	return ls, err
}

// lsof -nP -iTCP -sTCP:LISTEN, one row per socket:
//
//	node  4615 dev  23u  IPv4 0x... 0t0 TCP 127.0.0.1:4615 (LISTEN)
func (Host) fromLsof(ctx context.Context) ([]Listener, error) {
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-iTCP", "-sTCP:LISTEN").Output()
	if err != nil {
		// lsof exits 1 when nothing matches; that is not a failure.
		if ee, ok := err.(*exec.ExitError); ok && len(out) == 0 && ee.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("lsof: %w", err)
	}
	return parseLsof(out), nil
}

func parseLsof(out []byte) []Listener {
	seen := map[int]Listener{}
	for _, line := range strings.Split(string(out), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 9 {
			continue
		}
		port, ok := localPort(f[8])
		if !ok {
			continue
		}
		pid, _ := strconv.Atoi(f[1])
		keep(seen, Listener{Port: port, PID: pid, Proc: f[0], Source: "host", viaIPv6: f[4] == "IPv6"})
	}
	return values(seen)
}

// localPort accepts the address forms that 127.0.0.1:<port> reaches: wildcard
// (*:3000, 0.0.0.0:3000, [::]:3000) and 127.0.0.1 itself. Other loopback addresses
// (::1, 127.0.1.1) do not answer there. [::] assumes the usual dual-stack socket;
// with bindv6only set it would not answer either, and the readiness probe has the
// last word on that. The parsing is left to the standard library, so an IPv6 address carrying an
// interface zone, which macOS lsof writes, still parses.
func localPort(addr string) (int, bool) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	switch host {
	case "", "*", "localhost": // wildcard as lsof and ss spell it
		return port, true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i] // drop the zone: ::1%lo0 -> ::1
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return 0, false
	}
	// Unmap first, so ::ffff:127.0.0.1 counts as 127.0.0.1.
	ip = ip.Unmap()
	if ip != netip.AddrFrom4([4]byte{127, 0, 0, 1}) && !ip.IsUnspecified() {
		return 0, false
	}
	return port, true
}

func values(m map[int]Listener) []Listener {
	out := make([]Listener, 0, len(m))
	for _, l := range m {
		out = append(out, l)
	}
	return out
}
