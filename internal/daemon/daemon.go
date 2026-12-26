// Package daemon polls the discovery sources and keeps the serve config in sync.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/breakzplatform/ts-autoserve/internal/agent"
	"github.com/breakzplatform/ts-autoserve/internal/config"
	"github.com/breakzplatform/ts-autoserve/internal/discover"
	"github.com/breakzplatform/ts-autoserve/internal/notify"
	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/tsserve"
)

// Publisher is the part of the tailnet client the daemon needs.
type Publisher interface {
	// Plan reports what Publish would put up for these ports, given what this
	// daemon has up already. It is written to the Store before Publish is
	// called.
	Plan(ctx context.Context, ports []int, held state.Record) (state.Record, error)
	// Publish puts up exactly what the plan says. It writes nothing if one of
	// the ports turns out to be the user's, and says which with a
	// *tsserve.TakenError.
	Publish(ctx context.Context, plan state.Record) error
	// Release takes down what the record names, except what the user has
	// changed since. It can be repeated.
	Release(ctx context.Context, rec state.Record) error
	Published(ctx context.Context) (map[int]bool, error)
	// Funnelled reports the ports the serve config opens to the internet,
	// whatever made them so.
	Funnelled(ctx context.Context) (map[int]bool, error)
	URL(ctx context.Context, port int) (string, error)
}

// ServiceNamer is a Publisher that can also give a port its own name, a
// Tailscale Service; the "up" notification carries that URL too.
type ServiceNamer interface {
	ServiceURL(ctx context.Context, port int) (string, bool)
}

// Refresher is a Source that answers from a cache and can be told not to.
type Refresher interface{ Refresh() }

// Store remembers the ports this daemon published, so a later run can tell
// them from the mappings the user made. A nil Store means no memory, the same
// as a state file that cannot be read.
type Store interface {
	// Load returns state.ErrNoRecord when there is nothing to read.
	Load() (state.Record, error)
	Save(rec state.Record) error
}

// Daemon watches local ports and mirrors them onto the tailnet.
type Daemon struct {
	Cfg config.Config
	// Sources are asked in order, and the first to report a port owns it. Put
	// Docker before the host: a published container port also shows up on the
	// host, held by Docker's proxy process, and the container's name is the
	// better label.
	Sources   []discover.Source
	Pub       Publisher
	Notifiers []notify.Notifier
	Messages  *notify.Messages // nil: the built-in text
	Store     Store
	DryRun    bool
	// Ready reports whether the server on a new port answers yet. A port that
	// does not is left for the next poll, so nobody is handed a URL that
	// fails. Nil publishes a port as soon as it listens.
	Ready func(ctx context.Context, port int) bool

	spawned  func(pid int) bool // the ancestry walk; agent.Detector.Spawned
	ancestry map[process]bool   // spawned's verdict, for processes still listening
	owned    map[int]*entry     // what this daemon put up, or was about to, by port
	foreign  map[int]bool       // published by someone else: never ours to touch
	waiting  map[int]*wait      // listening but not answering yet
	failing  map[string]bool    // sources whose last answer was an error
	unnamed  map[int]*unnamed   // host ports that may be Docker's proxy
	now      func() time.Time
	started  bool
	dirty    bool // owned changed since the state file was last written
}

// maxProbes is how many ports one poll asks. It keeps a poll to one probe
// timeout however many ports are waiting; the rest are asked on the next polls.
const maxProbes = 16

// A port that keeps not answering is asked every poll for probeBackoffAfter,
// then less and less often, down to once per maxProbeInterval.
const (
	probeBackoffAfter = time.Minute
	maxProbeInterval  = 5 * time.Minute
)

// wait is a port listening but not answering yet.
type wait struct {
	since  time.Time
	asked  bool
	next   time.Time // when to ask again
	warned bool      // said once that a Funnel port is past ready_max_wait
}

// unnamedSettle is how long Docker has to leave a port with no process name
// unclaimed before it counts as an ordinary server. Docker starts its proxy
// before it lists the container, so one answer is not enough.
const unnamedSettle = 10 * time.Second

// unnamed is a host port whose process this user cannot name.
type unnamed struct {
	since  time.Time
	warned bool
}

// process names a listening process. The name guards against a pid reused
// between two polls inheriting the previous process's verdict.
type process struct {
	pid  int
	proc string
}

type entry struct {
	proc    string
	source  string
	missing int // consecutive polls without the port
	// grant is what there is to take down. The state file says the same, and
	// says it first when something goes up and last when it goes.
	grant state.Grant
	// leaving marks a grant that has to go before anything else happens to the
	// port: its server is gone, or a failed write left it in an unknown shape.
	leaving bool
}

