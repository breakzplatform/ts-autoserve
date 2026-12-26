package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/breakzplatform/ts-autoserve/internal/config"
	"github.com/breakzplatform/ts-autoserve/internal/discover"
	"github.com/breakzplatform/ts-autoserve/internal/notify"
	"github.com/breakzplatform/ts-autoserve/internal/portset"
	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/tsserve"
)

type fakePub struct {
	published    map[int]bool
	public       map[int]bool // open to the internet, as AllowFunnel would say
	funnel       map[int]bool // the ports the real client is told to open
	publishes    []int
	withdraws    []int
	failPort     int   // Publish fails having written nothing
	partial      bool  // Publish writes the mapping, then fails: a failed advertise
	withdrawErr  error // Release fails having written nothing
	onPublish    func([]int)
	closed       []int
	funnelledErr error
	calls        int // Publish calls, to prove a batch is one round trip
}

func newFakePub() *fakePub {
	return &fakePub{published: map[int]bool{}, public: map[int]bool{}}
}

func (f *fakePub) write(plan state.Record) {
	for _, port := range slices.Sorted(maps.Keys(plan)) {
		f.published[port] = true
		f.publishes = append(f.publishes, port)
		if plan[port].Funnel {
			f.public[port] = true
		} else {
			delete(f.public, port)
		}
	}
}

func (f *fakePub) Plan(_ context.Context, ports []int, _ state.Record) (state.Record, error) {
	rec := state.Record{}
	for _, port := range ports {
		rec[port] = state.Grant{Mapping: true, Funnel: f.funnel[port]}
	}
	return rec, nil
}

func (f *fakePub) Publish(_ context.Context, plan state.Record) error {
	f.calls++
	if f.onPublish != nil {
		f.onPublish(slices.Sorted(maps.Keys(plan)))
	}
	if _, ok := plan[f.failPort]; ok {
		return fmt.Errorf("boom")
	}
	f.write(plan)
	if f.partial {
		return fmt.Errorf("advertise services: boom")
	}
	return nil
}

func (f *fakePub) Release(_ context.Context, rec state.Record) error {
	if f.withdrawErr != nil {
		return f.withdrawErr
	}
	for _, port := range slices.Sorted(maps.Keys(rec)) {
		if rec[port].Funnel || rec[port].Mapping {
			delete(f.public, port)
		}
		if rec[port].Mapping {
			delete(f.published, port)
			f.withdraws = append(f.withdraws, port)
		} else if rec[port].Funnel {
			f.closed = append(f.closed, port)
		}
	}
	return nil
}

func (f *fakePub) Funnelled(context.Context) (map[int]bool, error) {
	if f.funnelledErr != nil {
		return nil, f.funnelledErr
	}
	out := map[int]bool{}
	for p := range f.public {
		out[p] = true
	}
	return out, nil
}

func (f *fakePub) Published(context.Context) (map[int]bool, error) {
	out := map[int]bool{}
	for p := range f.published {
		out[p] = true
	}
	return out, nil
}

func (f *fakePub) URL(_ context.Context, port int) (string, error) {
	return fmt.Sprintf("https://node.example.ts.net:%d/", port), nil
}

// fakeStore stands in for the state file: what the last run published.
type fakeStore struct {
	ports []int        // recorded as plain mappings, besides rec
	rec   state.Record // the last record written
	saved []int        // its ports
	saves int
	err   error
	// saveErr fails every write, leaving the file as it was.
	saveErr error
}

func (f *fakeStore) Load() (state.Record, error) {
	if f.err != nil {
		return nil, f.err
	}
	rec := state.Record{}
	for _, port := range f.ports {
		rec[port] = state.Grant{Mapping: true}
	}
	maps.Copy(rec, f.rec)
	return rec, nil
}

func (f *fakeStore) Save(rec state.Record) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.ports, f.rec = nil, rec
	f.saved = slices.Sorted(maps.Keys(rec))
	f.saves++
	return nil
}

type fakeSource struct{ ports []int }

func (fakeSource) Name() string { return "fake" }

func (f *fakeSource) Listeners(context.Context) ([]discover.Listener, error) {
	out := make([]discover.Listener, 0, len(f.ports))
	for _, p := range f.ports {
		out = append(out, discover.Listener{Port: p, PID: 0, Proc: "test", Source: "fake"})
	}
	return out, nil
}

type recorder struct{ events []notify.Event }

func (r *recorder) Notify(_ context.Context, ev notify.Event) error {
	r.events = append(r.events, ev)
	return nil
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load("testdata-does-not-exist.yaml")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Mode = config.ModeDev
	return cfg
}

func TestPublishesDevPortAndWithdrawsAfterGrace(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	rec := &recorder{}
	d := New(cfg, []discover.Source{src}, pub, []notify.Notifier{rec})

	// First pass adopts what is already running: published, announced as one
	// startup summary rather than a per-port message.
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.published[3000] {
		t.Fatalf("port 3000 not published")
	}
	if len(rec.events) != 1 || rec.events[0].Kind != "start" {
		t.Fatalf("events = %+v, want one start event", rec.events)
	}

	// A second server appears: that one is announced.
	src.ports = []int{3000, 8080}
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := rec.events[len(rec.events)-1]; got.Kind != "up" || got.Port != 8080 {
		t.Fatalf("last event = %+v, want up on 8080", got)
	}

	// It goes away: nothing happens until grace polls have passed.
	src.ports = []int{3000}
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.published[8080] {
		t.Fatalf("port 8080 withdrawn before grace elapsed")
	}
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[8080] {
		t.Fatalf("port 8080 still published after grace elapsed")
	}
}

func TestExcludedPortIsNeverPublished(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAll
	src := &fakeSource{ports: []int{9222, 3000}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[9222] {
		t.Errorf("excluded port 9222 was published")
	}
	if !pub.published[3000] {
		t.Errorf("port 3000 was not published")
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.DryRun = true

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(pub.publishes) != 0 {
		t.Errorf("dry run published %v", pub.publishes)
	}
}

func TestFailedPublishIsRetriedNextPoll(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*fakePub, bool)
	}{
		{"writes nothing", func(p *fakePub, on bool) {
			p.failPort = 0
			if on {
				p.failPort = 8443
			}
		}},
		{"writes the mapping", func(p *fakePub, on bool) { p.partial = on }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig(t)
			cfg.Funnel = map[int]bool{8443: true}
			src := &fakeSource{ports: []int{8443}}
			pub := newFakePub()
			pub.funnel = cfg.Funnel
			tc.fail(pub, true)
			store := &fakeStore{}
			d := New(cfg, []discover.Source{src}, pub, nil)
			d.Store = store

			if err := d.Poll(ctx); err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if pub.public[8443] {
				t.Fatal("a failed publish left the port public")
			}
			tc.fail(pub, false)
			if err := d.Poll(ctx); err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if !pub.published[8443] || d.owned[8443] == nil {
				t.Fatalf("not owned after the failure cleared: published %v, owned %v", pub.published, d.owned)
			}

			// It is the daemon's now, so it goes when the server does.
			src.ports = nil
			for range cfg.Grace + 1 {
				if err := d.Poll(ctx); err != nil {
					t.Fatalf("Poll: %v", err)
				}
			}
			if pub.published[8443] || pub.public[8443] {
				t.Error("still published after its server stopped")
			}
		})
	}
}

