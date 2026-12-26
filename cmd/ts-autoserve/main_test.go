package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/breakzplatform/ts-autoserve/internal/config"
	"github.com/breakzplatform/ts-autoserve/internal/daemon"
	"github.com/breakzplatform/ts-autoserve/internal/discover"
	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/tsserve"
	"tailscale.com/ipn"
)

// The version a release stamps in with -ldflags is what both spellings print.
func TestVersionFromLdflags(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "ts-autoserve")
	build := exec.Command("go", "build", "-ldflags", "-X main.version=v9.8.7", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"version"}, {"-version"}} {
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "ts-autoserve v9.8.7" {
			t.Errorf("%v printed %q, want ts-autoserve v9.8.7", args, got)
		}
	}
}

const nodeName = "laptop.example-tailnet.ts.net"

// funnelCaps are the node capabilities a tailnet that allows Funnel grants.
var funnelCaps = []string{"https", "funnel", "https://tailscale.com/cap/funnel-ports?ports=443,8443,10000"}

// fakeTailscaled answers the local API on a unix socket, so these tests run the
// real client against what the real daemon would be told.
type fakeTailscaled struct {
	mu        sync.Mutex
	caps      []string
	tags      []string
	adverts   []string
	prefsFail bool
	readsFail int // serve config reads to refuse
	serve     []byte
	power     *power // nil: never dies
	onWrite   func() // called with mu held, after every change
}

func (f *fakeTailscaled) spend() bool { return f.power == nil || f.power.spend() }

func (f *fakeTailscaled) wrote() {
	if f.onWrite != nil {
		f.onWrite()
	}
}