// New returns a daemon ready to run.
func New(cfg config.Config, srcs []discover.Source, pub Publisher, ns []notify.Notifier) *Daemon {
	return &Daemon{
		Cfg:       cfg,
		Sources:   srcs,
		Pub:       pub,
		Notifiers: ns,
		spawned:   agent.Detector{Pattern: cfg.Agent}.Spawned,
		ancestry:  map[process]bool{},
		owned:     map[int]*entry{},
		foreign:   map[int]bool{},
		waiting:   map[int]*wait{},
		failing:   map[string]bool{},
		unnamed:   map[int]*unnamed{},
		now:       time.Now,
	}
}

// Once runs a single pass: the startup cleanup and one poll.
func (d *Daemon) Once(ctx context.Context) error {
	if err := d.reclaim(ctx); err != nil {
		return err
	}
	if err := d.Poll(ctx); err != nil {
		return err
	}
	// No later poll will try these again.
	var left []int
	for port, e := range d.owned {
		if e.leaving {
			left = append(left, port)
		}
	}
	if len(left) > 0 && !d.DryRun {
		slices.Sort(left)
		return fmt.Errorf("cannot withdraw ports %v; they may still be reachable", left)
	}
	return nil
}

// Run polls until the context is cancelled, then withdraws what it published.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.reclaim(ctx); err != nil {
		return err
	}
	ticker := time.NewTicker(d.Cfg.Interval)
	defer ticker.Stop()
	changed := d.watch(ctx)
	for {
		if err := d.Poll(ctx); err != nil {
			slog.Error("poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			d.shutdown()
			return nil
		case <-ticker.C:
		case <-changed:
		}
	}
}

// watch starts every source that can say when it changed, and merges their
// signals into one channel. It returns nil, which never fires, when no source
// can.
func (d *Daemon) watch(ctx context.Context) <-chan struct{} {
	var out chan struct{}
	for _, src := range d.Sources {
		w, ok := src.(discover.Watcher)
		if !ok {
			continue
		}
		if out == nil {
			out = make(chan struct{}, 1)
		}
		in := w.Watch(ctx)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-in:
					select {
					case out <- struct{}{}:
					default:
					}
				}
			}
		}()
	}
	return out
}

// reclaim sorts out what is already in the serve config at startup.
//
// Only what the last run wrote down is the daemon's to clean up, part by part:
// a mapping, the Funnel on it and the services leading to it. A port that is
// still listening is re-adopted; the rest is litter from a run that died, and
// goes. Everything else in the config belongs to the user -- a `tailscale
// serve` is persistent, and the server behind it is often stopped at the moment
// this daemon starts, so "nothing is listening on it" says nothing about who put
// it there. Those are remembered as foreign: never published over, never
// withdrawn.
//
// The record is written before anything goes up, so a public port it does not
// name is really the user's: it stays, with a warning naming it. A missing file
// counts as an empty one: every fresh install starts without it, and a Funnel
// there is almost always one the user opened by hand. Only a file that exists
// but cannot be read leaves nothing to show who made a public mapping, and being
// wrong in that direction is the expensive one, so it stops being public unless
// funnel_ports asks for it: Funnel goes off, the tailnet mapping stays, and the
// owner is told.
func (d *Daemon) reclaim(ctx context.Context) error {
	err := d.takeStock(ctx)
	if err != nil && d.Store != nil && !d.DryRun {
		// The run ends here, so nobody would be watching what is up.
		return errors.Join(err, Abandon(ctx, d.Pub, d.Store))
	}
	return err
}