// A publish that wrote the mapping and failed, and whose rollback failed too,
// leaves a public port behind that only this daemon knows about.
func TestPartialPublishIsRolledBackOnceWithdrawWorks(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	src := &fakeSource{ports: []int{8443}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	pub.partial = true
	pub.withdrawErr = fmt.Errorf("tailscaled busy")
	store := &fakeStore{}
	rec := &recorder{}
	d := New(cfg, []discover.Source{src}, pub, []notify.Notifier{rec})
	d.Store = store

	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.public[8443] {
		t.Fatal("test setup: the partial publish should have written the mapping")
	}
	if len(store.saved) != 1 || store.saved[0] != 8443 {
		t.Fatalf("state = %v, want 8443 recorded while it may be up", store.saved)
	}

	// The server stops while the rollback keeps failing, then it works.
	src.ports = nil
	for range cfg.Grace + 2 {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if !pub.public[8443] {
		t.Fatal("test setup: withdraw should still be failing")
	}
	pub.withdrawErr = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[8443] || pub.public[8443] {
		t.Fatal("still public once withdraw worked")
	}
	if len(store.saved) != 0 {
		t.Errorf("state = %v, want empty", store.saved)
	}
	for _, ev := range rec.events {
		if ev.Port == 8443 {
			t.Errorf("announced %+v for a port that never went up", ev)
		}
	}
}

func TestPartialPublishIsCleanedUpAfterARestart(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	src := &fakeSource{ports: []int{8443}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	pub.partial = true
	pub.withdrawErr = fmt.Errorf("tailscaled busy")
	store := &fakeStore{}
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = store
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	// The daemon dies. The owner stops the server, takes the port off
	// funnel_ports and starts it again.
	pub.partial, pub.withdrawErr = false, nil
	src.ports = nil
	cfg.Funnel = nil
	pub.funnel = nil
	next := New(cfg, []discover.Source{src}, pub, nil)
	next.Store = store
	if err := next.reclaim(ctx); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if pub.published[8443] || pub.public[8443] {
		t.Fatal("8443 stayed public after its server stopped and a restart")
	}
}

func TestPortIsRecordedBeforeItIsPublished(t *testing.T) {
	store := &fakeStore{}
	pub := newFakePub()
	pub.onPublish = func([]int) {
		if len(store.saved) != 1 || store.saved[0] != 3000 {
			t.Errorf("state at publish time = %v, want 3000 already recorded", store.saved)
		}
	}
	d := New(testConfig(t), []discover.Source{&fakeSource{ports: []int{3000}}}, pub, nil)
	d.Store = store
	if err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !pub.published[3000] {
		t.Fatal("not published")
	}
}

// The daemon dies right after writing the mapping, before anything it would
// write afterwards reaches the disk. The next run still knows the port is its.
func TestKilledAfterPublishIsCleanedUpByTheNextRun(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	src := &fakeSource{ports: []int{8443}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	store := &fakeStore{}
	pub.onPublish = func([]int) { store.saveErr = fmt.Errorf("killed") }
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = store
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] {
		t.Fatal("test setup: 8443 should be public")
	}

	store.saveErr = nil
	pub.onPublish = nil
	cfg.Funnel, pub.funnel = nil, nil
	src.ports = nil
	next := New(cfg, []discover.Source{src}, pub, nil)
	next.Store = store
	if err := next.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[8443] || pub.public[8443] {
		t.Fatal("8443 outlived the run that published it")
	}
}

func TestPortIsNotPublishedWhileStateCannotBeWritten(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	store := &fakeStore{saveErr: fmt.Errorf("disk full")}
	d := New(testConfig(t), []discover.Source{src}, pub, nil)
	d.Store = store
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.published) != 0 {
		t.Fatalf("published %v with no record a later run could clean up from", pub.published)
	}
	store.saveErr = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.published[3000] {
		t.Fatal("not published once the state file could be written")
	}
}

func TestStateIsRewrittenAfterAFailedWrite(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	store := &fakeStore{}
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = store
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	src.ports = nil
	store.saveErr = fmt.Errorf("disk full")
	for range cfg.Grace + 1 {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	store.saveErr = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 0 {
		t.Fatalf("state = %v, want empty once it can be written", store.saved)
	}
}

func TestFailedStaleWithdrawIsNotForgotten(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{}
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true
	pub.withdrawErr = fmt.Errorf("tailscaled busy")
	store := &fakeStore{rec: state.Record{8443: {Mapping: true, Funnel: true}}}
	d := New(testConfig(t), []discover.Source{src}, pub, nil)
	d.Store = store
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 1 || store.saved[0] != 8443 {
		t.Fatalf("state = %v, want 8443 kept while it is still up", store.saved)
	}
	pub.withdrawErr = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[8443] || pub.public[8443] {
		t.Fatal("the failed withdraw was not tried again")
	}
	if len(store.saved) != 0 {
		t.Errorf("state = %v, want empty", store.saved)
	}
}

func TestFailedRefreshDoesNotLeaveTheOldFunnelFlag(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Mode = config.ModeAll
	cfg.Range, _ = portset.Parse([]string{"8443"})
	src := &fakeSource{ports: []int{8443}}
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true // funnel_ports no longer lists it
	pub.failPort = 8443
	pub.withdrawErr = fmt.Errorf("tailscaled busy")
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{8443: {Mapping: true, Funnel: true}}}
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] {
		t.Fatal("test setup: every write should still be failing")
	}
	pub.failPort, pub.withdrawErr = 0, nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.public[8443] {
		t.Fatal("the failed refresh was never retried: still public")
	}
	if !pub.published[8443] {
		t.Error("a wanted port should be back on the tailnet")
	}
}

func TestReclaimDropsOurStaleMappingsAndReAdoptsOurLiveOnes(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	pub.published[3000] = true // still listening: ours to re-adopt
	pub.published[4444] = true // gone: stale from an earlier run
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{ports: []int{3000, 4444}}

	if err := d.reclaim(context.Background()); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if !pub.published[3000] {
		t.Errorf("live port 3000 was withdrawn")
	}
	if d.owned[3000] == nil {
		t.Errorf("live port 3000 was not re-adopted")
	}
	if pub.published[4444] {
		t.Errorf("stale port 4444 survived reclaim")
	}
}

func TestReclaimKeepsAPersistentMappingWhoseServerIsDown(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: nil} // nothing is listening: fresh boot
	pub := newFakePub()
	pub.published[8000] = true // `tailscale serve 8000`, set up to live there
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{} // this daemon published nothing last run

	if err := d.reclaim(context.Background()); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if !pub.published[8000] {
		t.Fatalf("deleted a mapping the daemon never made")
	}

	// And it stays out of reach once the user's server does come up.
	src.ports = []int{8000}
	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(pub.publishes) != 0 {
		t.Errorf("published over it once its server appeared: %v", pub.publishes)
	}
}

func TestReAdoptedPortIsWithdrawnWhenItsServerStops(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	pub.published[3000] = true
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{ports: []int{3000}}

	if err := d.reclaim(ctx); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	src.ports = nil
	for i := 0; i < cfg.Grace+1; i++ {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if pub.published[3000] {
		t.Errorf("a mapping this daemon owns outlived its server")
	}
}

func TestReclaimDropsOurMappingForAPortNowExcluded(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAll
	src := &fakeSource{ports: []int{9222}} // listening, but excluded by config
	pub := newFakePub()
	pub.published[9222] = true
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{ports: []int{9222}}

	if err := d.reclaim(context.Background()); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if pub.published[9222] {
		t.Errorf("an exclusion added since the last run was not applied")
	}
}

func TestUnreadableStateWithdrawsNothing(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: nil}
	pub := newFakePub()
	pub.published[3000] = true
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{err: fmt.Errorf("corrupt")}

	if err := d.reclaim(context.Background()); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if !pub.published[3000] {
		t.Errorf("withdrew a mapping without knowing whose it was")
	}
}

var errCorrupt = fmt.Errorf("unexpected end of JSON input")

func warnings(rec *recorder) map[int]string {
	out := map[int]string{}
	for _, ev := range rec.events {
		if ev.Kind == "warning" {
			out[ev.Port] = ev.Text
		}
	}
	return out
}

// With an unreadable record nothing can show who made a public mapping, so it
// stops being public, and the owner is told. The mapping itself stays.
func TestPublicMappingWithUnreadableRecordIsClosed(t *testing.T) {
	for name, loadErr := range map[string]error{
		"corrupt state":    fmt.Errorf("unexpected end of JSON input"),
		"unreadable state": fmt.Errorf("permission denied"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			src := &fakeSource{ports: []int{8443}}
			pub := newFakePub()
			pub.published[8443], pub.public[8443] = true, true
			store := &fakeStore{err: loadErr}
			rec := &recorder{}
			d := New(testConfig(t), []discover.Source{src}, pub, []notify.Notifier{rec})
			d.Store = store
			if err := d.reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			if pub.public[8443] {
				t.Fatal("still public, with nothing to show the daemon may leave it so")
			}
			if !pub.published[8443] {
				t.Error("the tailnet mapping was removed too")
			}
			if !strings.Contains(warnings(rec)[8443], "8443") {
				t.Errorf("events %+v, want a warning naming 8443", rec.events)
			}
			if err := d.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if len(pub.publishes) != 0 {
				t.Errorf("published over it: %v", pub.publishes)
			}
		})
	}
}

