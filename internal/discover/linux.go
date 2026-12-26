package discover

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// fromLinux asks ss first, and reads /proc itself when ss is missing or
// fails: Alpine and other busybox systems ship no ss at all, and a stripped
// one may not take -p. The two agree on what they report; ss is only first
// because it is what people check against when something looks off.
func (h Host) fromLinux(ctx context.Context) ([]Listener, error) {
	ls, err := h.fromSS(ctx)
	if err == nil {
		return ls, nil
	}
	ls, perr := fromProc("/proc", binary.NativeEndian)
	if perr != nil {
		return nil, fmt.Errorf("%w; reading /proc instead: %v", err, perr)
	}
	slog.Debug("ss unavailable; read /proc instead", "err", err)
	return ls, nil
}

// ss -lntpH, one row per socket:
//
//	LISTEN 0 511 127.0.0.1:5173 0.0.0.0:* users:(("node",pid=812,fd=23))
func (Host) fromSS(ctx context.Context) ([]Listener, error) {
	out, err := exec.CommandContext(ctx, "ss", "-lntpH").Output()
	if err != nil {
		return nil, fmt.Errorf("ss: %w", err)
	}
	return parseSS(out), nil
}

// ssProc reads the users column from its end, the only part a process cannot
// write: everything before the last pid may be its own name, which it can set to
// something that looks like another pid.
var ssProc = regexp.MustCompile(`users:\(\("(.*)",pid=(\d+),fd=\d+\)\)\s*$`)

// parseSS reads ss -lntpH output. The users column is absent for sockets of
// other users unless ss runs as root; those come back with PID 0. A socket
// shared by several processes (a forking server) is named after the last.
func parseSS(out []byte) []Listener {
	seen := map[int]Listener{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		port, ok := localPort(f[3])
		if !ok {
			continue
		}
		l := Listener{Port: port, Source: "host", viaIPv6: strings.HasPrefix(f[3], "[") && !strings.Contains(f[3], "ffff")}
		if m := ssProc.FindStringSubmatch(line); m != nil {
			l.Proc = m[1]
			if i := strings.LastIndex(l.Proc, `,("`); i >= 0 {
				l.Proc = l.Proc[i+3:]
			}
			l.PID, _ = strconv.Atoi(m[2])
		}
		keep(seen, l)
	}
	return values(seen)
}

// keep records l unless the port is already known. One port often shows up
// twice, as an IPv4 and an IPv6 socket. Serve dials 127.0.0.1, so the IPv4 one is
// the server it reaches, named or not; otherwise the one that names its process
// wins.
func keep(seen map[int]Listener, l Listener) {
	if prev, dup := seen[l.Port]; dup {
		if prev.viaIPv6 == l.viaIPv6 && (prev.PID != 0 || l.PID == 0) {
			return
		}
		if prev.viaIPv6 != l.viaIPv6 && l.viaIPv6 {
			return
		}
	}
	seen[l.Port] = l
}

// tcpListen is TCP_LISTEN in the st column of /proc/net/tcp.
const tcpListen = "0A"

// fromProc reads listening sockets straight from the kernel: /proc/net/tcp and
// tcp6 for the sockets, then every /proc/<pid>/fd for who holds each one. Like
// ss without root, it can only see into the fds of this user's processes;
// everyone else's sockets come back with PID 0.
//
// order is the byte order the kernel printed addresses in, the host's own;
// tests pass it explicitly so fixtures captured on x86 read the same anywhere.
func fromProc(root string, order binary.ByteOrder) ([]Listener, error) {
	sockets := map[uint64]procSocket{}
	for _, name := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile(filepath.Join(root, "net", name))
		if err != nil {
			if name == "tcp6" && os.IsNotExist(err) {
				continue // a kernel built without IPv6
			}
			return nil, err
		}
		for _, s := range parseProcNet(data, order) {
			if _, dup := sockets[s.inode]; !dup {
				sockets[s.inode] = s
			}
		}
	}

	owners := socketOwners(root, sockets)
	seen := map[int]Listener{}
	for inode, s := range sockets {
		l := Listener{Port: s.port, Source: "host", viaIPv6: s.ipv6}
		if pid, ok := owners[inode]; ok {
			l.PID = pid
			l.Proc = procName(root, pid)
		}
		keep(seen, l)
	}
	return values(seen), nil
}

type procSocket struct {
	port  int
	inode uint64
	ipv6  bool
}

// parseProcNet reads /proc/net/tcp or tcp6 and returns the listening sockets
// bound to loopback or a wildcard. A row looks like this, the address in hex
// as the kernel's 32-bit words in host byte order, then the port:
//
//	0: 0100007F:1435 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 15671 ...
func parseProcNet(data []byte, order binary.ByteOrder) []procSocket {
	var out []procSocket
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 || f[3] != tcpListen {
			continue // the header, or a connection rather than a listener
		}
		addr, ok := procAddr(f[1], order)
		if !ok {
			continue
		}
		port, ok := localPort(addr.String())
		if !ok {
			continue
		}
		inode, err := strconv.ParseUint(f[9], 10, 64)
		if err != nil || inode == 0 {
			continue
		}
		ip := addr.Addr()
		out = append(out, procSocket{port: port, inode: inode, ipv6: ip.Is6() && !ip.Is4In6()})
	}
	return out
}

// procAddr decodes "0100007F:1435" (IPv4) or a 32-digit IPv6 address and port.
func procAddr(s string, order binary.ByteOrder) (netip.AddrPort, bool) {
	hexIP, hexPort, ok := strings.Cut(s, ":")
	if !ok {
		return netip.AddrPort{}, false
	}
	raw, err := hex.DecodeString(hexIP)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return netip.AddrPort{}, false
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	// hex.DecodeString read each word big-endian; put it back in the order the
	// kernel held it in memory, which is network order.
	ip := make([]byte, len(raw))
	for i := 0; i < len(raw); i += 4 {
		order.PutUint32(ip[i:], binary.BigEndian.Uint32(raw[i:]))
	}
	addr, _ := netip.AddrFromSlice(ip)
	return netip.AddrPortFrom(addr, uint16(port)), true
}

// socketOwners finds which process holds each socket inode, by reading the
// fd links under /proc/<pid>/fd. Processes it may not look into are skipped.
func socketOwners(root string, sockets map[uint64]procSocket) map[uint64]int {
	owners := map[uint64]int{}
	if len(sockets) == 0 {
		return owners
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return owners
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		dir := filepath.Join(root, e.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // another user's process, or one that just exited
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil {
				continue
			}
			num, ok := strings.CutPrefix(link, "socket:[")
			if !ok {
				continue
			}
			inode, err := strconv.ParseUint(strings.TrimSuffix(num, "]"), 10, 64)
			if err != nil {
				continue
			}
			if _, want := sockets[inode]; want {
				if _, dup := owners[inode]; !dup {
					owners[inode] = pid
				}
			}
		}
	}
	return owners
}

// procName is the command name, as ss and ps print it.
func procName(root string, pid int) string {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
