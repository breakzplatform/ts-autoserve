package discover

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDockerProxyNames(t *testing.T) {
	for proc, want := range map[string]bool{
		"docker-proxy": true, "docker-pr": true, "com.docker.backend": true, "com.docke": true,
		"vpnkit-bridge": true, "rootlesskit": true, "rootlessport": true,
		"node": false, "dockerd": false, "": false,
	} {
		if got := (Listener{Proc: proc}).DockerProxy(); got != want {
			t.Errorf("DockerProxy(%q) = %v, want %v", proc, got, want)
		}
	}
	if !(Listener{}).MaybeDockerProxy() {
		t.Error("a listener with no name may be Docker's proxy")
	}
	if (Listener{Proc: "node", PID: 3}).MaybeDockerProxy() {
		t.Error("a named process is not Docker's proxy")
	}
}

// A fake ss reports docker-proxy; a host told to hide it does.
func TestHostHidesDockerProxy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads ss")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'LISTEN 0 4096 0.0.0.0:3000 0.0.0.0:* users:((\"docker-proxy\",pid=9,fd=4))'\n"
	if err := os.WriteFile(filepath.Join(dir, "ss"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for hide, want := range map[bool]int{false: 1, true: 0} {
		ls, err := Host{HideDockerProxy: hide}.Listeners(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(ls) != want {
			t.Errorf("HideDockerProxy=%v: %+v, want %d listeners", hide, ls, want)
		}
	}
}

func TestLocalPortAcceptsLocalBinds(t *testing.T) {
	for _, addr := range []string{
		"*:3000",
		"0.0.0.0:3000",
		"[::]:3000",
		"127.0.0.1:5173",
		"127.0.1.1:5173",
		"[::1]:5173",
		"[::1%lo0]:5173", // macOS lsof appends the interface zone
		"[::ffff:127.0.0.1]:8080",
		"localhost:8080",
	} {
		if _, ok := localPort(addr); !ok {
			t.Errorf("localPort(%q) rejected a local bind", addr)
		}
	}
}

func TestLocalPortRejectsOtherBinds(t *testing.T) {
	for _, addr := range []string{
		"192.168.1.20:3000", // one LAN address: not ours to publish
		"[fe80::1%en0]:3000",
		"127.0.0.1:0",
		"127.0.0.1:70000",
		"127.0.0.1:*",
		"3000",
		"",
	} {
		if port, ok := localPort(addr); ok {
			t.Errorf("localPort(%q) = %d, want rejected", addr, port)
		}
	}
}