// Every fresh install starts with no state file, so a Funnel found then is the
// user's, opened by hand before the first run.
func TestPublicMappingOnFirstRunIsTheUsers(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	pub.published[443], pub.public[443] = true, true
	pub.published[8443], pub.public[8443] = true, true
	rec := &recorder{}
	d := New(cfg, []discover.Source{&fakeSource{}}, pub, []notify.Notifier{rec})
	d.Store = &fakeStore{err: state.ErrNoRecord}
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	for _, port := range []int{443, 8443} {
		if !pub.public[port] || !pub.published[port] {
			t.Errorf("port %d: touched a public mapping found on the first run", port)
		}
		if !strings.Contains(warnings(rec)[port], fmt.Sprint(port)) {
			t.Errorf("events %+v, want a warning naming %d", rec.events, port)
		}
	}
	if d.owned[8443] != nil {
		t.Error("adopted a mapping the user opened, so it would be withdrawn with its server")
	}
}

func TestPublicMappingAmongRecordedStateIsTheUsers(t *testing.T) {
	pub := newFakePub()
	pub.published[443], pub.public[443] = true, true // `tailscale funnel`, by hand
	rec := &recorder{}
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, []notify.Notifier{rec})
	d.Store = &fakeStore{}
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !pub.public[443] || !pub.published[443] {
		t.Fatal("touched a public mapping the state file shows is not the daemon's")
	}
	if !strings.Contains(warnings(rec)[443], "443") {
		t.Errorf("events %+v, want a warning naming 443", rec.events)
	}
}

func TestFunnelFlagWithNoHTTPSMappingIsStillFound(t *testing.T) {
	pub := newFakePub()
	pub.public[10000] = true // in AllowFunnel, not among the HTTPS ports
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = &fakeStore{err: errCorrupt}
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pub.public[10000] {
		t.Fatal("left a Funnel flag because no HTTPS mapping goes with it")
	}
}

func TestListedPublicPortWithUnreadableRecordFollowsTheConfig(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}

	// Listed and answering: what the config asks for, so it is adopted.
	src := &fakeSource{ports: []int{8443}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	pub.published[8443], pub.public[8443] = true, true
	rec := &recorder{}
	d := New(cfg, []discover.Source{src}, pub, []notify.Notifier{rec})
	d.Store = &fakeStore{err: errCorrupt}
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] || d.owned[8443] == nil {
		t.Fatalf("listed live port: public %v, owned %v", pub.public, d.owned)
	}
	if !strings.Contains(warnings(rec)[8443], "8443") {
		t.Errorf("listed live port: events %+v, want a warning", rec.events)
	}

	// Listed with its server stopped: must not stay public.
	pub = newFakePub()
	pub.funnel = cfg.Funnel
	pub.published[8443], pub.public[8443] = true, true
	rec = &recorder{}
	d = New(cfg, []discover.Source{&fakeSource{}}, pub, []notify.Notifier{rec})
	d.Store = &fakeStore{err: errCorrupt}
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.public[8443] || pub.published[8443] {
		t.Fatal("a listed port whose server stopped stayed up")
	}
	if !strings.Contains(warnings(rec)[8443], "8443") {
		t.Errorf("listed stopped port: events %+v, want a warning", rec.events)
	}
}

func TestFailedFunnelCloseIsRetried(t *testing.T) {
	ctx := context.Background()
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true
	pub.withdrawErr = fmt.Errorf("tailscaled busy")
	store := &fakeStore{err: errCorrupt}
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = store
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 1 || store.saved[0] != 8443 {
		t.Fatalf("state = %v, want 8443 kept until it is closed", store.saved)
	}
	pub.withdrawErr = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.public[8443] {
		t.Fatal("the failed close was not tried again")
	}
	if len(store.saved) != 0 {
		t.Errorf("state = %v, want empty once closed", store.saved)
	}
}

func TestReclaimFailsWhenFunnelStateIsUnknown(t *testing.T) {
	pub := newFakePub()
	pub.funnelledErr = fmt.Errorf("denied")
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = &fakeStore{}
	if err := d.reclaim(context.Background()); err == nil {
		t.Fatal("started without knowing what is public")
	}
}

func TestDryRunReclaimClosesNothing(t *testing.T) {
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true
	rec := &recorder{}
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, []notify.Notifier{rec})
	d.Store = &fakeStore{err: errCorrupt}
	d.DryRun = true
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] || len(rec.events) != 0 {
		t.Fatalf("dry run changed something: public %v, events %+v", pub.public, rec.events)
	}
}

// A single pass must not forget what the state file holds: the next run would
// take those mappings for the user's.
func TestOnceKeepsWhatTheLastRunRecorded(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{ports: []int{3000, 5173}}
	pub := newFakePub()
	pub.published[3000] = true
	store := &fakeStore{ports: []int{3000}}
	d := New(testConfig(t), []discover.Source{src}, pub, nil)
	d.Store = store
	if err := d.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(store.saved, []int{3000, 5173}) {
		t.Fatalf("state = %v, want both ports", store.saved)
	}
}

func TestStateFollowsWhatIsPublished(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	store := &fakeStore{}
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = store

	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(store.saved) != 1 || store.saved[0] != 3000 {
		t.Fatalf("state = %v, want [3000]", store.saved)
	}

	src.ports = nil
	for i := 0; i < cfg.Grace+1; i++ {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if len(store.saved) != 0 {
		t.Fatalf("state = %v, want empty once the port is withdrawn", store.saved)
	}

	// A poll that changes nothing does not rewrite the file.
	saves := store.saves
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if store.saves != saves {
		t.Errorf("state written on a poll that changed nothing")
	}
}

func TestShutdownClearsTheState(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	store := &fakeStore{}
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = store

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	d.shutdown()
	if pub.published[3000] {
		t.Errorf("shutdown left port 3000 published")
	}
	if len(store.saved) != 0 {
		t.Errorf("state = %v, want empty after shutdown", store.saved)
	}
}

func TestReclaimKeepsAMappingForAPortPolicyWouldNotPublish(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{9999}} // listening, but not a dev port
	pub := newFakePub()
	pub.published[9999] = true // the user served it by hand
	d := New(cfg, []discover.Source{src}, pub, nil)

	if err := d.reclaim(context.Background()); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if !pub.published[9999] {
		t.Errorf("a hand-made mapping for a live port was withdrawn")
	}
}

