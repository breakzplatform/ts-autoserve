package discover

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The fixtures are described in testdata/linux/README.md. In every capture a
// root process (python3) listens on 127.0.0.1:5173, 0.0.0.0:8080 and the
// container's own address on 9000, and a uid 1000 process on 127.0.0.1:3001.

func fixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "linux", path))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// summary renders listeners as "port:proc/pid" in port order, to compare in one line.
func summary(ls []Listener) string {
	sort.Slice(ls, func(i, j int) bool { return ls[i].Port < ls[j].Port })
	parts := make([]string, len(ls))
	for i, l := range ls {
		parts[i] = fmt.Sprintf("%d:%s/%d", l.Port, l.Proc, l.PID)
	}
	return strings.Join(parts, " ")
}

func TestParseSSFromDistros(t *testing.T) {
	for _, tc := range []struct {
		file string
		want string
	}{
		// As root: the root process is named, the other user's is not.
		// 9000 is bound to the container's LAN address and is left out.
		{"debian-12/ss-root.txt", "3001:/0 5173:python3/3199 8080:python3/3199"},
		{"alpine-3.20/ss-root.txt", "3001:/0 5173:python3/15 8080:python3/15"},
		// Fedora's image has no hostname command, so 9000 went to 0.0.0.0.
		{"fedora-41/ss-root.txt", "3001:/0 5173:python3/32 8080:python3/32 9000:python3/32"},
		// As the unprivileged user: only its own process is named.
		{"debian-12/ss-user.txt", "3001:python3/3203 5173:/0 8080:/0"},
		{"alpine-3.20/ss-user.txt", "3001:python3/16 5173:/0 8080:/0"},
		{"fedora-41/ss-user.txt", "3001:python3/35 5173:/0 8080:/0 9000:/0"},
	} {
		if got := summary(parseSS(fixture(t, tc.file))); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.file, got, tc.want)
		}
	}
}