func (d *Daemon) takeStock(ctx context.Context) error {
	published, err := d.Pub.Published(ctx)
	if err != nil {
		return err
	}
	public, err := d.Pub.Funnelled(ctx)
	if err != nil {
		return err
	}
	rec, err := d.remembered()
	recorded := (err == nil || errors.Is(err, state.ErrNoRecord)) && d.Store != nil
	if err != nil && !errors.Is(err, state.ErrNoRecord) {
		slog.Warn("cannot read state; no mapping found now can be shown to be this daemon's", "err", err)
	}
	listening, err := d.listening(ctx)
	if err != nil {
		return err
	}

	found := maps.Clone(published)
	maps.Copy(found, public) // a Funnel flag can outlive its HTTPS mapping
	for port := range rec {
		found[port] = true
	}
	var kept []int
	for _, port := range slices.Sorted(maps.Keys(found)) {
		grant, mine := rec[port]
		if !mine {
			if !public[port] {
				d.foreign[port] = true
				continue
			}
			if recorded {
				d.foreign[port] = true
				d.warn(ctx, port, fmt.Sprintf("port %d is open to the PUBLIC INTERNET through Funnel on a mapping ts-autoserve did not create, so it is left as it is. To close it: tailscale funnel --https=%d off", port, port))
				continue
			}
			grant = state.Grant{Funnel: true}
			if d.Cfg.Funnel[port] {
				grant.Mapping = true
				d.warn(ctx, port, fmt.Sprintf("port %d is open to the PUBLIC INTERNET through Funnel, and with an unreadable state file nothing shows who opened it. funnel_ports lists it, so ts-autoserve takes it over: it stays public while its server runs, and goes when the server stops.", port))
			} else {
				d.foreign[port] = true
				d.warn(ctx, port, fmt.Sprintf("port %d was open to the PUBLIC INTERNET through Funnel, and with an unreadable state file nothing shows who opened it. ts-autoserve is turning Funnel off for it and leaving the tailnet mapping. If you meant it to be public, open it again with tailscale funnel, or list it in funnel_ports; a mapping you open from now on is left alone.", port))
			}
		}
		if mine && public[port] && !grant.Funnel {
			// The record names every port before it goes public, so this Funnel
			// is the user's, and with it the mapping. A service is not.
			d.foreign[port] = true
			grant.Mapping = false
			d.warn(ctx, port, fmt.Sprintf("port %d is open to the PUBLIC INTERNET through Funnel, and ts-autoserve did not open it, so the mapping is left as it is from now on, server or no server. To close it: tailscale funnel --https=%d off", port, port))
		}
		if grant.Empty() {
			continue
		}
		e := &entry{grant: grant, leaving: true}
		d.owned[port] = e
		// Keep it only if it still has a server and the config still wants that
		// port published: an exclusion added since the last run takes effect now
		// rather than whenever the server happens to stop.
		//
		// A port about to go public is not kept either: it comes back through
		// the same wait for an answer as a new one.
		l, up := listening[port]
		goingPublic := d.Cfg.Funnel[port] && !public[port]
		if grant.Mapping && published[port] && up && d.wanted(l) && !goingPublic {
			e.leaving, e.proc, e.source = false, l.Proc, l.Source
			kept = append(kept, port)
			slog.Info("re-adopted", "port", port, "proc", l.Proc)
		}
	}
	d.dirty = true
	d.releaseLeaving(ctx)
	d.refresh(ctx, kept)
	d.releaseLeaving(ctx)
	d.flush()
	return nil
}

// warn says something about a public port where the owner can see it: the log
// for one reading it, a notification for a daemon nobody is watching.
func (d *Daemon) warn(ctx context.Context, port int, text string) {
	slog.Warn(text, "port", port)
	if !d.DryRun {
		d.notify(ctx, notify.Event{Kind: "warning", Port: port, Text: text})
	}
}

// Abandon takes down what the last run left up, for a start that is refused:
// nobody would be watching those ports. As in reclaim, a state file that cannot
// be read closes every Funnel and nothing else.
func Abandon(ctx context.Context, pub Publisher, store Store) error {
	if err := abandon(ctx, pub, store); err != nil {
		return fmt.Errorf("cannot withdraw what the last run left up; it may still be reachable: %w", err)
	}
	return nil
}

func abandon(ctx context.Context, pub Publisher, store Store) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	rec, err := store.Load()
	if errors.Is(err, state.ErrNoRecord) {
		return nil
	}
	unreadable := err != nil
	if unreadable {
		public, err := pub.Funnelled(ctx)
		if err != nil {
			return err
		}
		rec = state.Record{}
		for port := range public {
			rec[port] = state.Grant{Funnel: true}
		}
	}
	if len(rec) == 0 {
		return nil
	}
	// As in reclaim, a Funnel the record does not name is the user's, and with
	// it the mapping. When that cannot be told, everything recorded goes.
	if public, err := pub.Funnelled(ctx); err == nil {
		for port, g := range rec {
			if public[port] && !g.Funnel {
				g.Mapping = false
				rec[port] = g
			}
		}
	}
	if err := pub.Release(ctx, rec); err != nil {
		return err
	}
	slog.Warn("not starting, so withdrew what the last run left up", "ports", slices.Sorted(maps.Keys(rec)), "only_funnel", unreadable)
	if unreadable {
		return nil // still no telling whose the mappings are
	}
	return store.Save(state.Record{})
}