func TestMappingFoundAtStartupIsNeverAdoptedOrWithdrawn(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	pub.published[3000] = true // ours or the user's -- ServeConfig does not say
	d := New(cfg, []discover.Source{src}, pub, nil)

	if err := d.reclaim(ctx); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(pub.publishes) != 0 {
		t.Errorf("published over a mapping it did not create: %v", pub.publishes)
	}

	// The server stops. The mapping is not the daemon's to clean up.
	src.ports = nil
	for i := 0; i < cfg.Grace+2; i++ {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if !pub.published[3000] {
		t.Errorf("withdrew a mapping it did not create")
	}
}

func TestMappingMadeWhileRunningIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	src := &fakeSource{ports: nil}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	// The user runs `tailscale serve 3000` and starts a server on it.
	pub.published[3000] = true
	src.ports = []int{3000}
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(pub.publishes) != 0 {
		t.Errorf("published over a mapping made while running: %v", pub.publishes)
	}

	src.ports = nil
	for i := 0; i < cfg.Grace+2; i++ {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if !pub.published[3000] {
		t.Errorf("withdrew a mapping made while running")
	}
}

func TestSeveralNewPortsArePublishedInOneCall(t *testing.T) {
	cfg := testConfig(t)
	src := &fakeSource{ports: []int{3000, 3001, 5173, 5174}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.calls != 1 {
		t.Errorf("Publish called %d times, want 1 batch", pub.calls)
	}
	if len(pub.publishes) != 4 {
		t.Errorf("published %v, want all four ports", pub.publishes)
	}
}

type pidSource struct{ listeners []discover.Listener }

func (pidSource) Name() string { return "fake" }

func (f *pidSource) Listeners(context.Context) ([]discover.Listener, error) {
	return f.listeners, nil
}

func TestAncestryIsWalkedOncePerProcess(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAgent
	src := &pidSource{listeners: []discover.Listener{
		{Port: 4000, PID: 100, Proc: "node", Source: "fake"},
		{Port: 4001, PID: 200, Proc: "rapportd", Source: "fake"},
	}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	walks := map[int]int{}
	d.spawned = func(pid int) bool { walks[pid]++; return pid == 100 }

	poll := func() {
		t.Helper()
		if err := d.Poll(context.Background()); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	for range 3 {
		poll()
	}
	if walks[100] != 1 || walks[200] != 1 {
		t.Fatalf("walks = %v, want each process walked once", walks)
	}
	if !pub.published[4000] || pub.published[4001] {
		t.Fatalf("published %v, want only 4000", pub.published)
	}

	// The same pid now names another process: judged afresh.
	src.listeners[1].Proc = "vite"
	poll()
	if walks[200] != 2 {
		t.Errorf("reused pid walked %d times, want 2", walks[200])
	}

	// A process that stops listening is forgotten, so coming back is a new walk.
	src.listeners = src.listeners[:1]
	poll()
	src.listeners = append(src.listeners, discover.Listener{Port: 4001, PID: 200, Proc: "vite", Source: "fake"})
	poll()
	if walks[200] != 3 {
		t.Errorf("returning process walked %d times, want 3", walks[200])
	}
}

func TestAgentEphemeralPortIsNotPublished(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAgent
	src := &pidSource{listeners: []discover.Listener{
		{Port: 55059, PID: 100, Proc: "agy", Source: "fake"},
		{Port: 3000, PID: 100, Proc: "node", Source: "fake"},
	}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.spawned = func(int) bool { return true }

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[55059] {
		t.Errorf("ephemeral port 55059 was published")
	}
	if !pub.published[3000] {
		t.Errorf("dev server on 3000 was not published")
	}
}

func TestAgentEphemeralPortIsPublishedWhenListedAsDevPort(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAgent
	dev, err := portset.Parse([]string{"55059"})
	if err != nil {
		t.Fatalf("portset.Parse: %v", err)
	}
	cfg.Dev = dev
	src := &pidSource{listeners: []discover.Listener{
		{Port: 55059, PID: 100, Proc: "agy", Source: "fake"},
	}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.spawned = func(int) bool { return true }

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.published[55059] {
		t.Errorf("port listed in dev_ports was not published")
	}
}

func TestAgentEphemeralPortIsPublishedWhenCheckIsOff(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAgent
	off := 0
	cfg.AgentEphemeralFrom = &off
	src := &pidSource{listeners: []discover.Listener{
		{Port: 55059, PID: 100, Proc: "agy", Source: "fake"},
	}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.spawned = func(int) bool { return true }

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.published[55059] {
		t.Errorf("agent_ephemeral_from: 0 should turn the check off, but 55059 was not published")
	}
}

func TestAgentEphemeralPortIsNotPublishedInBothMode(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeBoth
	src := &pidSource{listeners: []discover.Listener{
		{Port: 55059, PID: 100, Proc: "agy", Source: "fake"},
	}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.spawned = func(int) bool { return true }

	if err := d.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[55059] {
		t.Errorf("ephemeral port 55059 was published in mode both")
	}
}

// fakeReady answers for the ports in up, and counts the probes.
type fakeReady struct {
	mu      sync.Mutex
	up      map[int]bool
	hold    time.Duration // how long each probe takes
	probes  int
	running int
	peak    int // most probes running at once
}

func (f *fakeReady) ready(_ context.Context, port int) bool {
	f.mu.Lock()
	f.probes++
	f.running++
	f.peak = max(f.peak, f.running)
	up := f.up[port]
	f.mu.Unlock()
	time.Sleep(f.hold)
	f.mu.Lock()
	f.running--
	f.mu.Unlock()
	return up
}

// manyPorts is a config and a source with n ports the mode wants.
func manyPorts(t *testing.T, n int) (config.Config, *fakeSource) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Mode = config.ModeAll
	var err error
	if cfg.Range, err = portset.Parse([]string{"20000-29999"}); err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{}
	for i := range n {
		src.ports = append(src.ports, 20000+i)
	}
	return cfg, src
}

func TestProbesAreCappedPerPoll(t *testing.T) {
	ctx := context.Background()
	cfg, src := manyPorts(t, 300)
	zero := config.Duration(0)
	cfg.ReadyMaxWait = &zero
	d := New(cfg, []discover.Source{src}, newFakePub(), nil)
	probe := &fakeReady{hold: time.Millisecond}
	d.Ready = probe.ready
	for range 5 {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if probe.probes > 5*maxProbes {
		t.Errorf("%d probes over 5 polls, want at most %d", probe.probes, 5*maxProbes)
	}
	if probe.peak > maxProbes {
		t.Errorf("%d probes at once, want at most %d", probe.peak, maxProbes)
	}
}

func TestEveryWaitingPortGetsItsTurn(t *testing.T) {
	ctx := context.Background()
	cfg, src := manyPorts(t, 300)
	last := src.ports[len(src.ports)-1]
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Ready = (&fakeReady{up: map[int]bool{last: true}}).ready
	for range 300/maxProbes + 1 {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !pub.published[last] {
		t.Fatal("the last port in the list never got probed")
	}
}

func TestSilentPortIsAskedLessOftenAsTimeGoesBy(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	zero := config.Duration(0)
	cfg.ReadyMaxWait = &zero
	d := New(cfg, []discover.Source{&fakeSource{ports: []int{3000}}}, newFakePub(), nil)
	probe := &fakeReady{}
	d.Ready = probe.ready
	now := time.Unix(1_000_000, 0)
	d.now = func() time.Time { return now }
	const polls = 720 // an hour, every 5 seconds
	for range polls {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(5 * time.Second)
	}
	if probe.probes > polls/10 {
		t.Errorf("%d probes over %d polls of a silent port", probe.probes, polls)
	}
	if probe.probes < 12 {
		t.Errorf("only %d probes: the first minute should be asked every poll", probe.probes)
	}
}

func TestPollWaitsAtMostOneProbeTimeout(t *testing.T) {
	cfg, src := manyPorts(t, 300)
	d := New(cfg, []discover.Source{src}, newFakePub(), nil)
	const timeout = 300 * time.Millisecond
	d.Ready = (&fakeReady{hold: timeout}).ready
	start := time.Now()
	if err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= 2*timeout {
		t.Errorf("poll took %v, want about one probe timeout (%v)", took, timeout)
	}
}

func TestNeverAnsweringFunnelPortDoesNotGoPublic(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	wait := config.Duration(time.Minute)
	cfg.ReadyMaxWait = &wait
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	d := New(cfg, []discover.Source{&fakeSource{ports: []int{8443}}}, pub, nil)
	probe := &fakeReady{up: map[int]bool{}}
	d.Ready = probe.ready
	now := time.Unix(1_000_000, 0)
	d.now = func() time.Time { return now }
	for range 10 {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
	}
	if pub.published[8443] {
		t.Fatal("a port that never answered went public after ready_max_wait")
	}

	// It does answer in the end: that is what Funnel was waiting for.
	probe.up[8443] = true
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] {
		t.Fatal("not public once it answered")
	}
}

func TestPortIsNotPublishedUntilItAnswers(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	rec := &recorder{}
	d := New(testConfig(t), []discover.Source{src}, pub, []notify.Notifier{rec})
	probe := &fakeReady{up: map[int]bool{}}
	d.Ready = probe.ready

	// Bound, still building: nothing is published and nothing is announced.
	for range 3 {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if len(pub.published) != 0 || len(rec.events) != 0 {
		t.Fatalf("published %v, events %+v; want nothing before it answers", pub.published, rec.events)
	}

	// It answers: published, and announced as a port coming up, since the
	// daemon was already running when it did.
	probe.up[3000] = true
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.published[3000] {
		t.Fatal("port 3000 not published once it answered")
	}
	if len(rec.events) != 1 || rec.events[0].Kind != "up" || rec.events[0].Port != 3000 {
		t.Fatalf("events = %+v, want one up event for 3000", rec.events)
	}

	// Once published it is not probed again.
	before := probe.probes
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if probe.probes != before {
		t.Errorf("probed a published port %d more times", probe.probes-before)
	}
}

func TestPortThatNeverAnswersIsPublishedAfterMaxWait(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	wait := config.Duration(time.Minute)
	cfg.ReadyMaxWait = &wait
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Ready = (&fakeReady{}).ready
	now := time.Unix(1_000_000, 0)
	d.now = func() time.Time { return now }

	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	now = now.Add(59 * time.Second)
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[3000] {
		t.Fatal("published before ready_max_wait ran out")
	}
	now = now.Add(time.Second)
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pub.published[3000] {
		t.Fatal("not published after ready_max_wait")
	}
}

func TestMaxWaitZeroWaitsForever(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	zero := config.Duration(0)
	cfg.ReadyMaxWait = &zero
	pub := newFakePub()
	d := New(cfg, []discover.Source{&fakeSource{ports: []int{3000}}}, pub, nil)
	d.Ready = (&fakeReady{}).ready
	now := time.Unix(1_000_000, 0)
	d.now = func() time.Time { return now }
	for range 3 {
		if err := d.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		now = now.Add(24 * time.Hour)
	}
	if pub.published[3000] {
		t.Fatal("published a port that never answered, with ready_max_wait 0")
	}
}

func TestWaitStartsOverWhenThePortGoesAway(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	wait := config.Duration(time.Minute)
	cfg.ReadyMaxWait = &wait
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Ready = (&fakeReady{}).ready
	now := time.Unix(1_000_000, 0)
	d.now = func() time.Time { return now }

	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	// The server dies before it answers, and a new one binds much later: its
	// wait starts from scratch rather than from the first one's.
	src.ports = nil
	now = now.Add(10 * time.Minute)
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	src.ports = []int{3000}
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pub.published[3000] {
		t.Fatal("a new server inherited the wait of one that stopped")
	}
}

func TestDryRunReportsOnlyAnsweringPorts(t *testing.T) {
	ctx := context.Background()
	pub := newFakePub()
	d := New(testConfig(t), []discover.Source{&fakeSource{ports: []int{3000, 8080}}}, pub, nil)
	d.DryRun = true
	probe := &fakeReady{up: map[int]bool{8080: true}}
	d.Ready = probe.ready
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if probe.probes != 2 || len(pub.published) != 0 {
		t.Fatalf("probes %d, published %v; want both probed and nothing changed", probe.probes, pub.published)
	}
}

// listSource reports a fixed list of listeners, under a name of its own.
type listSource struct {
	name string
	mu   sync.Mutex
	ls   []discover.Listener
	err  error
}

func (s *listSource) Name() string { return s.name }

func (s *listSource) Listeners(context.Context) ([]discover.Listener, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]discover.Listener(nil), s.ls...), s.err
}

func (s *listSource) set(ls []discover.Listener, err error) {
	s.mu.Lock()
	s.ls, s.err = ls, err
	s.mu.Unlock()
}

func TestDockerNamesAPortTheHostAlsoReports(t *testing.T) {
	ctx := context.Background()
	docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 3000, Proc: "web", Label: "web", Source: "docker"}}}
	// Docker's proxy holds the same port on the host.
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, Proc: "docker-proxy", Source: "host"}, {Port: 5173, PID: 0, Proc: "node", Source: "host"}}}
	pub := newFakePub()
	rec := &recorder{}
	d := New(testConfig(t), []discover.Source{docker, host}, pub, []notify.Notifier{rec})
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.calls != 1 || len(pub.publishes) != 2 {
		t.Fatalf("publishes %v in %d calls, want 3000 and 5173 once each", pub.publishes, pub.calls)
	}
	host.set(append(host.ls, discover.Listener{Port: 8080, Proc: "docker-proxy", Source: "host"}), nil)
	docker.set(append(docker.ls, discover.Listener{Port: 8080, Proc: "api", Label: "api", Source: "docker"}), nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	last := rec.events[len(rec.events)-1]
	if last.Kind != "up" || last.Port != 8080 || last.Proc != "api" || last.Source != "docker" {
		t.Fatalf("event = %+v, want api up on 8080 from docker", last)
	}
}

func TestOptedOutContainerPortIsNotPublishedFromTheHost(t *testing.T) {
	ctx := context.Background()
	docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 3000, Proc: "quiet", Source: "docker", Skip: true}}}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, Proc: "docker-proxy", Source: "host"}}}
	pub := newFakePub()
	d := New(testConfig(t), []discover.Source{docker, host}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.publishes) != 0 {
		t.Fatalf("published %v for a container labelled ts-autoserve.skip=true", pub.publishes)
	}
}

