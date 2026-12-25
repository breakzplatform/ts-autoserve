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
	// Publish writes nothing if one of the ports turns out to be the user's,
	// and says which with a *tsserve.TakenError.
	Publish(ctx context.Context, ports []int) error
	Withdraw(ctx context.Context, ports []int) error
	Published(ctx context.Context) (map[int]bool, error)
	// Funnelled reports the ports the serve config opens to the internet,
	// whatever made them so.
	Funnelled(ctx context.Context) (map[int]bool, error)
	// CloseFunnel takes these ports off the internet and leaves their mappings.
	CloseFunnel(ctx context.Context, ports []int) error
	URL(ctx context.Context, port int) (string, error)
}

// ServiceNamer is a Publisher that can also give a port its own name, a
// Tailscale Service; the "up" notification carries that URL too.
type ServiceNamer interface {
	ServiceURL(ctx context.Context, port int) (string, bool)
}

// ServiceKeeper is a Publisher whose services have to be told apart from the
// user's by a later run.
type ServiceKeeper interface {
	// Service reports the service that goes up with this port.
	Service(port int) (state.Service, bool)
	// Restore takes over the services an earlier run left, and takes down those
	// the config no longer asks for.
	Restore(ctx context.Context, services map[int]state.Service) error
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

	spawned  func(pid int) bool    // the ancestry walk; agent.Detector.Spawned
	ancestry map[process]bool      // spawned's verdict, for processes still listening
	owned    map[int]*entry        // ports this daemon published, by port
	foreign  map[int]bool          // published by someone else: never ours to touch
	waiting  map[int]*wait         // listening but not answering yet
	failing  map[string]bool       // sources whose last answer was an error
	closing  map[int]bool          // foreign, public, and Funnel not off yet
	unnamed  map[int]*unnamed      // host ports that may be Docker's proxy
	left     map[int]state.Service // services of an earlier run still to take down
	opened   map[int]bool          // Funnel ports of an earlier run, until rewritten under this config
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
	// unconfirmed marks a mapping left in an unknown shape by a write that
	// failed partway. It may be up, and may be public, so it stays the daemon's
	// to clean up: it is withdrawn before anything else happens to the port.
	unconfirmed bool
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
		closing:   map[int]bool{},
		unnamed:   map[int]*unnamed{},
		now:       time.Now,
	}
}