// refresh brings the re-adopted mappings in line with today's config. What it no
// longer asks for, a Funnel or a service, must not stay until the server happens
// to stop. A port that cannot be brought in line is withdrawn.
func (d *Daemon) refresh(ctx context.Context, ports []int) {
	if len(ports) == 0 || d.DryRun {
		return
	}
	fail := func(err error) {
		slog.Error("cannot rewrite re-adopted mappings; withdrawing them", "ports", ports, "err", err)
		for _, port := range ports {
			if e := d.owned[port]; e != nil {
				e.leaving = true
			}
		}
	}
	held := d.grants()
	plan, err := d.Pub.Plan(ctx, ports, held)
	if err != nil {
		fail(err)
		return
	}
	excess := state.Record{}
	for _, port := range ports {
		over := state.Grant{Funnel: held[port].Funnel && !plan[port].Funnel}
		for _, s := range held[port].Services {
			if !slices.ContainsFunc(plan[port].Services, func(p state.Service) bool { return p.Name == s.Name }) {
				over.Services = append(over.Services, s)
			}
		}
		if !over.Empty() {
			excess[port] = over
		}
	}
	if len(excess) > 0 {
		if err := d.release(ctx, excess); err != nil {
			fail(err)
			return
		}
		// A service name that moves between two of these ports is free now.
		if plan, err = d.Pub.Plan(ctx, ports, held); err != nil {
			fail(err)
			return
		}
	}
	for _, port := range ports {
		d.owned[port].grant = plan[port]
	}
	if err := d.save(); err != nil {
		fail(fmt.Errorf("write state: %w", err))
		return
	}
	if _, err := d.publish(ctx, ports); err != nil {
		fail(err)
	}
}

// publish writes these mappings, leaving out any that turn out to be the
// user's, and reports the ones that went up. They are in the state file already.
func (d *Daemon) publish(ctx context.Context, ports []int) ([]int, error) {
	for len(ports) > 0 {
		plan := state.Record{}
		for _, port := range ports {
			plan[port] = d.owned[port].grant
		}
		err := d.Pub.Publish(ctx, plan)
		var taken *tsserve.TakenError
		if !errors.As(err, &taken) || !slices.Contains(ports, taken.Port) {
			return ports, err
		}
		slog.Info("leaving a mapping it did not create", "port", taken.Port)
		d.foreign[taken.Port] = true
		if e := d.owned[taken.Port]; e != nil {
			// The mapping is theirs. A Funnel or a service from before is not.
			e.grant.Mapping, e.leaving = false, true
			d.dirty = true
		}
		ports = slices.DeleteFunc(slices.Clone(ports), func(p int) bool { return p == taken.Port })
	}
	return nil, nil
}

// release takes these grants down, unless this is a dry run.
func (d *Daemon) release(ctx context.Context, rec state.Record) error {
	if len(rec) == 0 || d.DryRun {
		return nil
	}
	return d.Pub.Release(ctx, rec)
}

// releaseLeaving makes one attempt at everything that has to go. It stays in the
// state file until it has gone, for this run or the next one to try again.
func (d *Daemon) releaseLeaving(ctx context.Context) {
	// Apart, so that a service tailscaled will not stop advertising does not
	// hold back ports that have none.
	plain, withServices := state.Record{}, state.Record{}
	for port, e := range d.owned {
		if !e.leaving {
			continue
		}
		if len(e.grant.Services) == 0 {
			plain[port] = e.grant
		} else {
			withServices[port] = e.grant
		}
	}
	for _, rec := range []state.Record{plain, withServices} {
		if len(rec) == 0 {
			continue
		}
		ports := slices.Sorted(maps.Keys(rec))
		if d.DryRun {
			slog.Info("would withdraw", "ports", ports)
		} else if err := d.release(ctx, rec); err != nil {
			slog.Error("cannot withdraw; these ports may still be up; trying again on the next poll", "ports", ports, "err", err)
			continue
		} else {
			slog.Info("withdrew what was left up", "ports", ports)
		}
		for _, port := range ports {
			delete(d.owned, port)
		}
		d.dirty = true
	}
}

func (d *Daemon) remembered() (state.Record, error) {
	if d.Store == nil {
		return nil, nil
	}
	return d.Store.Load()
}

// save writes down everything the daemon has up.
func (d *Daemon) save() error {
	if d.Store == nil || d.DryRun {
		return nil
	}
	return d.Store.Save(d.grants())
}

// grants is everything the daemon has up, or may have.
func (d *Daemon) grants() state.Record {
	rec := state.Record{}
	for port, e := range d.owned {
		if !e.grant.Empty() {
			rec[port] = e.grant
		}
	}
	return rec
}