func TestContainerLabelledSkipLaterIsWithdrawnAtStartup(t *testing.T) {
	ctx := context.Background()
	docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 3000, Proc: "web", Source: "docker", Skip: true}}}
	pub := newFakePub()
	pub.published[3000] = true
	d := New(testConfig(t), []discover.Source{docker}, pub, nil)
	d.Store = &fakeStore{ports: []int{3000}}
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[3000] {
		t.Fatal("kept a mapping for a container that now opts out")
	}
}

func TestFailingSourceDoesNotStopTheOthers(t *testing.T) {
	ctx := context.Background()
	docker := &listSource{name: "docker", err: fmt.Errorf("permission denied")}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, PID: 42, Proc: "node", Source: "host"}}}
	pub := newFakePub()
	d := New(testConfig(t), []discover.Source{docker, host}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v, want the host's ports despite Docker failing", err)
	}
	if !pub.published[3000] {
		t.Fatal("host port not published while Docker fails")
	}
}

func TestPublicPortGoesWhenEverySourceFails(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	host := &listSource{name: "host", ls: []discover.Listener{
		{Port: 8443, PID: 1, Proc: "node", Source: "host"},
		{Port: 3000, PID: 1, Proc: "node", Source: "host"},
	}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	d := New(cfg, []discover.Source{host}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	host.set(nil, fmt.Errorf("lsof: killed"))
	for range cfg.Grace {
		if err := d.Poll(ctx); err == nil {
			t.Fatal("want the poll to report the failure")
		}
	}
	if pub.public[8443] || pub.published[8443] {
		t.Fatal("still public with nothing able to say its server runs")
	}
	if !pub.published[3000] {
		t.Error("a tailnet-only port should wait for an answer")
	}
}

func TestDockerProxyPortIsWithheldWhileDockerFails(t *testing.T) {
	for name, l := range map[string]discover.Listener{
		"named":        {Port: 8443, PID: 77, Proc: "docker-proxy", Source: "host"},
		"truncated":    {Port: 8443, PID: 77, Proc: "com.docke", Source: "host"},
		"unattributed": {Port: 8443, Source: "host"}, // root's proxy, seen from an unprivileged ss
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig(t)
			cfg.Funnel = map[int]bool{8443: true}
			docker := &listSource{name: "docker", err: fmt.Errorf("docker restarting")}
			host := &listSource{name: "host", ls: []discover.Listener{l}}
			pub := newFakePub()
			pub.funnel = cfg.Funnel
			d := New(cfg, []discover.Source{docker, host}, pub, nil)
			if err := d.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if pub.published[8443] {
				t.Fatal("published a port Docker may have opted out, while Docker cannot say")
			}

			// Docker answers: the opt-out holds.
			docker.set([]discover.Listener{{Port: 8443, Proc: "quiet", Source: "docker", Skip: true}}, nil)
			if err := d.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if pub.published[8443] {
				t.Fatal("published an opted-out container")
			}
		})
	}
}