// Once runs a single pass: the startup cleanup and one poll.
func (d *Daemon) Once(ctx context.Context) error {
	if err := d.reclaim(ctx); err != nil {
		return err
	}
	return d.Poll(ctx)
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
// Only the ports the last run wrote down are the daemon's to clean up. One of
// those that is still listening is re-adopted; one whose server is gone is
// litter from a run that died, and goes. Everything else in the config belongs
// to the user -- a `tailscale serve` is persistent, and the server behind it is
// often stopped at the moment this daemon starts, so "nothing is listening on
// it" says nothing about who put it there. Those are remembered as foreign:
// never published over, never withdrawn.
//
// A port open to the internet is held to more. Ports are written down before
// they are published, so a public mapping the state file does not name is
// really the user's: it stays, with a warning naming it. A missing file counts
// as an empty one: every fresh install starts without it, and a Funnel there is
// almost always one the user opened by hand. Only a file that exists but cannot
// be read leaves nothing to show who made a public mapping, and being wrong in
// that direction is the expensive one, so it stops being public unless
// funnel_ports asks for it: Funnel goes off, the tailnet mapping stays, and the
// owner is told.
func (d *Daemon) reclaim(ctx context.Context) error {
	published, err := d.Pub.Published(ctx)
	if err != nil {
		return err
	}
	public, err := d.Pub.Funnelled(ctx)
	if err != nil {
		return err
	}
	rec, err := d.remembered()
	mine, opened := set(rec.Ports), set(rec.Funnel)
	d.opened = opened
	recorded := (err == nil || errors.Is(err, state.ErrNoRecord)) && d.Store != nil
	if err != nil && !errors.Is(err, state.ErrNoRecord) {
		slog.Warn("cannot read state; no mapping found now can be shown to be this daemon's", "err", err)
	}
	listening, err := d.listening(ctx)
	if err != nil {
		return err
	}

	d.restoreServices(ctx, rec.Services)

	found := maps.Clone(published)
	maps.Copy(found, public) // a Funnel flag can outlive its HTTPS mapping
	var stale, unclaimed []int
	for port := range found {
		if !mine[port] && (recorded || !public[port] || !d.Cfg.Funnel[port]) {
			d.foreign[port] = true
			switch {
			case public[port] && slices.Contains(rec.Closing, port):
				d.closing[port] = true
			case public[port] && recorded:
				d.warn(ctx, port, fmt.Sprintf("port %d is open to the PUBLIC INTERNET through Funnel on a mapping ts-autoserve did not create, so it is left as it is. To close it: tailscale funnel --https=%d off", port, port))
			case public[port]:
				unclaimed = append(unclaimed, port)
			}
			continue
		}
		if !mine[port] {
			d.warn(ctx, port, fmt.Sprintf("port %d is open to the PUBLIC INTERNET through Funnel, and with an unreadable state file nothing shows who opened it. funnel_ports lists it, so ts-autoserve takes it over: it stays public while its server runs, and goes when the server stops.", port))
		}
		if mine[port] && public[port] && !opened[port] {
			// The state file names every port before it goes public, so this
			// Funnel is the user's, and with it the mapping.
			d.foreign[port] = true
			d.warn(ctx, port, fmt.Sprintf("port %d is open to the PUBLIC INTERNET through Funnel, and ts-autoserve did not open it, so the mapping is left as it is from now on, server or no server. To close it: tailscale funnel --https=%d off", port, port))
			continue
		}
		// Ours. Keep it only if it still has a server and the config still
		// wants that port published: an exclusion added since the last run
		// takes effect now rather than whenever the server happens to stop.
		//
		// A port about to go public is not kept either: it comes back through
		// the same wait for an answer as a new one.
		goingPublic := d.Cfg.Funnel[port] && !public[port]
		if l, ok := listening[port]; ok && published[port] && d.wanted(l) && !goingPublic {
			d.owned[port] = &entry{proc: l.Proc, source: l.Source}
			slog.Info("re-adopted", "port", port, "proc", l.Proc)
			continue
		}
		stale = append(stale, port)
		if opened[port] && public[port] {
			// Withdraw leaves a mapping the user has changed, Funnel included.
			// The Funnel is still ours to close.
			d.closing[port] = true
		}
	}
	for port := range rec.Services {
		if mine[port] && !found[port] {
			stale = append(stale, port) // its own mapping is gone, its service may not be
		}
	}
	// Written down first, as for a new port: rewriting can put up a service. The
	// ports about to go stay in the file until they are gone.
	d.dirty = true
	err = d.save(stale...)
	if err == nil {
		err = d.refresh(ctx)
	}
	if err != nil {
		// Each may still carry the Funnel flag of the last run's config.
		slog.Error("cannot rewrite re-adopted mappings; withdrawing them until that works", "err", err)
		for _, e := range d.owned {
			e.unconfirmed = true
		}
	}
	d.closeUnclaimed(ctx, unclaimed)
	sort.Ints(stale)
	if len(stale) > 0 {
		if d.DryRun {
			slog.Info("would withdraw stale mappings", "ports", stale)
			return nil
		}
		if err := d.Pub.Withdraw(ctx, stale); err != nil {
			slog.Error("withdraw failed; trying again on the next poll", "ports", stale, "err", err)
			for _, port := range stale {
				d.owned[port] = &entry{unconfirmed: true}
			}
		} else {
			slog.Info("withdrew stale mappings", "ports", stale)
		}
	}
	d.dirty = true
	d.flush()
	return nil
}

// closeUnclaimed turns Funnel off for public ports nobody can be shown to own.
func (d *Daemon) closeUnclaimed(ctx context.Context, ports []int) {
	if len(ports) == 0 {
		return
	}
	sort.Ints(ports)
	if d.DryRun {
		slog.Warn("would turn Funnel off for public ports an unreadable state file cannot vouch for", "ports", ports)
		return
	}
	for _, port := range ports {
		d.closing[port] = true
		d.warn(ctx, port, fmt.Sprintf("port %d was open to the PUBLIC INTERNET through Funnel, and with an unreadable state file nothing shows who opened it. ts-autoserve is turning Funnel off for it and leaving the tailnet mapping. If you meant it to be public, open it again with tailscale funnel, or list it in funnel_ports; a mapping you open from now on is left alone.", port))
	}
	d.closeFunnels(ctx)
}

// closeFunnels makes one attempt at the ports still waiting for Funnel to go
// off. They stay in the state file until it works, so a run that dies first
// leaves the next one treating them as its own.
func (d *Daemon) closeFunnels(ctx context.Context) {
	if len(d.closing) == 0 || d.DryRun {
		return
	}
	ports := slices.Sorted(maps.Keys(d.closing))
	if err := d.Pub.CloseFunnel(ctx, ports); err != nil {
		slog.Error("cannot turn Funnel off; these ports are still public; trying again on the next poll", "ports", ports, "err", err)
		d.dirty = true
		return
	}
	d.closing = map[int]bool{}
	d.dirty = true
	slog.Info("turned Funnel off", "ports", ports)
}

// warn says something about a public port where the owner can see it: the log
// for one reading it, a notification for a daemon nobody is watching.
func (d *Daemon) warn(ctx context.Context, port int, text string) {
	slog.Warn(text, "port", port)
	if !d.DryRun {
		d.notify(ctx, notify.Event{Kind: "warning", Port: port, Text: text})
	}
}

// refresh writes the re-adopted mappings again, so whether each one is open
// to the internet follows today's funnel_ports. A port taken out of the list
// since the last run must not stay public until its server happens to stop.
func (d *Daemon) refresh(ctx context.Context) error {
	if len(d.owned) == 0 || d.DryRun {
		return nil
	}
	ports := make([]int, 0, len(d.owned))
	for port := range d.owned {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	if _, err := d.publish(ctx, ports); err != nil {
		return err
	}
	for _, port := range ports {
		delete(d.opened, port)
	}
	return nil
}

// publish writes these mappings, leaving out any that turn out to be the
// user's, and reports the ones that went up.
func (d *Daemon) publish(ctx context.Context, ports []int) ([]int, error) {
	for len(ports) > 0 {
		err := d.Pub.Publish(ctx, ports)
		var taken *tsserve.TakenError
		if !errors.As(err, &taken) || !slices.Contains(ports, taken.Port) {
			return ports, err
		}
		slog.Info("leaving a mapping it did not create", "port", taken.Port)
		d.foreign[taken.Port] = true
		if d.opened[taken.Port] {
			d.closing[taken.Port] = true // the mapping is theirs, the Funnel was ours
		}
		if d.owned[taken.Port] != nil {
			// Leaves the mapping, which is no longer ours, and takes back a
			// service that still is.
			if err := d.Pub.Withdraw(ctx, []int{taken.Port}); err != nil {
				slog.Error("cannot let go of a mapping the user changed; trying again on the next poll", "port", taken.Port, "err", err)
				d.owned[taken.Port].unconfirmed = true
			} else {
				delete(d.owned, taken.Port)
			}
		}
		d.dirty = true
		ports = slices.DeleteFunc(slices.Clone(ports), func(p int) bool { return p == taken.Port })
	}
	return nil, nil
}

func (d *Daemon) remembered() (state.Record, error) {
	if d.Store == nil {
		return state.Record{}, nil
	}
	return d.Store.Load()
}

// restoreServices hands the services an earlier run left to the publisher. If
// one that has to go does not, it is tried again on every poll.
func (d *Daemon) restoreServices(ctx context.Context, services map[int]state.Service) {
	keeper, ok := d.Pub.(ServiceKeeper)
	if !ok || len(services) == 0 || d.DryRun {
		return
	}
	if err := keeper.Restore(ctx, services); err != nil {
		slog.Error("cannot take down the services of an earlier run; trying again on the next poll", "err", err)
		d.left = services
		return
	}
	d.left = nil
	d.dirty = true
}

func set(ports []int) map[int]bool {
	out := make(map[int]bool, len(ports))
	for _, port := range ports {
		out[port] = true
	}
	return out
}

// save records what the daemon currently has published, plus any ports it is
// about to write, so a run that is killed rather than stopped still leaves the
// next one able to clean up after it.
func (d *Daemon) save(upcoming ...int) error {
	if d.Store == nil || d.DryRun {
		return nil
	}
	ports := slices.Clone(upcoming)
	for port := range d.owned {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	rec := state.Record{Ports: slices.Compact(ports), Closing: slices.Sorted(maps.Keys(d.closing))}
	keeper, _ := d.Pub.(ServiceKeeper)
	for _, port := range rec.Ports {
		if d.Cfg.Funnel[port] || d.opened[port] {
			rec.Funnel = append(rec.Funnel, port)
		}
		if keeper == nil {
			continue
		}
		if svc, ok := keeper.Service(port); ok {
			if rec.Services == nil {
				rec.Services = map[int]state.Service{}
			}
			rec.Services[port] = svc
		}
	}
	for port, svc := range d.left {
		if rec.Services == nil {
			rec.Services = map[int]state.Service{}
		}
		rec.Services[port] = svc
	}
	return d.Store.Save(rec)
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

// rollBack withdraws the mappings a failed write may have left up. One that goes
// is forgotten, so a port still wanted is published afresh on this same poll.
func (d *Daemon) rollBack(ctx context.Context) {
	var ports []int
	for port, e := range d.owned {
		if e.unconfirmed {
			ports = append(ports, port)
		}
	}
	if len(ports) == 0 {
		return
	}
	sort.Ints(ports)
	if err := d.Pub.Withdraw(ctx, ports); err != nil {
		slog.Error("cannot withdraw mappings a failed write may have left up", "ports", ports, "err", err)
		return
	}
	for _, port := range ports {
		delete(d.owned, port)
	}
	d.dirty = true
	slog.Info("withdrew mappings a failed write may have left up", "ports", ports)
}

// Poll runs one reconciliation pass.
func (d *Daemon) Poll(ctx context.Context) error {
	d.rollBack(ctx)
	d.closeFunnels(ctx)
	d.restoreServices(ctx, d.left)
	live, err := d.candidates(ctx)
	if err != nil {
		d.expirePublic(ctx)
		d.flush()
		return err
	}

	fresh := d.publishNew(ctx, live)
	d.withdrawGone(ctx, live)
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
			e.missing = 0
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

	// Written down first: a mapping the state file does not name looks like the
	// user's to every later run, so it could never be cleaned up.
	if err := d.save(fresh...); err != nil {
		slog.Error("cannot write state; publishing nothing until it can be written", "ports", fresh, "err", err)
		return nil
	}
	fresh, err = d.publish(ctx, fresh)
	if errors.Is(err, tsserve.ErrNotWritten) {
		slog.Error("publish failed; trying again on the next poll", "ports", fresh, "err", err)
		d.dirty = true
		return nil
	}
	if err != nil {
		// Publish can fail after writing the serve config, so the batch may be
		// up, Funnel included. It is taken down now and retried on the next
		// poll; if that fails too, the ports stay ours until it works.
		slog.Error("publish failed", "ports", fresh, "err", err)
		if err := d.Pub.Withdraw(ctx, fresh); err != nil {
			slog.Error("cannot withdraw after a failed publish", "ports", fresh, "err", err)
			for _, port := range fresh {
				l := live[port]
				d.owned[port] = &entry{proc: l.Proc, source: l.Source, unconfirmed: true}
			}
		}
		d.dirty = true
		return nil
	}
	d.dirty = d.dirty || len(fresh) > 0
	for _, port := range fresh {
		l := live[port]
		d.owned[port] = &entry{proc: l.Proc, source: l.Source}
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
	var expired []int
	for port, e := range d.owned {
		if _, ok := live[port]; ok || e.unconfirmed { // rollBack retries those
			continue
		}
		e.missing++
		if e.missing < d.Cfg.Grace {
			continue
		}
		expired = append(expired, port)
	}
	if len(expired) == 0 {
		return
	}
	sort.Ints(expired)
	if d.DryRun {
		slog.Info("would withdraw", "ports", expired)
		for _, port := range expired {
			delete(d.owned, port)
		}
		return
	}
	if err := d.Pub.Withdraw(ctx, expired); err != nil {
		slog.Error("withdraw failed", "ports", expired, "err", err)
		return
	}
	d.dirty = true
	for _, port := range expired {
		e := d.owned[port]
		delete(d.owned, port)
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
		if !d.Cfg.Funnel[port] {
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
	ports := make([]int, 0, len(d.owned))
	for port := range d.owned {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := d.Pub.Withdraw(ctx, ports); err != nil {
		// Leave the state file alone: the next run inherits the cleanup.
		slog.Warn("withdraw on shutdown failed", "ports", ports, "err", err)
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
	// Docker alone knows which container a proxy on the host stands for, and
	// whether it opted out. Until it answers, such a port is not published.
	if d.failing[discover.DockerSource] {
		for port, l := range out {
			if l.MaybeDockerProxy() {
				slog.Debug("withheld until Docker answers; may be Docker's proxy", "port", port, "proc", l.Proc)
				delete(out, port)
				// A port Docker itself had named only waits out the failure. One
				// that was a host server has been taken over by a container.
				if e := d.owned[port]; d.Cfg.Funnel[port] || e != nil && e.source != discover.DockerSource && l.DockerProxy() {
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
				if d.Cfg.Funnel[port] {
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