// flush writes the state file if what the daemon owns changed. A write that
// fails is tried again on the next poll.
func (d *Daemon) flush() {
	if !d.dirty {
		return
	}
	if err := d.save(); err != nil {
		slog.Warn("cannot write state", "err", err)
		return
	}
	d.dirty = false
}

// Poll runs one reconciliation pass.
func (d *Daemon) Poll(ctx context.Context) error {
	d.releaseLeaving(ctx)
	live, err := d.candidates(ctx)
	if err != nil {
		d.expirePublic(ctx)
		d.flush()
		return err
	}

	// First, so that a slow publish does not keep a public port up.
	d.withdrawGone(ctx, live)
	fresh := d.publishNew(ctx, live)
	d.flush()

	if !d.started {
		d.started = true
		if len(fresh) > 0 {
			d.notify(ctx, notify.Event{Kind: "start", Ports: fresh})
		}
	}
	return nil
}

// publishNew publishes the candidates we do not already own, in one batch, and
// returns the ports that went up.
func (d *Daemon) publishNew(ctx context.Context, live map[int]discover.Listener) []int {
	for port := range d.waiting {
		if _, ok := live[port]; !ok {
			delete(d.waiting, port) // stopped before it ever answered
		}
	}
	var fresh []int
	for port := range live {
		if e, ok := d.owned[port]; ok {
			// Who listens can change without the port ever closing.
			e.missing, e.proc, e.source = 0, live[port].Proc, live[port].Source
			continue
		}
		if d.foreign[port] {
			continue
		}
		fresh = append(fresh, port)
	}
	if len(fresh) == 0 {
		return nil
	}
	sort.Ints(fresh)
	if fresh = d.answering(ctx, fresh); len(fresh) == 0 {
		return nil
	}

	if d.DryRun {
		for _, port := range fresh {
			l := live[port]
			slog.Info("would publish", "port", port, "proc", l.Proc, "source", l.Source)
		}
		return nil
	}

	// A mapping that appeared since startup without us making it is the user's
	// too. Only worth a round trip when something new actually showed up.
	published, err := d.Pub.Published(ctx)
	if err != nil {
		slog.Warn("cannot read serve config", "err", err)
		return nil
	}
	keep := fresh[:0]
	for _, port := range fresh {
		if published[port] {
			d.foreign[port] = true
			slog.Info("leaving a mapping it did not create", "port", port)
			continue
		}
		keep = append(keep, port)
	}
	if fresh = keep; len(fresh) == 0 {
		return nil
	}

	// Apart, so that a service tailscaled will not advertise does not take down
	// the ports that have none.
	plan, err := d.Pub.Plan(ctx, fresh, d.grants())
	if err != nil {
		slog.Error("publish failed; trying again on the next poll", "ports", fresh, "err", err)
		return nil
	}
	var plain, withServices []int
	for _, port := range fresh {
		if len(plan[port].Services) == 0 {
			plain = append(plain, port)
		} else {
			withServices = append(withServices, port)
		}
	}
	fresh = append(d.putUp(ctx, plain, plan, live), d.putUp(ctx, withServices, plan, live)...)
	sort.Ints(fresh)
	for _, port := range fresh {
		l := live[port]
		url, _ := d.Pub.URL(ctx, port)
		slog.Info("published", "port", port, "proc", l.Proc, "url", url)
		// The first pass adopts whatever was already running; announcing each
		// one separately would mean a burst of messages on every restart.
		if d.started {
			d.notify(ctx, notify.Event{
				Kind: "up", Port: port, URL: url, Proc: l.Proc, Source: l.Source,
				Public: d.Cfg.Funnel[port], ServiceURL: d.serviceURL(ctx, port),
			})
		}
	}
	return fresh
}

// putUp publishes these ports in one batch and returns the ones that went up.
func (d *Daemon) putUp(ctx context.Context, ports []int, plan state.Record, live map[int]discover.Listener) []int {
	if len(ports) == 0 {
		return nil
	}
	// Written down first: a mapping the state file does not name looks like the
	// user's to every later run, so it could never be cleaned up.
	for _, port := range ports {
		l := live[port]
		d.owned[port] = &entry{proc: l.Proc, source: l.Source, grant: plan[port]}
	}
	d.dirty = true
	if err := d.save(); err != nil {
		slog.Error("cannot write state; publishing nothing until it can be written", "ports", ports, "err", err)
		for _, port := range ports {
			delete(d.owned, port)
		}
		return nil
	}
	up, err := d.publish(ctx, ports)
	for _, port := range ports {
		if !slices.Contains(up, port) || errors.Is(err, tsserve.ErrNotWritten) {
			delete(d.owned, port) // nothing of it went up
		}
	}
	if err == nil {
		return up
	}
	slog.Error("publish failed; trying again on the next poll", "ports", up, "err", err)
	// Any other failure can come after the serve config was written, so the
	// batch may be up, Funnel included.
	for _, port := range up {
		if e := d.owned[port]; e != nil {
			e.leaving = true
		}
	}
	d.releaseLeaving(ctx)
	return nil
}