func TestDockerProxyPortIsWithheldUntilDockerClaimsIt(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{3000: true}
	// Docker answers, but its list does not have the container yet.
	docker := &listSource{name: "docker"}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, PID: 77, Proc: "docker-proxy", Source: "host"}}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	d := New(cfg, []discover.Source{docker, host}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[3000] {
		t.Fatal("published Docker's proxy before Docker named the container behind it")
	}

	docker.set([]discover.Listener{{Port: 3000, Proc: "quiet", Source: "docker", Skip: true}}, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[3000] {
		t.Fatal("published an opted-out container")
	}
}

func TestContainerPortGoesWhileDockerFailsEvenIfTheHostSeesTheProxy(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 8443, Proc: "web", Source: "docker"}}}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 8443, PID: 77, Proc: "docker-proxy", Source: "host"}}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	d := New(cfg, []discover.Source{docker, host}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	docker.set(nil, fmt.Errorf("docker restarting"))
	for range cfg.Grace {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if pub.public[8443] {
		t.Fatal("still public on the word of Docker's proxy")
	}
}

func TestOwnProcessIsPublishedWhileDockerFails(t *testing.T) {
	docker := &listSource{name: "docker", err: fmt.Errorf("docker restarting")}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, PID: 42, Proc: "node", Source: "host"}}}
	pub := newFakePub()
	d := New(testConfig(t), []discover.Source{docker, host}, pub, nil)
	if err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !pub.published[3000] {
		t.Fatal("a named host process should not wait for Docker")
	}
}

func TestContainerPortSurvivesOneFailedPollButNotAGracePeriod(t *testing.T) {
	ctx := context.Background()
	docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 3000, Proc: "web", Source: "docker"}}}
	host := &listSource{name: "host"}
	pub := newFakePub()
	d := New(testConfig(t), []discover.Source{docker, host}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	docker.set(nil, fmt.Errorf("docker restarting"))
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.published[3000] {
		t.Fatal("withdrawn after one failed poll; grace should cover it")
	}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[3000] {
		t.Fatal("still published after Docker failed for the whole grace period")
	}
}

// watchSource is a source that can wake the daemon, and says when it is asked.
type watchSource struct {
	listSource
	changed chan struct{}
	asked   chan struct{}
}

func (w *watchSource) Watch(context.Context) <-chan struct{} { return w.changed }

func (w *watchSource) Listeners(ctx context.Context) ([]discover.Listener, error) {
	ls, err := w.listSource.Listeners(ctx)
	w.asked <- struct{}{}
	return ls, err
}

func TestWatcherWakesThePollBeforeTheTick(t *testing.T) {
	cfg := testConfig(t)
	cfg.Interval = time.Hour
	src := &watchSource{listSource: listSource{name: "docker"}, changed: make(chan struct{}, 1), asked: make(chan struct{}, 8)}
	pub := newFakePub()
	d := New(cfg, []discover.Source{src}, pub, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- d.Run(ctx) }()

	wait := func(what string) {
		t.Helper()
		select {
		case <-src.asked:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait("reclaim")
	wait("the first poll")
	src.set([]discover.Listener{{Port: 3000, Proc: "web", Source: "docker"}}, nil)
	src.changed <- struct{}{}
	wait("the poll a container event triggers")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(pub.publishes) != 1 || pub.publishes[0] != 3000 {
		t.Fatalf("publishes = %v, want 3000 published without waiting an hour", pub.publishes)
	}
}

func TestFunnelPortIsPublishedWhateverTheModeAndMarkedPublic(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Mode = config.ModeAgent // would publish nothing from this source
	cfg.Funnel = map[int]bool{8443: true}
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	rec := &recorder{}
	d := New(cfg, []discover.Source{src}, pub, []notify.Notifier{rec})
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	src.ports = []int{3000, 8443}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.published[3000] || !pub.published[8443] {
		t.Fatalf("published %v, want only the Funnel port", pub.published)
	}
	last := rec.events[len(rec.events)-1]
	if last.Kind != "up" || last.Port != 8443 || !last.Public {
		t.Fatalf("event = %+v, want a public up event for 8443", last)
	}
}

func TestExcludedOrSkippedPortIsNotPublishedEvenForFunnel(t *testing.T) {
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	d := New(cfg, nil, newFakePub(), nil)
	if !d.wanted(discover.Listener{Port: 8443}) {
		t.Fatal("funnel port not wanted")
	}
	if d.wanted(discover.Listener{Port: 8443, Skip: true}) {
		t.Fatal("a container labelled ts-autoserve.skip=true was published for Funnel")
	}
}

func TestReclaimRewritesReAdoptedMappings(t *testing.T) {
	// The last run published 8443 publicly; funnel_ports no longer lists it.
	// Re-adopting it writes it again, which is how it becomes tailnet-only.
	ctx := context.Background()
	pub := newFakePub()
	pub.published[8443] = true
	src := &fakeSource{ports: []int{8443}}
	cfg := testConfig(t)
	cfg.Mode = config.ModeAll
	cfg.Range, _ = portset.Parse([]string{"8443"})
	pub.public[8443] = true
	d := New(cfg, []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{8443: {Mapping: true, Funnel: true}}}
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.public[8443] {
		t.Fatal("re-adopted without clearing Funnel")
	}
	if pub.calls != 1 || len(pub.publishes) != 1 || pub.publishes[0] != 8443 {
		t.Fatalf("publishes %v in %d calls, want 8443 rewritten once", pub.publishes, pub.calls)
	}
}

// namingPub is a publisher that gives some ports a Tailscale Service name.
type namingPub struct {
	*fakePub
	names map[int]string
}

func (n namingPub) Plan(ctx context.Context, ports []int, held state.Record) (state.Record, error) {
	rec, err := n.fakePub.Plan(ctx, ports, held)
	for port := range n.names {
		if g, ok := rec[port]; ok {
			g.Services = []state.Service{{Name: "svc:web"}}
			rec[port] = g
		}
	}
	return rec, err
}

func (n namingPub) ServiceURL(_ context.Context, port int) (string, bool) {
	u, ok := n.names[port]
	return u, ok
}

func TestUpEventCarriesTheServiceURL(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{}
	pub := namingPub{newFakePub(), map[int]string{5173: "https://web.example.ts.net/"}}
	rec := &recorder{}
	d := New(testConfig(t), []discover.Source{src}, pub, []notify.Notifier{rec})
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	src.ports = []int{3000, 5173}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[int]string{}
	for _, ev := range rec.events {
		got[ev.Port] = ev.ServiceURL
	}
	if got[5173] != "https://web.example.ts.net/" || got[3000] != "" {
		t.Fatalf("service URLs by port = %v", got)
	}
}

func TestUnnamedPortWaitsForDocker(t *testing.T) {
	ctx := context.Background()
	docker := &listSource{name: "docker"}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, Source: "host"}}}
	pub := newFakePub()
	d := New(testConfig(t), []discover.Source{docker, host}, pub, nil)
	now := time.Now()
	d.now = func() time.Time { return now }
	poll := func() {
		t.Helper()
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// ss without root cannot name Docker's proxy, and Docker lists the
	// container, which opted out, only a moment later.
	poll()
	now = now.Add(5 * time.Second)
	docker.set([]discover.Listener{{Port: 3000, Proc: "quiet", Source: "docker", Skip: true}}, nil)
	poll()
	now = now.Add(time.Hour)
	poll()
	if len(pub.publishes) != 0 {
		t.Fatalf("published %v, an opted-out container", pub.publishes)
	}

	// Nobody claims it: another user's server.
	docker.set(nil, nil)
	poll()
	now = now.Add(unnamedSettle)
	poll()
	if !pub.published[3000] {
		t.Fatal("a server Docker does not claim should go up once Docker had its say")
	}
}