func etag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (f *fakeTailscaled) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/localapi/v0/status":
		capMap := map[string]any{}
		for _, c := range f.caps {
			capMap[c] = nil
		}
		self := map[string]any{"DNSName": nodeName + ".", "CapMap": capMap}
		if len(f.tags) > 0 {
			self["Tags"] = f.tags
		}
		json.NewEncoder(w).Encode(map[string]any{
			"BackendState": "Running", "Self": self,
			"CurrentTailnet": map[string]any{"MagicDNSSuffix": "example-tailnet.ts.net"},
		})
	case "/localapi/v0/prefs":
		if r.Method == http.MethodPatch {
			if f.prefsFail || !f.spend() {
				http.Error(w, "prefs refused", http.StatusInternalServerError)
				return
			}
			var mp ipn.MaskedPrefs
			if err := json.NewDecoder(r.Body).Decode(&mp); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.adverts = mp.AdvertiseServices
			f.wrote()
		}
		json.NewEncoder(w).Encode(ipn.Prefs{AdvertiseServices: f.adverts})
	case "/localapi/v0/serve-config":
		switch r.Method {
		case http.MethodGet:
			if f.readsFail > 0 {
				f.readsFail--
				http.Error(w, "busy", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Etag", etag(f.serve))
			w.Write(f.serve)
		case http.MethodPost:
			if r.Header.Get("If-Match") != etag(f.serve) {
				http.Error(w, "etag mismatch", http.StatusPreconditionFailed)
				return
			}
			if !f.spend() {
				http.Error(w, "the daemon is dead", http.StatusInternalServerError)
				return
			}
			f.serve, _ = io.ReadAll(r.Body)
			f.wrote()
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeTailscaled) config(t *testing.T) ipn.ServeConfig {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var sc *ipn.ServeConfig
	if err := json.Unmarshal(f.serve, &sc); err != nil {
		t.Fatalf("decode serve config %q: %v", f.serve, err)
	}
	if sc == nil {
		return ipn.ServeConfig{}
	}
	return *sc
}

func startDaemon(t *testing.T, f *fakeTailscaled, yaml string) (*daemon.Daemon, error) {
	t.Helper()
	dir, pub := f.connect(t)
	return prepareFrom(context.Background(), pub, state.New(state.DefaultPath()), writeConfig(t, dir, yaml))
}

func prepareFrom(ctx context.Context, pub *tsserve.Client, store *state.Store, path string) (*daemon.Daemon, error) {
	cfg, err := load(path, "")
	if err != nil {
		return nil, err
	}
	return prepare(ctx, pub, store, cfg, false)
}

// connect serves f on a unix socket, with a state directory of its own.
func (f *fakeTailscaled) connect(t *testing.T) (string, *tsserve.Client) {
	t.Helper()
	if f.serve == nil {
		f.serve = []byte("null")
	}
	dir, err := os.MkdirTemp("", "ts") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	socket := filepath.Join(dir, "tailscaled.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(f)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return dir, tsserve.NewAt(socket)
}

func writeConfig(t *testing.T, dir, yaml string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("docker: {enabled: false}\n"+yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type listening []int

func (listening) Name() string { return "test" }

func (l listening) Listeners(context.Context) ([]discover.Listener, error) {
	out := make([]discover.Listener, 0, len(l))
	for _, port := range l {
		out = append(out, discover.Listener{Port: port, PID: 1, Proc: "server", Source: "test"})
	}
	return out, nil
}

func hostPort(port int) ipn.HostPort {
	return ipn.HostPort(nodeName + ":" + strconv.Itoa(port))
}

func TestRefusesToStartWithoutFunnelAccess(t *testing.T) {
	for name, caps := range map[string][]string{
		"no attribute": {"https"},
		"port closed":  {"https", "funnel", "https://tailscale.com/cap/funnel-ports?ports=443"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeTailscaled{caps: caps}
			_, err := startDaemon(t, f, `funnel_ports: ["8443"]`+"\n")
			if err == nil || !strings.Contains(err.Error(), "funnel_ports") {
				t.Fatalf("err = %v, want a refusal naming funnel_ports", err)
			}
		})
	}
}

func TestRefusesToStartServicesOnAnUntaggedNode(t *testing.T) {
	f := &fakeTailscaled{}
	_, err := startDaemon(t, f, `services: {"5173": web}`+"\n")
	if err == nil || !strings.Contains(err.Error(), "tagged node") {
		t.Fatalf("err = %v, want a refusal about tags", err)
	}
}

func TestFunnelGoesOnThroughTheWiring(t *testing.T) {
	f := &fakeTailscaled{caps: funnelCaps}
	d, err := startDaemon(t, f, "mode: dev\ndev_ports: [\"3000\"]\nready_timeout: 0\nfunnel_ports: [\"8443\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	d.Sources = []discover.Source{listening{3000, 8443}}
	if err := d.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	if want := map[ipn.HostPort]bool{hostPort(8443): true}; !reflect.DeepEqual(sc.AllowFunnel, want) {
		t.Fatalf("AllowFunnel = %v, want %v", sc.AllowFunnel, want)
	}
	if sc.TCP[3000] == nil || sc.TCP[8443] == nil {
		t.Fatalf("TCP = %v, want both ports", sc.TCP)
	}
}

func TestServiceGoesOnThroughTheWiring(t *testing.T) {
	f := &fakeTailscaled{tags: []string{"tag:dev"}}
	d, err := startDaemon(t, f, "mode: dev\ndev_ports: [\"5173\"]\nready_timeout: 0\nservices: {\"5173\": web}\n")
	if err != nil {
		t.Fatal(err)
	}
	d.Sources = []discover.Source{listening{5173}}
	if err := d.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.config(t).Services["svc:web"] == nil {
		t.Fatalf("services = %+v, want svc:web", f.config(t).Services)
	}
	if !reflect.DeepEqual(f.adverts, []string{"svc:web"}) {
		t.Fatalf("advertised %v", f.adverts)
	}
}

func TestFailedAdvertiseTakesOnlyThatPortBackDown(t *testing.T) {
	f := &fakeTailscaled{caps: funnelCaps, tags: []string{"tag:dev"}, prefsFail: true}
	d, err := startDaemon(t, f, "mode: dev\ndev_ports: [\"5173\"]\nready_timeout: 0\nfunnel_ports: [\"8443\"]\nservices: {\"5173\": web}\n")
	if err != nil {
		t.Fatal(err)
	}
	d.Sources = []discover.Source{listening{5173, 8443}}
	ctx := context.Background()
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.TCP[5173] != nil || len(sc.Services) != 0 || !sc.AllowFunnel[hostPort(8443)] {
		t.Fatalf("after a failed advertise: %+v, want 5173 down and 8443 up", sc)
	}

	f.mu.Lock()
	f.prefsFail = false
	f.mu.Unlock()
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.TCP[5173] == nil || sc.Services["svc:web"] == nil {
		t.Fatalf("not retried once advertising worked: %+v", sc)
	}
}

// The real Funnel state decides what happens at startup, through the real client.
func TestStartupClosesWhatIsNoLongerWanted(t *testing.T) {
	public := fmt.Sprintf(`{"TCP":{"8443":{"HTTPS":true}},"Web":{"%[1]s":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8443"}}}},"AllowFunnel":{"%[1]s":true}}`, hostPort(8443))
	statePath := func() string { return state.DefaultPath() }
	for _, tc := range []struct {
		name      string
		prepare   func(t *testing.T)
		listening listening
		wantUp    bool
		wantOpen  bool
	}{
		{"recorded, off the list, still running", func(t *testing.T) {
			if err := state.New(statePath()).Save(state.Record{8443: {Mapping: true, Funnel: true}}); err != nil {
				t.Fatal(err)
			}
		}, listening{8443}, true, false},
		{"recorded, server stopped", func(t *testing.T) {
			if err := state.New(statePath()).Save(state.Record{8443: {Mapping: true, Funnel: true}}); err != nil {
				t.Fatal(err)
			}
		}, nil, false, false},
		{"published by the last run, opened by hand since", func(t *testing.T) {
			if err := state.New(statePath()).Save(state.Record{8443: {Mapping: true}}); err != nil {
				t.Fatal(err)
			}
		}, nil, true, true},
		{"no state file yet: the user's", func(*testing.T) {}, listening{8443}, true, true},
		{"state file corrupt", func(t *testing.T) {
			if err := os.MkdirAll(filepath.Dir(statePath()), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statePath(), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil, true, false},
		{"recorded file names something else: the user's", func(t *testing.T) {
			if err := state.New(statePath()).Save(state.Record{3000: {Mapping: true}}); err != nil {
				t.Fatal(err)
			}
		}, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTailscaled{serve: []byte(public)}
			d, err := startDaemon(t, f, "mode: all\nport_range: [\"8000-9000\"]\nready_timeout: 0\n")
			if err != nil {
				t.Fatal(err)
			}
			tc.prepare(t)
			d.Sources = []discover.Source{tc.listening}
			if err := d.Once(context.Background()); err != nil {
				t.Fatal(err)
			}
			sc := f.config(t)
			if up := sc.TCP[8443] != nil; up != tc.wantUp {
				t.Errorf("mapping up = %v, want %v: %+v", up, tc.wantUp, sc)
			}
			if open := sc.AllowFunnel[hostPort(8443)]; open != tc.wantOpen {
				t.Errorf("public = %v, want %v: %+v", open, tc.wantOpen, sc)
			}
		})
	}
}

// -once goes through the startup pass, or it would forget the last run's ports.
func TestOnceKeepsTheLastRunsPorts(t *testing.T) {
	f := &fakeTailscaled{}
	d, err := startDaemon(t, f, "mode: dev\ndev_ports: [\"3000\",\"5173\"]\nready_timeout: 0\n")
	if err != nil {
		t.Fatal(err)
	}
	store := state.New(state.DefaultPath())
	if err := store.Save(state.Record{3000: {Mapping: true}}); err != nil {
		t.Fatal(err)
	}
	f.serve = []byte(`{"TCP":{"3000":{"HTTPS":true}},"Web":{"laptop.example-tailnet.ts.net:3000":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}}}`)
	d.Sources = []discover.Source{listening{3000, 5173}}
	if err := execute(context.Background(), d, true); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := (state.Record{3000: {Mapping: true}, 5173: {Mapping: true}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("state = %v, want %v", got, want)
	}
}

// silentServers accepts connections and never replies.
func silentServers(t *testing.T, n int) []int {
	t.Helper()
	var ports []int
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { conn.Close() })
			}
		}()
		ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
	}
	return ports
}

func TestProbeHoldsBackASilentServerThroughTheWiring(t *testing.T) {
	const timeout = 300 * time.Millisecond
	silent := silentServers(t, 5)
	var quoted []string
	for _, port := range silent {
		quoted = append(quoted, fmt.Sprintf("%q", strconv.Itoa(port)))
	}
	answering := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(answering.Close)
	port := answering.Listener.Addr().(*net.TCPAddr).Port
	quoted = append(quoted, fmt.Sprintf("%q", strconv.Itoa(port)))

	f := &fakeTailscaled{}
	d, err := startDaemon(t, f, fmt.Sprintf("mode: dev\ndev_ports: [%s]\nready_timeout: %s\n", strings.Join(quoted, ","), timeout))
	if err != nil {
		t.Fatal(err)
	}
	d.Sources = []discover.Source{listening(append(silent, port))}
	start := time.Now()
	if err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= 2*timeout {
		t.Errorf("poll took %v, want about one probe timeout (%v)", took, timeout)
	}
	sc := f.config(t)
	if sc.TCP[uint16(port)] == nil {
		t.Errorf("the server that answers was not published: %v", sc.TCP)
	}
	for _, p := range silent {
		if sc.TCP[uint16(p)] != nil {
			t.Errorf("silent port %d was published", p)
		}
	}
}

func TestSourcesHideDockerProxyOnlyWhenDockerIsNotTurnedOff(t *testing.T) {
	ctx := context.Background()
	off := false
	t.Setenv("DOCKER_HOST", "unix:///does/not/exist.sock")
	if got := sources(ctx, config.Docker{Enabled: &off}); !reflect.DeepEqual(got, []discover.Source{discover.Host{}}) {
		t.Errorf("docker.enabled false: %+v", got)
	}
	want := []discover.Source{discover.Host{HideDockerProxy: true}}
	if got := sources(ctx, config.Docker{}); !reflect.DeepEqual(got, want) {
		t.Errorf("no socket: %+v, want %+v", got, want)
	}
}