// answering keeps the ports whose server answers. Up to maxProbes of those due
// are probed together, so one poll waits at most one probe timeout, and the
// ones asked longest ago go first, so every port gets its turn.
//
// A port that never answers HTTP may still be worth publishing -- a server
// that speaks something else, or a slow first build -- so after ReadyMaxWait
// it goes up anyway. Not on Funnel: nothing that has not answered goes public.
func (d *Daemon) answering(ctx context.Context, ports []int) []int {
	if d.Ready == nil {
		return ports
	}
	now := d.now()
	var due []int
	for _, port := range ports {
		w := d.waiting[port]
		if w == nil {
			w = &wait{since: now}
			d.waiting[port] = w
		}
		if !now.Before(w.next) {
			due = append(due, port)
		}
	}
	sort.SliceStable(due, func(i, j int) bool {
		return d.waiting[due[i]].next.Before(d.waiting[due[j]].next)
	})
	due = due[:min(len(due), maxProbes)]

	replies := make([]bool, len(due))
	var wg sync.WaitGroup
	for i, port := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies[i] = d.Ready(ctx, port)
		}()
	}
	wg.Wait()

	answered := map[int]bool{}
	for i, port := range due {
		w := d.waiting[port]
		answered[port] = replies[i]
		if !replies[i] {
			if !w.asked {
				slog.Info("listening but not answering yet; waiting", "port", port)
			}
			w.asked = true
			w.next = now.Add(probeDelay(now.Sub(w.since)))
		}
	}

	keep := ports[:0]
	for _, port := range ports {
		w := d.waiting[port]
		switch {
		case answered[port]:
			if w.asked {
				slog.Info("answering now", "port", port, "waited", now.Sub(w.since).Round(time.Second))
			}
		case !d.waitedOut(w.since):
			continue
		case d.Cfg.Funnel[port]:
			if !w.warned {
				w.warned = true
				slog.Warn("never answered HTTP; a Funnel port stays off until it does", "port", port, "waited", now.Sub(w.since).Round(time.Second))
			}
			continue
		default:
			slog.Warn("never answered HTTP; publishing anyway", "port", port, "waited", now.Sub(w.since).Round(time.Second))
		}
		delete(d.waiting, port)
		keep = append(keep, port)
	}
	return keep
}

// probeDelay is how long to leave a port that has been silent for this long.
func probeDelay(silent time.Duration) time.Duration {
	if silent < probeBackoffAfter {
		return 0
	}
	return min(silent/4, maxProbeInterval)
}

func (d *Daemon) waitedOut(since time.Time) bool {
	limit := d.Cfg.ReadyMaxWait
	return limit != nil && *limit > 0 && d.now().Sub(since) >= time.Duration(*limit)
}

func (d *Daemon) serviceURL(ctx context.Context, port int) string {
	if e := d.owned[port]; e == nil || len(e.grant.Services) == 0 {
		return ""
	}
	if n, ok := d.Pub.(ServiceNamer); ok {
		if u, ok := n.ServiceURL(ctx, port); ok {
			return u
		}
	}
	return ""
}

// withdrawGone drops the ports we own that have been absent for the grace
// period.
func (d *Daemon) withdrawGone(ctx context.Context, live map[int]discover.Listener) {
	expired := state.Record{}
	for port, e := range d.owned {
		if _, ok := live[port]; ok || e.leaving {
			continue
		}
		e.missing++
		if e.missing < d.Cfg.Grace {
			continue
		}
		expired[port] = e.grant
	}
	if len(expired) == 0 {
		return
	}
	ports := slices.Sorted(maps.Keys(expired))
	if err := d.release(ctx, expired); err != nil {
		slog.Error("withdraw failed", "ports", ports, "err", err)
		for _, port := range ports {
			// Part of it may be gone, so a server that comes back needs it
			// published again, not kept.
			d.owned[port].leaving = true
		}
		return
	}
	d.dirty = true
	for _, port := range ports {
		e := d.owned[port]
		delete(d.owned, port)
		if d.DryRun {
			slog.Info("would withdraw", "port", port)
			continue
		}
		slog.Info("withdrew", "port", port)
		d.notify(ctx, notify.Event{
			Kind: "down", Port: port, Proc: e.proc, Source: e.source,
		})
	}
}

