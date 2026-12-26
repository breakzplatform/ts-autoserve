package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/tailcfg"

	"github.com/breakzplatform/ts-autoserve/internal/daemon"
	"github.com/breakzplatform/ts-autoserve/internal/discover"
	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/tsserve"
)

// power is how many more changes a daemon makes before it dies. A dead one
// changes nothing, in its state file or in tailscaled, which to the next run is
// the same as having been killed between two changes.
type power struct{ left, spent int }

func (p *power) spend() bool {
	if p.left == 0 {
		return false
	}
	p.left--
	p.spent++
	return true
}

type mortalStore struct {
	*state.Store
	power *power
}

func (s mortalStore) Save(rec state.Record) error {
	if !s.power.spend() {
		return fmt.Errorf("the daemon is dead")
	}
	return s.Store.Save(rec)
}

// script is a source that reports the next set of ports on each call, and ends
// the run after the last.
type script struct {
	steps [][]int
	stop  func()
}

func (*script) Name() string { return "script" }

func (s *script) Listeners(ctx context.Context) ([]discover.Listener, error) {
	if len(s.steps) == 1 {
		s.stop()
	}
	step := s.steps[0]
	if len(s.steps) > 1 {
		s.steps = s.steps[1:]
	}
	return listening(step).Listeners(ctx)
}

const (
	everything = "mode: all\nport_range: [\"3000-9000\"]\nready_timeout: 0\ngrace: 1\n"
	shared     = everything + "funnel_ports: [\"8443\"]\nservices: {\"5173\": web, \"4000\": api}\n"
)

// machine is what the daemon runs on, again and again. Port 7000 and svc:hand
// are the user's.
type machine struct {
	*fakeTailscaled
	t    *testing.T
	dir  string
	pub  func() *tsserve.Client
	last string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	hand := &ipn.ServeConfig{
		TCP:         map[uint16]*ipn.TCPPortHandler{7000: {HTTPS: true}},
		Web:         map[ipn.HostPort]*ipn.WebServerConfig{hostPort(7000): {Handlers: map[string]*ipn.HTTPHandler{"/": {Proxy: "http://127.0.0.1:7000"}}}},
		AllowFunnel: map[ipn.HostPort]bool{hostPort(7000): true},
		Services: map[tailcfg.ServiceName]*ipn.ServiceConfig{"svc:hand": {
			TCP: map[uint16]*ipn.TCPPortHandler{443: {HTTPS: true}},
		}},
	}
	raw, err := json.Marshal(hand)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, fakeTailscaled: &fakeTailscaled{caps: funnelCaps, tags: []string{"tag:dev"}, serve: raw, adverts: []string{"svc:hand"}}}
	m.dir, _ = m.connect(t)
	m.pub = func() *tsserve.Client { return tsserve.NewAt(filepath.Join(m.dir, "tailscaled.sock")) }
	m.onWrite = m.checkRecorded
	return m
}

// checkRecorded fails the test if anything of the daemon's is up that its state
// file does not name: a crash right now would orphan it.
func (m *machine) checkRecorded() {
	rec, err := state.New(state.DefaultPath()).Load()
	if err != nil {
		m.t.Errorf("%s: state: %v", m.last, err)
		return
	}
	var sc ipn.ServeConfig
	if err := json.Unmarshal(m.serve, &sc); err != nil {
		m.t.Error(err)
		return
	}
	for port := range sc.TCP {
		if port != 7000 && !rec[int(port)].Mapping {
			m.t.Errorf("%s: port %d is up and not recorded: %+v", m.last, port, rec)
		}
	}
	for _, port := range []int{3000, 4000, 5173, 8443, 10000} {
		if sc.AllowFunnel[hostPort(port)] && !rec[port].Funnel {
			m.t.Errorf("%s: port %d is public and not recorded: %+v", m.last, port, rec)
		}
	}
	var named, advertised []string
	for _, g := range rec {
		for _, s := range g.Services {
			named = append(named, s.Name)
			if s.Advertised {
				advertised = append(advertised, s.Name)
			}
		}
	}
	for svc := range sc.Services {
		if svc != "svc:hand" && !slices.Contains(named, svc.String()) {
			m.t.Errorf("%s: %s is up and not recorded: %+v", m.last, svc, rec)
		}
	}
	for _, svc := range m.adverts {
		if svc != "svc:hand" && !slices.Contains(advertised, svc) {
			m.t.Errorf("%s: %s is advertised and not recorded: %+v", m.last, svc, rec)
		}
	}
}