func TestUnnamedPortNeverReachesFunnel(t *testing.T) {
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	host := &listSource{name: "host", ls: []discover.Listener{{Port: 8443, Source: "host"}}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	d := New(cfg, []discover.Source{&listSource{name: "docker"}, host}, pub, nil)
	now := time.Now()
	d.now = func() time.Time { return now }
	for range 5 {
		if err := d.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
	}
	if len(pub.publishes) != 0 {
		t.Fatalf("published %v on a guess", pub.publishes)
	}
}

func TestDryRunLeavesReAdoptedMappingsUp(t *testing.T) {
	src := &fakeSource{ports: []int{3000}}
	pub := newFakePub()
	pub.published[3000] = true
	d := New(testConfig(t), []discover.Source{src}, pub, nil)
	d.Store = &fakeStore{ports: []int{3000}}
	d.DryRun = true
	ctx := context.Background()
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	d.shutdown()
	src.ports = nil
	for range 5 {
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d.shutdown()
	if !pub.published[3000] || len(pub.withdraws) != 0 {
		t.Fatalf("a dry run withdrew %v", pub.withdraws)
	}
}

func TestRefusedWriteIsNotRolledBack(t *testing.T) {
	ctx := context.Background()
	pub := &refusingPub{fakePub: newFakePub(), err: fmt.Errorf("busy: %w", tsserve.ErrNotWritten)}
	d := New(testConfig(t), []discover.Source{&fakeSource{ports: []int{3000, 5173}}}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.withdraws) != 0 || len(d.owned) != 0 {
		t.Fatalf("withdrew %v, owns %v after a write that never happened", pub.withdraws, d.owned)
	}

	// One port is the user's: it is left alone, and the other still goes up.
	pub.err = &tsserve.TakenError{Port: 3000}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.withdraws) != 0 || !d.foreign[3000] || d.owned[3000] != nil || d.owned[5173] == nil {
		t.Fatalf("withdrew %v, foreign %v, owned %v", pub.withdraws, d.foreign, d.owned)
	}
}

// refusingPub fails Publish with err while port 3000 is in the batch.
type refusingPub struct {
	*fakePub
	err error
}

func (p *refusingPub) Publish(ctx context.Context, plan state.Record) error {
	if _, ok := plan[3000]; ok {
		return p.err
	}
	return p.fakePub.Publish(ctx, plan)
}

// Release leaves the mapping of port 3000 up, as the real client does with one
// the user changed.
func (p *refusingPub) Release(ctx context.Context, rec state.Record) error {
	was := p.published[3000]
	err := p.fakePub.Release(ctx, rec)
	if was {
		p.published[3000] = true
	}
	return err
}

func TestFunnelOpenedByHandOnOurMappingIsTheUsers(t *testing.T) {
	for _, running := range []bool{true, false} {
		src := &fakeSource{}
		if running {
			src.ports = []int{3000}
		}
		pub := newFakePub()
		pub.published[3000], pub.public[3000] = true, true
		rec := &recorder{}
		d := New(testConfig(t), []discover.Source{src}, pub, []notify.Notifier{rec})
		d.Store = &fakeStore{ports: []int{3000}} // as 0.2.1 leaves it
		if err := d.reclaim(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !pub.public[3000] || !pub.published[3000] || !d.foreign[3000] || len(rec.events) != 1 {
			t.Fatalf("running %v: public %v, foreign %v, events %+v", running, pub.public, d.foreign, rec.events)
		}
	}
}

func TestPendingFunnelCloseDoesNotClaimTheMapping(t *testing.T) {
	ctx := context.Background()
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true
	pub.withdrawErr = fmt.Errorf("tailscaled busy")
	store := &fakeStore{err: errCorrupt}
	first := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	first.Store = store
	if err := first.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if g := store.rec[8443]; len(store.rec) != 1 || g.Mapping || !g.Funnel {
		t.Fatalf("state = %+v, want 8443 only as still to be closed", store.rec)
	}

	pub.withdrawErr, store.err = nil, nil
	next := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	next.Store = store
	if err := next.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := next.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.public[8443] || !pub.published[8443] {
		t.Fatalf("public %v, published %v, want Funnel off and the user's mapping kept", pub.public, pub.published)
	}
}

func TestPrivatePortWaitsForAnAnswerBeforeGoingPublic(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Funnel = map[int]bool{8443: true}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	pub.published[8443] = true // tailnet-only, from before funnel_ports listed it
	d := New(cfg, []discover.Source{&fakeSource{ports: []int{8443}}}, pub, nil)
	d.Store = &fakeStore{ports: []int{8443}}
	answers := false
	d.Ready = func(context.Context, int) bool { return answers }
	if err := d.reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.public[8443] {
		t.Fatal("a silent server went public")
	}
	answers = true
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] {
		t.Fatal("not public once it answers")
	}
}

func TestContainerNotToBeSharedInheritsNoFunnel(t *testing.T) {
	for name, next := range map[string]struct {
		docker, host []discover.Listener
		err          error
	}{
		"docker fails":    {host: []discover.Listener{{Port: 8443, Proc: "docker-proxy", PID: 9, Source: "host"}}, err: errors.New("docker is down")},
		"opted out":       {docker: []discover.Listener{{Port: 8443, Proc: "quiet", Source: "docker", Skip: true}}},
		"not listed yet":  {host: []discover.Listener{{Port: 8443, Proc: "docker-proxy", PID: 9, Source: "host"}}},
		"unnamed process": {host: []discover.Listener{{Port: 8443, Source: "host"}}},
	} {
		ctx := context.Background()
		cfg := testConfig(t)
		cfg.Grace = 5
		cfg.Funnel = map[int]bool{8443: true}
		docker := &listSource{name: "docker"}
		host := &listSource{name: "host", ls: []discover.Listener{{Port: 8443, Proc: "node", PID: 7, Source: "host"}}}
		pub := newFakePub()
		pub.funnel = cfg.Funnel
		d := New(cfg, []discover.Source{docker, host}, pub, nil)
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if !pub.public[8443] {
			t.Fatal("not published")
		}
		docker.set(next.docker, next.err)
		host.set(next.host, nil)
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if pub.public[8443] {
			t.Errorf("%s: still public for the grace period", name)
		}
	}
}

func TestOurFunnelIsClosedOnAMappingTheUserTookOver(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ModeAll
	cfg.Range, _ = portset.Parse([]string{"3000"})
	inner := newFakePub()
	inner.published[3000], inner.public[3000] = true, true
	pub := &refusingPub{fakePub: inner, err: &tsserve.TakenError{Port: 3000}}
	d := New(cfg, []discover.Source{&fakeSource{ports: []int{3000}}}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{3000: {Mapping: true, Funnel: true}}}
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.owned[3000] != nil || !d.foreign[3000] {
		t.Error("still taken for the daemon's")
	}
	if inner.public[3000] || !inner.published[3000] {
		t.Fatalf("public %v, published %v, want Funnel off and the mapping kept", inner.public, inner.published)
	}
}

// keeperPub is a fakePub with a service on every port.
type keeperPub struct{ *fakePub }

func (p keeperPub) Plan(ctx context.Context, ports []int, held state.Record) (state.Record, error) {
	rec, err := p.fakePub.Plan(ctx, ports, held)
	for port, g := range rec {
		g.Services = []state.Service{{Name: "svc:web"}}
		rec[port] = g
	}
	return rec, err
}

func TestServiceOutlivingItsPortIsWithdrawn(t *testing.T) {
	pub := keeperPub{newFakePub()}
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{5173: {Mapping: true, Services: []state.Service{{Name: "svc:web"}}}}}
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pub.withdraws, 5173) {
		t.Fatal("forgot a service whose port mapping was removed by hand")
	}
}

func TestReAdoptedServiceIsRecordedBeforeItGoesUp(t *testing.T) {
	inner := newFakePub()
	inner.published[5173] = true
	store := &fakeStore{ports: []int{5173}} // from before services
	inner.onPublish = func([]int) {
		if s := store.rec[5173].Services; len(s) != 1 || s[0].Name != "svc:web" {
			t.Errorf("state = %+v while the service goes up", store.rec)
		}
	}
	d := New(testConfig(t), []discover.Source{&fakeSource{ports: []int{5173}}}, keeperPub{inner}, nil)
	d.Store = store
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if inner.calls != 1 {
		t.Fatalf("%d publishes, want 1", inner.calls)
	}
}