// expirePublic is withdrawGone for a poll where no source answered. Nothing says
// whether any server still runs, which can wait for a tailnet-only port, but
// not for a public one.
func (d *Daemon) expirePublic(ctx context.Context) {
	assumed := map[int]discover.Listener{}
	for port := range d.owned {
		if d.Cfg.Funnel[port] {
			d.dropNow(port)
		} else {
			assumed[port] = discover.Listener{}
		}
	}
	d.withdrawGone(ctx, assumed)
}

// shutdown withdraws every mapping this run created, so a stopped daemon does
// not leave the tailnet serving ports nobody is watching.
func (d *Daemon) shutdown() {
	if len(d.owned) == 0 || d.DryRun {
		return // what a dry run re-adopted belongs to the real daemon
	}
	rec := state.Record{}
	for port, e := range d.owned {
		rec[port] = e.grant
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := d.release(ctx, rec); err != nil {
		// Leave the state file alone: the next run inherits the cleanup.
		slog.Warn("withdraw on shutdown failed", "ports", slices.Sorted(maps.Keys(rec)), "err", err)
		return
	}
	d.owned = map[int]*entry{}
	d.dirty = true
	d.flush()
}

// listening reports every local listener, before any policy is applied.
// reclaim needs the unfiltered view, because a port the config would not
// publish today may still be one this daemon published yesterday.
func (d *Daemon) listening(ctx context.Context) (map[int]discover.Listener, error) {
	out := map[int]discover.Listener{}
	var firstErr error
	answered := 0
	for _, src := range d.Sources {
		ls, err := src.Listeners(ctx)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("source %s: %w", src.Name(), err)
			}
			// Its ports count as missing, so a failure that lasts withdraws
			// them after the grace period and a passing one changes nothing.
			if !d.failing[src.Name()] {
				d.failing[src.Name()] = true
				slog.Warn("source failed; its ports count as gone until it answers", "source", src.Name(), "err", err)
			}
			continue
		}
		answered++
		if d.failing[src.Name()] {
			delete(d.failing, src.Name())
			slog.Info("source answers again", "source", src.Name())
		}
		for _, l := range ls {
			if _, dup := out[l.Port]; !dup {
				out[l.Port] = l
			}
		}
	}
	// A public port nobody vouches for does not get the grace period.
	if len(d.failing) > 0 {
		for port := range d.owned {
			if _, ok := out[port]; !ok && d.Cfg.Funnel[port] {
				d.dropNow(port)
			}
		}
	}
	// Docker alone knows which container a proxy on the host stands for, and
	// whether it opted out. Until it answers, such a port is not published.
	if d.failing[discover.DockerSource] {
		for port, l := range out {
			if l.MaybeDockerProxy() {
				slog.Debug("withheld until Docker answers; may be Docker's proxy", "port", port, "proc", l.Proc)
				delete(out, port)
				// A port Docker itself had named only waits out the failure. One
				// that was a host server may now be a container labelled to skip.
				if e := d.owned[port]; d.Cfg.Funnel[port] || e != nil && e.source != discover.DockerSource {
					d.dropNow(port)
				}
			}
		}
	} else if d.hasSource(discover.DockerSource) {
		// Docker answered but did not claim this proxy: its list is behind (a
		// cached answer, or a container that started between the two calls).
		// Publishing it now could put a container labelled to skip on Funnel.
		for port, l := range out {
			if l.Source != discover.DockerSource && l.DockerProxy() {
				slog.Debug("withheld until Docker names the container behind the proxy", "port", port, "proc", l.Proc)
				delete(out, port)
				if e := d.owned[port]; d.Cfg.Funnel[port] || e != nil && e.source != discover.DockerSource {
					d.dropNow(port)
				}
			}
		}
		d.withholdUnnamed(out)
	}
	// Only when no source answered is there nothing to go on. One that did,
	// even with nothing listening, is a real answer: without it, ports of a
	// failing Docker would stay published while nothing else listened.
	if answered == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// withholdUnnamed drops the host ports that may be Docker's proxy for a
