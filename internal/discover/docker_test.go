package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEngine is a Docker Engine API on a unix socket: a container list the
// test can change, and an events stream the test feeds.
type fakeEngine struct {
	t      *testing.T
	socket string

	mu        sync.Mutex
	list      []byte
	lists     int  // GET /containers/json calls
	noEvents  bool // answer /events with a 500, as an engine that refuses it
	events    chan string
	connected chan struct{} // one value per /events connection
}

func newFakeEngine(t *testing.T, list []byte) *fakeEngine {
	t.Helper()
	// Unix socket paths are short (108 bytes); t.TempDir can exceed that.
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeEngine{
		t:         t,
		socket:    filepath.Join(dir, "docker.sock"),
		list:      list,
		events:    make(chan string),
		connected: make(chan struct{}, 8),
	}
	ln, err := net.Listen("unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return f
}

func (f *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_ping":
		fmt.Fprint(w, "OK")
	case "/containers/json":
		f.mu.Lock()
		f.lists++
		body := f.list
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	case "/events":
		f.mu.Lock()
		refuse := f.noEvents
		f.mu.Unlock()
		if refuse {
			http.Error(w, `{"message":"no events here"}`, http.StatusInternalServerError)
			return
		}
		var filters struct{ Type, Event []string }
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil || len(filters.Type) != 1 || filters.Type[0] != "container" {
			f.t.Errorf("events filters = %q", r.URL.Query().Get("filters"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		f.connected <- struct{}{}
		for {
			select {
			case <-r.Context().Done():
				return
			case ev, ok := <-f.events:
				if !ok {
					return
				}
				fmt.Fprintln(w, ev)
				w.(http.Flusher).Flush()
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeEngine) listCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

func (f *fakeEngine) setList(body string) {
	f.mu.Lock()
	f.list = []byte(body)
	f.mu.Unlock()
}

func dockerFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "docker", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// dockerSummary renders listeners as "port:name" in port order, with "!" for
// a skipped port.
func dockerSummary(ls []Listener) string {
	var parts []string
	for _, l := range sortByPort(ls) {
		s := fmt.Sprintf("%d:%s", l.Port, l.Proc)
		if l.Skip {
			s += "!"
		}
		if l.Source != "docker" || l.Label != l.Proc || l.PID != 0 {
			s += fmt.Sprintf("(source %q label %q pid %d)", l.Source, l.Label, l.PID)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func sortByPort(ls []Listener) []Listener {
	out := append([]Listener(nil), ls...)
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// containers.json is a real /containers/json answer from Docker Engine 29.8
// (API 1.56) for:
//
//	docker run -d --name web -p 3000:80 -p 127.0.0.1:5173:5173 -p 8000-8002:8000-8002 alpine sleep 3600
//	docker run -d --name skipme -l ts-autoserve.skip=true -p 3001:80 alpine sleep 3600
//	docker run -d --name hostnet --network host alpine sleep 3600
//	docker run -d --name lan -p 172.17.0.1:3002:80 -p 3003:53/udp alpine sleep 3600
func TestDockerListenersFromARealList(t *testing.T) {
	eng := newFakeEngine(t, dockerFixture(t, "containers.json"))
	ls, err := NewDocker(eng.socket).Listeners(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The range is three ports; 127.0.0.1 counts; skipme is claimed but
	// skipped; the bridge-address bind and the UDP port are left out, and the
	// host-network container publishes nothing through Docker.
	want := "3000:web 3001:skipme! 5173:web 8000:web 8001:web 8002:web"
	if got := dockerSummary(ls); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestDockerBindRules(t *testing.T) {
	list := `[
	  {"Names":["/both"],"State":"running","HostConfig":{"NetworkMode":"bridge"},"Ports":[
	    {"IP":"0.0.0.0","PrivatePort":80,"PublicPort":3000,"Type":"tcp"},
	    {"IP":"::","PrivatePort":80,"PublicPort":3000,"Type":"tcp"}]},
	  {"Names":["/v6loop"],"State":"running","HostConfig":{"NetworkMode":"bridge"},"Ports":[
	    {"IP":"::1","PrivatePort":80,"PublicPort":4000,"Type":"tcp"}]},
	  {"Names":["/lan"],"State":"running","HostConfig":{"NetworkMode":"bridge"},"Ports":[
	    {"IP":"192.168.1.20","PrivatePort":80,"PublicPort":5000,"Type":"tcp"},
	    {"IP":"fd7a:115c:a1e0::1","PrivatePort":80,"PublicPort":5001,"Type":"tcp"}]},
	  {"Names":["/exposed"],"State":"running","HostConfig":{"NetworkMode":"bridge"},"Ports":[
	    {"PrivatePort":80,"Type":"tcp"}]},
	  {"Names":["/noaddr"],"State":"running","HostConfig":{"NetworkMode":"bridge"},"Ports":[
	    {"PrivatePort":80,"PublicPort":6000,"Type":"tcp"}]},
	  {"Names":["/paused"],"State":"paused","HostConfig":{"NetworkMode":"bridge"},"Ports":[
	    {"IP":"0.0.0.0","PrivatePort":80,"PublicPort":7000,"Type":"tcp"}]}
	]`
	eng := newFakeEngine(t, []byte(list))
	ls, err := NewDocker(eng.socket).Listeners(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// One listener for the port listed twice (IPv4 and IPv6); no address counts;
	// IPv6 loopback, LAN and tailnet addresses, an exposed-only port and a paused
	// container do not.
	want := "3000:both 6000:noaddr"
	if got := dockerSummary(ls); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestDockerSkipLabel(t *testing.T) {
	for value, skip := range map[string]bool{
		"true": true, "1": true, "TRUE": true, "yes": true, "on": true, "Y": true,
		"": true, "nope": true, // uncertain: whoever set the label wanted something
		"false": false, "0": false, "no": false, "off": false, "FALSE": false, " off ": false,
	} {
		c := container{
			Names: []string{"/app"}, State: "running",
			Labels: map[string]string{SkipLabel: value},
			Ports:  []containerPort{{IP: "0.0.0.0", PrivatePort: 80, PublicPort: 3000, Type: "tcp"}},
		}
		ls := containerListeners([]container{c})
		if len(ls) != 1 || ls[0].Skip != skip {
			t.Errorf("label %q: got %+v, want one listener with Skip %v", value, ls, skip)
		}
	}
	unlabelled := container{Names: []string{"/app"}, State: "running",
		Ports: []containerPort{{IP: "0.0.0.0", PublicPort: 3000, Type: "tcp"}}}
	if ls := containerListeners([]container{unlabelled}); len(ls) != 1 || ls[0].Skip {
		t.Errorf("no label: got %+v, want it not skipped", ls)
	}
}

func TestDockerSkipWinsWhenContainersShareAPort(t *testing.T) {
	// Two containers on one port, on different loopback addresses. Serve reaches
	// the one on 127.0.0.1, so a skipped one there must keep the port off.
	quiet := container{Names: []string{"/quiet"}, State: "running", Labels: map[string]string{SkipLabel: "true"},
		Ports: []containerPort{{IP: "127.0.0.1", PublicPort: 3000, Type: "tcp"}}}
	app := container{Names: []string{"/app"}, State: "running",
		Ports: []containerPort{{IP: "::1", PublicPort: 3000, Type: "tcp"}}}
	for _, cs := range [][]container{{quiet, app}, {app, quiet}} {
		ls := containerListeners(cs)
		if len(ls) != 1 || !ls[0].Skip {
			t.Errorf("%+v: want one listener, skipped", ls)
		}
	}
}

func TestContainerNameIgnoresLinkAliases(t *testing.T) {
	c := container{Names: []string{"/proxy/backend", "/backend"}}
	if got := containerName(c); got != "backend" {
		t.Errorf("containerName = %q, want backend", got)
	}
}

func TestDockerAPIErrors(t *testing.T) {
	eng := newFakeEngine(t, []byte("not json"))
	if _, err := NewDocker(eng.socket).Listeners(context.Background()); err == nil {
		t.Error("Listeners accepted a broken answer")
	}
	missing := filepath.Join(t.TempDir(), "nothing.sock")
	d := NewDocker(missing)
	if _, err := d.Listeners(context.Background()); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("Listeners with no engine: err = %v, want one naming the socket", err)
	}
	if err := d.Ping(context.Background()); err == nil {
		t.Error("Ping with no engine succeeded")
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestDockerWatchAnswersFromTheLastListUntilAnEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng := newFakeEngine(t, dockerFixture(t, "containers.json"))
	d := NewDocker(eng.socket)
	changed := d.Watch(ctx)
	waitFor(t, eng.connected, "the events stream")
	waitFor(t, changed, "the signal on connecting")

	for range 3 {
		if _, err := d.Listeners(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := eng.listCalls(); n != 1 {
		t.Fatalf("listed containers %d times while watching, want 1", n)
	}

	// A container stops: the engine says so, the daemon is woken, and the
	// next answer is a fresh list.
	eng.setList(`[]`)
	eng.events <- string(dockerFixture(t, "event-start.json"))
	waitFor(t, changed, "the signal for an event")
	ls, err := d.Listeners(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 0 || eng.listCalls() != 2 {
		t.Fatalf("after an event: %d listeners, %d lists; want 0 and 2", len(ls), eng.listCalls())
	}
}

func TestDockerListsEveryTimeWithoutEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng := newFakeEngine(t, dockerFixture(t, "containers.json"))
	eng.noEvents = true
	d := NewDocker(eng.socket)
	d.Watch(ctx)
	for range 3 {
		if _, err := d.Listeners(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := eng.listCalls(); n != 3 {
		t.Fatalf("listed containers %d times, want 3: without events, every call asks", n)
	}
}

// A dockerd wedged with its events stream open sends nothing, which looks just
// like nothing happening. The cache only lasts so long on that word.
func TestDockerCacheGoesStaleWithoutEvents(t *testing.T) {
	eng := newFakeEngine(t, []byte(`[{"Names":["/web"],"State":"running","Ports":[{"IP":"0.0.0.0","PublicPort":3000,"Type":"tcp"}]}]`))
	d := NewDocker(eng.socket)
	now := time.Unix(1_000_000, 0)
	var clock sync.Mutex
	d.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return now
	}
	advance := func(by time.Duration) {
		clock.Lock()
		now = now.Add(by)
		clock.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed := d.Watch(ctx)
	waitFor(t, eng.connected, "the events stream")
	waitFor(t, changed, "the first wake-up")
	if _, err := d.Listeners(ctx); err != nil {
		t.Fatal(err)
	}
	lists := eng.listCalls()

	advance(cacheMaxAge - time.Second)
	if _, err := d.Listeners(ctx); err != nil {
		t.Fatal(err)
	}
	if got := eng.listCalls(); got != lists {
		t.Fatalf("listed %d more times before the cache aged out", got-lists)
	}

	advance(2 * time.Second)
	eng.setList(`{"message":"not json a list can be read from`)
	if _, err := d.Listeners(ctx); err == nil {
		t.Fatal("answered from a stale cache instead of asking the engine")
	}
	if got := eng.listCalls(); got != lists+1 {
		t.Fatalf("listed %d more times, want 1", got-lists)
	}
}

func TestDockerFallsBackToListingWhenTheStreamDrops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng := newFakeEngine(t, dockerFixture(t, "containers.json"))
	d := NewDocker(eng.socket)
	changed := d.Watch(ctx)
	waitFor(t, eng.connected, "the events stream")
	waitFor(t, changed, "the signal on connecting")
	if _, err := d.Listeners(ctx); err != nil {
		t.Fatal(err)
	}

	// The engine ends the stream (it restarted, say) and refuses a new one.
	eng.mu.Lock()
	eng.noEvents = true
	eng.mu.Unlock()
	close(eng.events)
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		watching := d.watching
		d.mu.Unlock()
		if !watching {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still watching after the stream closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := eng.listCalls()
	for range 2 {
		if _, err := d.Listeners(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := eng.listCalls() - before; n != 2 {
		t.Fatalf("listed %d times after the stream dropped, want 2", n)
	}
}

func TestDockerSocketSearch(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "docker.sock")
	if err := os.WriteFile(present, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	absent := filepath.Join(dir, "absent.sock")
	for _, tc := range []struct {
		name, configured, dockerHost string
		candidates                   []string
		want                         string
	}{
		{"configured wins", "/run/user/1000/docker.sock", "unix:///elsewhere.sock", []string{present}, "/run/user/1000/docker.sock"},
		{"configured as a URL", "unix:///run/docker.sock", "", nil, "/run/docker.sock"},
		{"DOCKER_HOST unix", "", "unix:///home/example/.docker/run/docker.sock", []string{present}, "/home/example/.docker/run/docker.sock"},
		{"DOCKER_HOST remote", "", "tcp://example-host:2375", []string{present}, ""},
		{"first that exists", "", "", []string{absent, present}, present},
		{"none", "", "", []string{absent}, ""},
	} {
		if got := dockerSocket(tc.configured, tc.dockerHost, tc.candidates); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