// run is one life of the daemon, cut short after so many changes. It returns
// how many it made.
func (m *machine) run(name string, changes int, yaml string, steps ...[]int) int {
	m.t.Helper()
	m.last = fmt.Sprintf("%s, dead after %d changes", name, changes)
	p := &power{left: changes}
	m.mu.Lock()
	m.power = p
	m.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	pub, disk := m.pub(), state.New(state.DefaultPath())
	store := mortalStore{disk, p}
	d, err := prepareFrom(ctx, pub, disk, writeConfig(m.t, m.dir, yaml))
	if err != nil {
		daemon.Abandon(ctx, pub, store)
		return p.spent
	}
	d.Store = store
	d.Cfg.Interval = time.Millisecond
	d.Sources = []discover.Source{&script{steps: steps, stop: stop}}
	d.Run(ctx)
	return p.spent
}

const (
	immortal = math.MaxInt
	// A run that dies after this many changes has just put everything up: a
	// state file at startup, then a state file and the serve config for the
	// plain ports, then those and the prefs for the ports with services.
	allUp = 6
	// The same, when every port has a service.
	servicesUp = 4
)

func TestNothingIsOrphanedByACrash(t *testing.T) {
	all := []int{3000, 4000, 5173, 8443}
	later := append(slices.Clone(all), 10000)
	for _, next := range []struct {
		name, yaml string
		noFunnel   bool // the tailnet stopped allowing Funnel
		noTags     bool
	}{
		{name: "same config", yaml: shared},
		{name: "nothing shared any more", yaml: everything},
		{name: "services swapped", yaml: everything + "services: {\"5173\": api, \"4000\": web}\n"},
		{name: "service renamed and moved", yaml: everything + "services: {\"5173\": site, \"3000\": web}\n"},
		{name: "Funnel moved", yaml: everything + "funnel_ports: [\"10000\"]\n"},
		{name: "Funnel refused", yaml: shared, noFunnel: true},
		{name: "services refused", yaml: shared, noTags: true},
		{name: "config garbled", yaml: "funnel_ports: ["},
	} {
		t.Run(next.name, func(t *testing.T) {
			// life goes through three runs: one that publishes everything, one
			// under the next config, and one that finds every server gone.
			life := func(first, second int) (int, int) {
				m := newMachine(t)
				user := m.config(t)
				a := m.run("first run", first, shared, all, all, []int{3000, 5173}, []int{3000, 5173})
				if sc := m.config(t); first == allUp && (!sc.AllowFunnel[hostPort(8443)] || len(sc.Services) != 3 || len(m.adverts) != 3) {
					t.Fatalf("not everything is up: %+v, advertised %v", sc, m.adverts)
				}
				m.mu.Lock()
				if next.noFunnel {
					m.caps = nil
				}
				if next.noTags {
					m.tags = nil
				}
				m.mu.Unlock()
				b := m.run("second run", second, next.yaml, later, later, []int{3000}, []int{3000})
				m.run("last run", immortal, everything, nil, nil)
				if got := m.config(t); !reflect.DeepEqual(got, user) {
					t.Errorf("dead after %d and %d changes: left %+v", first, second, got)
				}
				if !reflect.DeepEqual(m.adverts, []string{"svc:hand"}) {
					t.Errorf("dead after %d and %d changes: advertised %v", first, second, m.adverts)
				}
				return a, b
			}
			total, _ := life(immortal, immortal)
			for k := range total {
				life(k, immortal)
			}
			_, total = life(allUp, immortal)
			if total < 2 {
				t.Fatalf("the second run made %d changes; it found nothing to do", total)
			}
			for k := range total {
				life(allUp, k)
			}
		})
	}
}

var shares = []int{5173, 8443}