func TestParseSSIPv6AndSharedSockets(t *testing.T) {
	got := summary(parseSS(fixture(t, "handwritten/ss.txt")))
	// 3000 is shared by two processes and named after the last; 5173 shows up
	// twice and counts once. 4321 is bound to ::1 and 53 to 127.0.0.53, neither
	// of which Serve's 127.0.0.1 reaches; the link-local bind on 9000 is not local.
	want := "3000:node/813 5173:node/913"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Serve reaches the IPv4 socket, so that is the one whose process counts, even
// when it cannot be named and the IPv6 one can.
func TestParseSSPrefersTheSocketServeReaches(t *testing.T) {
	v4 := "LISTEN 0 511 0.0.0.0:3000 0.0.0.0:*\n"
	v6 := `LISTEN 0 511 [::]:3000 [::]:* users:(("node",pid=812,fd=23))` + "\n"
	for _, out := range []string{v4 + v6, v6 + v4} {
		if got, want := summary(parseSS([]byte(out))), "3000:/0"; got != want {
			t.Errorf("%q: got %s, want %s", out, got, want)
		}
	}
	// Of two IPv4 lines, the one that names its process.
	named := `LISTEN 0 511 0.0.0.0:3000 0.0.0.0:* users:(("node",pid=812,fd=23))` + "\n"
	if got, want := summary(parseSS([]byte(v4+named))), "3000:node/812"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestParseSSCannotBeSpoofedByAProcessName(t *testing.T) {
	// A process names itself with prctl(PR_SET_NAME), up to 15 bytes. It must not
	// pass for pid 1, which could make it look spawned by something it was not.
	for _, comm := range []string{`x",pid=1`, `",pid=1,fd=2`, `",pid=1,fd=2)`, `",pid=1,fd=2),(`, `x",pid=1,fd=2))`} {
		out := []byte(`LISTEN 0 511 127.0.0.1:3000 0.0.0.0:* users:(("` + comm + `",pid=812,fd=23))` + "\n")
		ls := parseSS(out)
		if len(ls) != 1 || ls[0].PID != 812 {
			t.Errorf("comm %q: %+v, want pid 812", comm, ls)
		}
	}
}

func TestParseProcNetFromDistros(t *testing.T) {
	for _, dir := range []string{"debian-12", "fedora-41", "alpine-3.20", "alpine-3.20-busybox"} {
		socks := parseProcNet(fixture(t, dir+"/proc-net-tcp.txt"), binary.LittleEndian)
		var ports []int
		for _, s := range socks {
			ports = append(ports, s.port)
		}
		sort.Ints(ports)
		// Established and TIME_WAIT rows (the package downloads) are skipped,
		// and so is 9000 on the container's own address, except on Fedora.
		want := "3001 5173 8080"
		if dir == "fedora-41" {
			want += " 9000"
		}
		if got := strings.Trim(fmt.Sprint(ports), "[]"); got != want {
			t.Errorf("%s: ports %s, want %s", dir, got, want)
		}
	}
}

func TestParseProcNetIPv6(t *testing.T) {
	socks := parseProcNet(fixture(t, "handwritten/proc-net-tcp6.txt"), binary.LittleEndian)
	got := map[int]uint64{}
	for _, s := range socks {
		got[s.port] = s.inode
	}
	// [::]:3000 and [::ffff:127.0.0.1]:8081 are reached through 127.0.0.1;
	// [::1]:4321 and [fe80::1]:9001 are not, and the ::1:3000 row is a connection.
	want := map[int]uint64{3000: 20001, 8081: 20003}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for port, inode := range want {
		if got[port] != inode {
			t.Errorf("port %d: inode %d, want %d", port, got[port], inode)
		}
	}
}

func TestProcAddrByteOrder(t *testing.T) {
	for _, tc := range []struct {
		in    string
		order binary.ByteOrder
		want  string
	}{
		{"0100007F:1435", binary.LittleEndian, "127.0.0.1:5173"},
		{"7F000001:1435", binary.BigEndian, "127.0.0.1:5173"},
		{"00000000000000000000000001000000:10E1", binary.LittleEndian, "[::1]:4321"},
		{"00000000000000000000000000000001:10E1", binary.BigEndian, "[::1]:4321"},
	} {
		got, ok := procAddr(tc.in, tc.order)
		if !ok || got.String() != tc.want {
			t.Errorf("procAddr(%q) = %v, %v; want %s", tc.in, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"", "0100007F", "0100007G:1435", "01007F:1435", "0100007F:XYZ"} {
		if got, ok := procAddr(bad, binary.LittleEndian); ok {
			t.Errorf("procAddr(%q) = %v, want rejected", bad, got)
		}
	}
}

// fakeProc lays out a /proc with the Alpine busybox capture as net/tcp and two
// processes holding its sockets, plus the noise a real /proc has.
func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mk := func(path, body string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, path string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Fatal(err)
		}
	}
	mk("net/tcp", string(fixture(t, "alpine-3.20-busybox/proc-net-tcp.txt")))
	// No net/tcp6: a kernel without IPv6.
	mk("15/comm", "python3\n")
	link("/dev/null", "15/fd/0")
	link("socket:[10641]", "15/fd/3") // 127.0.0.1:5173
	link("socket:[10643]", "15/fd/4") // 0.0.0.0:8080
	link("socket:[10645]", "15/fd/5") // the container's address, 9000
	link("socket:[99999]", "15/fd/6") // some socket that is not listening
	mk("16/comm", "python3\n")
	link("socket:[12480]", "16/fd/3") // 127.0.0.1:3001
	mk("self/comm", "not a pid\n")
	mk("sys/kernel/hostname", "example-host\n")
	return root
}

func TestFromProcNamesTheOwners(t *testing.T) {
	ls, err := fromProc(fakeProc(t), binary.LittleEndian)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := summary(ls), "3001:python3/16 5173:python3/15 8080:python3/15"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestFromProcWithoutFdsReportsNoOwner(t *testing.T) {
	// Another user's processes: their fd directories cannot be read, which
	// looks the same as their not being there.
	root := fakeProc(t)
	for _, pid := range []string{"15", "16"} {
		if err := os.RemoveAll(filepath.Join(root, pid, "fd")); err != nil {
			t.Fatal(err)
		}
	}
	ls, err := fromProc(root, binary.LittleEndian)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := summary(ls), "3001:/0 5173:/0 8080:/0"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestFromProcWithoutNetTCPFails(t *testing.T) {
	if _, err := fromProc(t.TempDir(), binary.LittleEndian); err == nil {
		t.Fatal("want an error when /proc/net/tcp is missing")
	}
}

// listenLocal opens a listener on a free loopback port, as a dev server would.
func listenLocal(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

func findPort(ls []Listener, port int) (Listener, bool) {
	for _, l := range ls {
		if l.Port == port {
			return l, true
		}
	}
	return Listener{}, false
}

func TestFromProcFindsThisProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the real /proc")
	}
	port := listenLocal(t)
	ls, err := fromProc("/proc", binary.NativeEndian)
	if err != nil {
		t.Fatal(err)
	}
	l, ok := findPort(ls, port)
	if !ok {
		t.Fatalf("port %d not found in %s", port, summary(ls))
	}
	if l.PID != os.Getpid() || l.Proc == "" {
		t.Errorf("port %d: pid %d proc %q, want pid %d and a name", port, l.PID, l.Proc, os.Getpid())
	}
}

func TestHostFallsBackToProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fallback is Linux only")
	}
	noSS := t.TempDir()
	// An ss that cannot do -p, the way a stripped-down one fails.
	brokenSS := t.TempDir()
	script := "#!/bin/sh\necho \"ss: invalid option -- 'p'\" >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(brokenSS, "ss"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	port := listenLocal(t)
	for name, path := range map[string]string{"no ss": noSS, "ss without -p": brokenSS} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PATH", path)
			ls, err := Host{}.Listeners(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if l, ok := findPort(ls, port); !ok || l.PID != os.Getpid() {
				t.Errorf("port %d: got %+v (found %v), want this process", port, l, ok)
			}
		})
	}
}