func TestStalePortsStayRecordedUntilTheyAreGone(t *testing.T) {
	cfg := testConfig(t)
	pub := newFakePub()
	pub.published[3000], pub.published[8443], pub.public[8443] = true, true, true
	store := &fakeStore{ports: []int{3000}, rec: state.Record{8443: {Mapping: true, Funnel: true}}}
	pub.onPublish = func([]int) { // a crash here leaves the next run this file
		if pub.public[8443] && !store.rec[8443].Funnel {
			t.Errorf("state = %+v, forgets 8443 while it is still public", store.rec)
		}
	}
	d := New(cfg, []discover.Source{&fakeSource{ports: []int{3000}}}, pub, nil)
	d.Store = store
	if err := d.reclaim(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pub.calls != 1 || pub.published[8443] || len(store.rec) != 1 {
		t.Fatalf("published %v, state %+v", pub.published, store.rec)
	}
}

func TestDryRunClosesNoPendingFunnel(t *testing.T) {
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{8443: {Funnel: true}}}
	d.DryRun = true
	if err := d.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] {
		t.Fatal("a dry run turned Funnel off")
	}
}

func TestStaleFunnelIsClosedEvenIfTheMappingIsLeft(t *testing.T) {
	inner := newFakePub()
	inner.published[3000], inner.public[3000] = true, true
	pub := &refusingPub{fakePub: inner} // Withdraw leaves 3000, edited by the user
	d := New(testConfig(t), []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{3000: {Mapping: true, Funnel: true}}}
	if err := d.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if inner.public[3000] || !inner.published[3000] {
		t.Fatalf("public %v, published %v, want Funnel off and the mapping kept", inner.public, inner.published)
	}
}

func TestContainerTakingAHostPortIsDroppedAtOnce(t *testing.T) {
	down := errors.New("docker is down")
	for name, tc := range map[string]struct {
		proc   string
		docker error // nil: it answers, but its list is behind
	}{
		"proxy, docker down":     {"docker-proxy", down},
		"no name, docker down":   {"", down},
		"proxy, docker behind":   {"docker-proxy", nil},
		"no name, docker behind": {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig(t)
			cfg.Grace = 5
			docker := &listSource{name: "docker"}
			host := &listSource{name: "host", ls: []discover.Listener{{Port: 3000, Proc: "node", PID: 7, Source: "host"}}}
			pub := newFakePub()
			d := New(cfg, []discover.Source{docker, host}, pub, nil)
			if err := d.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if !pub.published[3000] {
				t.Fatal("not published")
			}
			docker.set(nil, tc.docker)
			host.set([]discover.Listener{{Port: 3000, Proc: tc.proc, Source: "host"}}, nil)
			if err := d.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if pub.published[3000] {
				t.Fatal("the old mapping still reaches a container that may have opted out")
			}
		})
	}
}

// halfReleased takes the mapping down and then fails, as the real client does
// when tailscaled refuses the advertisement change.
type halfReleased struct {
	*fakePub
	err error
}

func (p *halfReleased) Release(ctx context.Context, rec state.Record) error {
	if err := p.fakePub.Release(ctx, rec); err != nil {
		return err
	}
	for _, g := range rec {
		if len(g.Services) > 0 {
			return p.err
		}
	}
	return nil
}

func (p *halfReleased) Plan(ctx context.Context, ports []int, held state.Record) (state.Record, error) {
	rec, err := p.fakePub.Plan(ctx, ports, held)
	if g, ok := rec[5173]; ok {
		g.Services = []state.Service{{Name: "svc:web", Advertised: true}}
		rec[5173] = g
	}
	return rec, err
}

func TestServerBackAfterAHalfDoneWithdrawIsPublishedAgain(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Grace = 1
	both := []int{3000, 5173}
	src := &fakeSource{ports: both}
	pub := &halfReleased{fakePub: newFakePub()}
	d := New(cfg, []discover.Source{src}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	pub.err = errors.New("prefs refused")
	src.ports = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	src.ports = both
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.published[3000] {
		t.Error("a port without a service waits for another port's service")
	}
	pub.err = nil
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.published[5173] {
		t.Error("the port stays down although its server is back")
	}
}

func TestPublicPortNobodyVouchesForGoesAtOnce(t *testing.T) {
	down := errors.New("no answer")
	for name, hostErr := range map[string]error{"every source fails": down, "the host does not see it": nil} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig(t)
			cfg.Grace = 5
			cfg.Funnel = map[int]bool{8443: true}
			docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 8443, Proc: "web", Source: "docker"}}}
			host := &listSource{name: "host"}
			pub := newFakePub()
			pub.funnel = cfg.Funnel
			d := New(cfg, []discover.Source{docker, host}, pub, nil)
			if err := d.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if !pub.public[8443] {
				t.Fatal("not published")
			}
			docker.set(nil, down)
			host.set(nil, hostErr)
			_ = d.Poll(ctx)
			if pub.public[8443] {
				t.Fatal("still public for the grace period")
			}
		})
	}
}

func TestContainerAfterAHostServerAfterAContainer(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Grace = 5
	docker := &listSource{name: "docker", ls: []discover.Listener{{Port: 3000, Proc: "web", Source: "docker"}}}
	host := &listSource{name: "host"}
	pub := newFakePub()
	d := New(cfg, []discover.Source{docker, host}, pub, nil)
	poll := func() {
		t.Helper()
		if err := d.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	docker.set(nil, nil)
	host.set([]discover.Listener{{Port: 3000, Proc: "node", PID: 7, Source: "host"}}, nil)
	poll()
	docker.set(nil, errors.New("no answer"))
	host.set([]discover.Listener{{Port: 3000, Source: "host"}}, nil)
	poll()
	if pub.published[3000] {
		t.Fatal("took the new container for the first one")
	}
}

func TestServiceThatCannotBeAdvertisedDoesNotHoldBackPlainPorts(t *testing.T) {
	pub := &unadvertised{&halfReleased{fakePub: newFakePub()}}
	d := New(testConfig(t), []discover.Source{&fakeSource{ports: []int{3000, 5173}}}, pub, nil)
	for range 3 {
		if err := d.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !pub.published[3000] || pub.published[5173] {
		t.Fatalf("published %v, want only 3000", pub.published)
	}
}

// unadvertised fails to publish anything with a service, after writing it.
type unadvertised struct{ *halfReleased }

func (p *unadvertised) Publish(ctx context.Context, plan state.Record) error {
	if err := p.fakePub.Publish(ctx, plan); err != nil {
		return err
	}
	for _, g := range plan {
		if len(g.Services) > 0 {
			return errors.New("prefs refused")
		}
	}
	return nil
}

func TestPublicPortIsWithdrawnBeforeAnythingIsPublished(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Grace = 1
	cfg.Funnel = map[int]bool{8443: true}
	src := &fakeSource{ports: []int{8443}}
	pub := newFakePub()
	pub.funnel = cfg.Funnel
	d := New(cfg, []discover.Source{src}, pub, nil)
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.public[8443] {
		t.Fatal("not published")
	}
	src.ports = []int{3000}
	pub.onPublish = func([]int) {
		if pub.public[8443] {
			t.Error("published another port while a public one with no server was still up")
		}
	}
	if err := d.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !pub.published[3000] || pub.published[8443] {
		t.Fatalf("published %v, want only 3000", pub.published)
	}
}

func TestOnceSaysWhatItCouldNotWithdraw(t *testing.T) {
	cfg := testConfig(t)
	pub := newFakePub()
	pub.published[8443], pub.public[8443] = true, true
	pub.withdrawErr = errors.New("changed meanwhile")
	d := New(cfg, []discover.Source{&fakeSource{}}, pub, nil)
	d.Store = &fakeStore{rec: state.Record{8443: {Mapping: true, Funnel: true}}}
	if err := d.Once(context.Background()); err == nil || !strings.Contains(err.Error(), "8443") {
		t.Fatalf("err = %v, want one naming 8443", err)
	}
}