func TestRefusedStartTakesDownTheLastRun(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		caps []string
		tags []string
	}{
		"Funnel no longer allowed": {yaml: shared, tags: []string{"tag:dev"}},
		"node no longer tagged":    {yaml: shared, caps: funnelCaps},
		"config garbled":           {yaml: "funnel_ports: [", caps: funnelCaps, tags: []string{"tag:dev"}},
		"negative interval":        {yaml: shared + "interval: -1s\n", caps: funnelCaps, tags: []string{"tag:dev"}},
		"config value invalid":     {yaml: "mode: nonsense\n", caps: funnelCaps, tags: []string{"tag:dev"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			user := m.config(t)
			m.run("first run", allUp, shared, shares, shares, shares)
			if sc := m.config(t); !sc.AllowFunnel[hostPort(8443)] || sc.Services["svc:web"] == nil {
				t.Fatalf("nothing to clean up: %+v", sc)
			}
			m.caps, m.tags, m.power = tc.caps, tc.tags, nil
			path := writeConfig(t, m.dir, tc.yaml)

			if err := start(context.Background(), m.pub(), path, "", true, true); err == nil {
				t.Fatal("dry run started")
			}
			if sc := m.config(t); !sc.AllowFunnel[hostPort(8443)] {
				t.Fatal("a dry run cleaned up")
			}
			if err := start(context.Background(), m.pub(), path, "", true, false); err == nil {
				t.Fatal("started")
			}
			if got := m.config(t); !reflect.DeepEqual(got, user) || len(m.adverts) != 1 {
				t.Fatalf("left %+v, advertised %v", got, m.adverts)
			}
		})
	}
}