// container Docker has not listed yet. One nobody claims for unnamedSettle is
// an ordinary server of another user's and goes on the tailnet. It never goes on
// Funnel: that would rest on a guess, and the wrong one makes an opted-out
// container public.
func (d *Daemon) withholdUnnamed(out map[int]discover.Listener) {
	seen := map[int]*unnamed{}
	for port, l := range out {
		if l.Source == discover.DockerSource || l.Proc != "" {
			continue
		}
		u := d.unnamed[port]
		if u == nil {
			u = &unnamed{since: d.now()}
		}
		seen[port] = u
		if d.Cfg.Funnel[port] {
			if !u.warned && d.now().Sub(u.since) >= unnamedSettle {
				u.warned = true
				slog.Warn("not opening a Funnel port whose process cannot be named: it may be Docker's proxy for a container labelled to skip. Run ts-autoserve as the user the server runs as, or set docker.enabled: false", "port", port)
			}
			delete(out, port)
			d.dropNow(port)
			continue
		}
		if d.now().Sub(u.since) < unnamedSettle {
			slog.Debug("withheld; may be Docker's proxy", "port", port)
			delete(out, port)
			if e := d.owned[port]; e != nil && e.source != discover.DockerSource && e.proc != "" {
				d.dropNow(port) // no longer the server it was
			}
			for _, src := range d.Sources {
				if r, ok := src.(Refresher); ok {
					r.Refresh() // an answer from before the port opened settles nothing
				}
			}
		}
	}
	d.unnamed = seen
}

func (d *Daemon) hasSource(name string) bool {
	return slices.ContainsFunc(d.Sources, func(src discover.Source) bool { return src.Name() == name })
}

// dropNow makes this poll withdraw a mapping without the grace period, which is
// for a server that restarts. Here something listens, and it may not be shared.
func (d *Daemon) dropNow(port int) {
	if e := d.owned[port]; e != nil {
		e.missing = d.Cfg.Grace
	}
}

// candidates asks every source what is listening and keeps what the policy wants.
func (d *Daemon) candidates(ctx context.Context) (map[int]discover.Listener, error) {
	all, err := d.listening(ctx)
	if err != nil {
		return nil, err
	}
	d.forgetAncestry(all)
	out := make(map[int]discover.Listener, len(all))
	for port, l := range all {
		if d.wanted(l) {
			out[port] = l
		} else if l.Skip {
			d.dropNow(port)
		}
	}
	return out, nil
}

// wanted applies the mode. Exclusions win over everything: a port listed there,
// or claimed by a container that opted out, is never published, however it
// was started.
func (d *Daemon) wanted(l discover.Listener) bool {
	if l.Skip || d.Cfg.Exclude.Has(l.Port) {
		return false
	}
	// A port listed for Funnel is asked for by name, whatever the mode.
	if d.Cfg.Funnel[l.Port] {
		return true
	}
	switch d.Cfg.Mode {
	case config.ModeDev:
		return d.Cfg.Dev.Has(l.Port)
	case config.ModeAgent:
		return d.wantsAgentPort(l)
	case config.ModeAll:
		return d.Cfg.Range.Has(l.Port)
	default:
		return d.Cfg.Dev.Has(l.Port) || d.wantsAgentPort(l)
	}
}

func (d *Daemon) wantsAgentPort(l discover.Listener) bool {
	if l.PID == 0 {
		return false
	}
	// An agent's own RPC sockets sit in the ephemeral range and are replaced on
	// every call, so publishing them means a URL that is gone before anyone can
	// open it, plus a notification each time. A dev server the agent starts
	// binds a stable low port and still gets through. dev_ports wins, for the
	// rare server that really does listen up there.
	if from := d.Cfg.AgentEphemeralFrom; from != nil && *from > 0 && l.Port >= *from && !d.Cfg.Dev.Has(l.Port) {
		return false
	}
	key := process{l.PID, l.Proc}
	if v, ok := d.ancestry[key]; ok {
		return v
	}
	v := d.spawned(l.PID)
	d.ancestry[key] = v
	return v
}

// forgetAncestry drops the verdicts of processes that no longer listen.
//
// Walking the ancestry costs one ps per parent on macOS, and the same ports are
// judged every poll; a process's ancestry does not change while it lives, so
// each one is walked once, when it first appears.
func (d *Daemon) forgetAncestry(live map[int]discover.Listener) {
	keep := make(map[process]bool, len(live))
	for _, l := range live {
		keep[process{l.PID, l.Proc}] = true
	}
	for key := range d.ancestry {
		if !keep[key] {
			delete(d.ancestry, key)
		}
	}
}

// notify renders an event's text and sends it, unless the config muted it.
func (d *Daemon) notify(ctx context.Context, ev notify.Event) {
	if len(d.Notifiers) == 0 || !d.Messages.Render(&ev) {
		return
	}
	notify.All(ctx, d.Notifiers, ev)
}