func TestRefusedStartWithAnUnreadableStateClosesEveryFunnel(t *testing.T) {
	m := newMachine(t)
	m.onWrite = nil
	if err := state.New(state.DefaultPath()).Save(nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state.DefaultPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := start(context.Background(), m.pub(), writeConfig(t, m.dir, "mode: nonsense\n"), "", true, false); err == nil {
		t.Fatal("started")
	}
	if sc := m.config(t); len(sc.AllowFunnel) != 0 || sc.TCP[7000] == nil {
		t.Fatalf("left %+v, want Funnel off and the mapping kept", sc)
	}
}

func TestSecondInstanceTouchesNothing(t *testing.T) {
	m := newMachine(t)
	m.run("first run", allUp, shared, shares, shares, shares)
	m.power = nil
	running := state.New(state.DefaultPath())
	if err := running.Lock(); err != nil {
		t.Fatal(err)
	}
	before := m.config(t)
	if err := start(context.Background(), m.pub(), writeConfig(t, m.dir, "mode: nonsense\n"), "", true, false); err == nil {
		t.Fatal("started")
	}
	if got := m.config(t); !reflect.DeepEqual(got, before) {
		t.Fatalf("a second instance with a broken config changed %+v to %+v", before, got)
	}
	_ = running.Path // keeps the lock's file reachable until here
}

// tamper changes the serve config and the prefs the way the user would.
func (m *machine) tamper(change func(*ipn.ServeConfig)) {
	m.t.Helper()
	sc := m.config(m.t)
	change(&sc)
	raw, err := json.Marshal(sc)
	if err != nil {
		m.t.Fatal(err)
	}
	m.mu.Lock()
	m.serve = raw
	m.mu.Unlock()
}

func TestServicesOnTwoPortsCanSwapNames(t *testing.T) {
	m := newMachine(t)
	both := []int{4000, 5173}
	m.run("first run", servicesUp, shared, both, both, both)
	swapped := false
	m.onWrite = func() {
		m.checkRecorded()
		var sc ipn.ServeConfig
		if err := json.Unmarshal(m.serve, &sc); err != nil {
			t.Error(err)
		}
		api, _ := json.Marshal(sc.Services["svc:api"])
		web, _ := json.Marshal(sc.Services["svc:web"])
		swapped = swapped || strings.Contains(string(api), "127.0.0.1:5173") && strings.Contains(string(web), "127.0.0.1:4000") &&
			slices.Contains(m.adverts, "svc:api") && slices.Contains(m.adverts, "svc:web")
	}
	m.run("second run", immortal, everything+"services: {\"5173\": api, \"4000\": web}\n", both, both, both)
	if !swapped {
		t.Fatal("the services never came up on each other's port")
	}
}

func TestFunnelOpenedByHandDoesNotHideOurService(t *testing.T) {
	m := newMachine(t)
	web := []int{5173}
	m.run("first run", servicesUp, shared, web, web, web)
	m.tamper(func(sc *ipn.ServeConfig) { sc.AllowFunnel[hostPort(5173)] = true })
	m.onWrite = nil // the Funnel on 5173 is not the daemon's to record
	m.run("second run", immortal, shared, web, web, web)
	m.run("last run", immortal, everything, web, web, web)
	sc := m.config(t)
	if !sc.AllowFunnel[hostPort(5173)] || sc.TCP[5173] == nil {
		t.Errorf("the mapping the user opened is gone: %+v", sc)
	}
	if sc.Services["svc:web"] != nil || slices.Contains(m.adverts, "svc:web") {
		t.Errorf("svc:web left up: advertised %v", m.adverts)
	}
}

func TestServiceTheUserAdvertisesLaterStaysAdvertised(t *testing.T) {
	m := newMachine(t)
	web := []int{5173}
	m.run("first run", servicesUp, shared, web, web, web)
	moved := everything + "services: {\"3000\": web}\n"
	m.run("moved, new port down", immortal, moved, web, web, web)
	if slices.Contains(m.adverts, "svc:web") {
		t.Fatalf("still advertised: %v", m.adverts)
	}
	served := false
	m.onWrite = func() { served = served || strings.Contains(string(m.serve), "svc:web") }
	m.adverts = append(m.adverts, "svc:web") // by hand
	m.run("new port up, then gone", immortal, moved, []int{3000}, []int{3000}, nil, nil)
	if !served {
		t.Fatal("svc:web never came up on its new port")
	}
	if !slices.Contains(m.adverts, "svc:web") {
		t.Fatal("took back an advertisement the user made")
	}
}

func TestStartupThatFailsHalfwayTakesDownTheLastRun(t *testing.T) {
	m := newMachine(t)
	user := m.config(t)
	m.run("first run", allUp, shared, shares, shares, shares)
	m.power = nil
	m.readsFail = 1
	if err := start(context.Background(), m.pub(), writeConfig(t, m.dir, shared), "", false, false); err == nil {
		t.Fatal("started")
	}
	if got := m.config(t); !reflect.DeepEqual(got, user) || len(m.adverts) != 1 {
		t.Fatalf("left %+v, advertised %v", got, m.adverts)
	}
}

func TestStateIsLookedForWhereTheEnvFilePutsIt(t *testing.T) {
	m := newMachine(t)
	m.onWrite = nil
	elsewhere := filepath.Join(m.dir, "elsewhere")
	env := filepath.Join(m.dir, "env")
	if err := os.WriteFile(env, []byte("XDG_STATE_HOME="+elsewhere+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	os.Unsetenv("XDG_STATE_HOME")
	t.Setenv("HOME", m.dir)
	if err := start(context.Background(), m.pub(), writeConfig(t, m.dir, "env_file: "+env+"\nport_range: [\"1\"]\nmode: dev\ndev_ports: [\"1\"]\n"), "", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "ts-autoserve", "published.json")); err != nil {
		t.Fatal(err)
	}
}

func TestRefusedStartLooksForTheStateWhereTheEnvFilePutsIt(t *testing.T) {
	m := newMachine(t)
	user := m.config(t)
	m.run("first run", allUp, shared, shares, shares, shares)
	m.power, m.onWrite = nil, nil
	env := filepath.Join(m.dir, "env")
	if err := os.WriteFile(env, []byte("XDG_STATE_HOME="+os.Getenv("XDG_STATE_HOME")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	os.Unsetenv("XDG_STATE_HOME")
	t.Setenv("HOME", filepath.Join(m.dir, "home"))
	conflict := "env_file: " + env + "\nfunnel_ports: [\"8443\"]\nexclude_ports: [\"8443\"]\n"
	if err := start(context.Background(), m.pub(), writeConfig(t, m.dir, conflict), "", false, false); err == nil {
		t.Fatal("started")
	}
	if got := m.config(t); !reflect.DeepEqual(got, user) {
		t.Fatalf("left %+v", got)
	}
}

func TestRefusedStartLeavesAFunnelTheUserOpened(t *testing.T) {
	m := newMachine(t)
	web := []int{5173}
	m.run("first run", servicesUp, shared, web, web, web)
	m.power, m.onWrite = nil, nil
	m.tamper(func(sc *ipn.ServeConfig) { sc.AllowFunnel[hostPort(5173)] = true })
	if err := start(context.Background(), m.pub(), writeConfig(t, m.dir, "mode: nonsense\n"), "", false, false); err == nil {
		t.Fatal("started")
	}
	sc := m.config(t)
	if !sc.AllowFunnel[hostPort(5173)] || sc.TCP[5173] == nil {
		t.Errorf("the mapping the user opened is gone: %+v", sc)
	}
	if sc.Services["svc:web"] != nil {
		t.Error("svc:web left up")
	}
}
