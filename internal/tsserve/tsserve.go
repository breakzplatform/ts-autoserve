// Package tsserve publishes local ports on the tailnet.
//
// It talks to tailscaled over the local API instead of shelling out to the
// tailscale binary: one round trip per change, and the serve config is read
// back as a struct, so the daemon can tell its own mappings from the ones a
// human set up by hand.
package tsserve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/status"
	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/tailcfg"
)

// Client publishes and withdraws HTTPS proxies for local ports.
type Client struct {
	// Funnel lists the ports Publish opens to the public internet. Every
	// other port it publishes is made tailnet-only, even one a previous run
	// had made public.
	Funnel map[int]bool
	// Services gives a port its own name: Publish also serves it as that
	// Tailscale Service, at https://<name>.<tailnet>.ts.net/, and advertises
	// the service; Withdraw takes both back.
	Services map[int]tailcfg.ServiceName

	lc      local.Client
	dnsSuf  string // cached MagicDNS name, e.g. "laptop.example-tailnet.ts.net"
	tailnet string // cached MagicDNS suffix, e.g. "example-tailnet.ts.net"
}

// NewAt returns a client bound to the tailscaled listening on this socket.
func NewAt(socket string) *Client {
	c := New()
	c.lc.Socket = socket
	c.lc.UseSocketOnly = true
	c.lc.OmitAuth = true
	return c
}

// New returns a client bound to the local tailscaled.
func New() *Client { return &Client{} }

// DNSName returns this node's MagicDNS name without the trailing dot.
func (c *Client) DNSName(ctx context.Context) (string, error) {
	if c.dnsSuf != "" {
		return c.dnsSuf, nil
	}
	st, err := c.lc.Status(ctx)
	if err != nil {
		return "", fmt.Errorf("tailscale status: %w", err)
	}
	if st.Self == nil || st.Self.DNSName == "" {
		return "", fmt.Errorf("this node has no MagicDNS name yet")
	}
	c.dnsSuf = strings.TrimSuffix(st.Self.DNSName, ".")
	if st.CurrentTailnet != nil {
		c.tailnet = strings.TrimSuffix(st.CurrentTailnet.MagicDNSSuffix, ".")
	}
	if c.tailnet == "" {
		_, c.tailnet, _ = strings.Cut(c.dnsSuf, ".") // laptop.<suffix>
	}
	return c.dnsSuf, nil
}

// serviceHost is the name a service answers to, e.g. "web.example-tailnet.ts.net".
func (c *Client) serviceHost(svc tailcfg.ServiceName) string {
	return svc.WithoutPrefix() + "." + c.tailnet
}

// ServiceURL is where a port given a service can also be reached.
func (c *Client) ServiceURL(ctx context.Context, port int) (string, bool) {
	svc, ok := c.Services[port]
	if !ok {
		return "", false
	}
	if _, err := c.DNSName(ctx); err != nil {
		return "", false
	}
	return fmt.Sprintf("https://%s/", c.serviceHost(svc)), true
}

// CheckServices reports why this node cannot host Tailscale Services, if it
// cannot. Tailscale only lets tagged nodes be service hosts; a laptop logged
// in as a person is not one until it is given a tag.
func (c *Client) CheckServices(ctx context.Context) error {
	st, err := c.lc.Status(ctx)
	if err != nil {
		return fmt.Errorf("tailscale status: %w", err)
	}
	if st.Self == nil || st.Self.Tags == nil || st.Self.Tags.Len() == 0 {
		return fmt.Errorf("services: this machine must be a tagged node, and it is not (see https://tailscale.com/kb/1552/tailscale-services)")
	}
	return nil
}

// URL is where a published port can be reached from the tailnet.
func (c *Client) URL(ctx context.Context, port int) (string, error) {
	host, err := c.DNSName(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("https://%s:%d/", host, port), nil
}

// Plan reports what Publish would put up for these ports, for the caller to
// write down first. held is what the caller has up already. Any other service
// there, or advertisement, is the user's: a name that is taken is left out, and
// advertising that is on is not the caller's to turn off.
func (c *Client) Plan(ctx context.Context, ports []int, held state.Record) (state.Record, error) {
	rec := state.Record{}
	for _, port := range ports {
		rec[port] = state.Grant{Mapping: true, Funnel: c.Funnel[port]}
	}
	if !slices.ContainsFunc(ports, func(port int) bool { return c.Services[port] != "" }) {
		return rec, nil
	}
	sc, err := c.lc.GetServeConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("get serve config: %w", err)
	}
	if sc == nil {
		sc = &ipn.ServeConfig{}
	}
	if _, err := c.DNSName(ctx); err != nil { // names the services too
		return nil, err
	}
	prefs, err := c.lc.GetPrefs(ctx)
	if err != nil {
		return nil, fmt.Errorf("get prefs: %w", err)
	}
	for _, port := range ports {
		svc, ok := c.Services[port]
		if !ok {
			continue
		}
		s := state.Service{Name: svc.String()}
		ours := slices.ContainsFunc(held[port].Services, func(h state.Service) bool { return h.Name == s.Name })
		if sc.Services[svc] != nil && (!ours || !c.serviceFree(sc, svc, port)) {
			slog.Warn("this service name is already in use; leaving it, and publishing the port without it", "service", svc, "port", port)
			continue
		}
		s.Advertised = !slices.Contains(prefs.AdvertiseServices, s.Name)
		for _, g := range held { // on another port too, if the name is moving
			s.Advertised = s.Advertised || slices.Contains(g.Services, state.Service{Name: s.Name, Advertised: true})
		}
		g := rec[port]
		g.Services = []state.Service{s}
		rec[port] = g
	}
	return rec, nil
}

// Publish serves https://<node>:<port>/ as a proxy to 127.0.0.1:<port>, with
// the Funnel and the services the plan gives each port and no others.
//
// Every port goes in on one read-modify-write: a service that opens five ports
// at once is one round trip to tailscaled and one node update on the tailnet,
// not five, and nothing the user changes in between can be clobbered halfway.
//
// A port that already serves anything Publish would not have written belongs to
// the user: nothing in the batch is published, and the error is a *TakenError.
// Unless the error is an ErrNotWritten, the ports may be up all the same, on
// Funnel too: advertising a service comes after the write.
//
// A service name the user took since the plan was made fails the whole batch,
// for the caller to plan again.
func (c *Client) Publish(ctx context.Context, plan state.Record) error {
	var add []tailcfg.ServiceName
	err := c.mutate(ctx, slices.Sorted(maps.Keys(plan)), func(sc *ipn.ServeConfig, hp ipn.HostPort, port int) error {
		if !plan[port].Mapping {
			return fmt.Errorf("port %d is planned without a mapping", port)
		}
		if !free(sc, port) && !written(sc, port) {
			return &TakenError{Port: port}
		}
		removeWeb(sc, port)
		if sc.TCP == nil {
			sc.TCP = map[uint16]*ipn.TCPPortHandler{}
		}
		sc.TCP[uint16(port)] = &ipn.TCPPortHandler{HTTPS: true}
		if sc.Web == nil {
			sc.Web = map[ipn.HostPort]*ipn.WebServerConfig{}
		}
		sc.Web[hp] = webConfig(port)
		closeFunnel(sc, port)
		if plan[port].Funnel {
			if sc.AllowFunnel == nil {
				sc.AllowFunnel = map[ipn.HostPort]bool{}
			}
			sc.AllowFunnel[hp] = true
		}
		for _, s := range plan[port].Services {
			svc := tailcfg.ServiceName(s.Name)
			if !c.serviceFree(sc, svc, port) {
				return fmt.Errorf("service %s was taken since it was planned for port %d", svc, port)
			}
			if sc.Services == nil {
				sc.Services = map[tailcfg.ServiceName]*ipn.ServiceConfig{}
			}
			sc.Services[svc] = c.serviceConfig(svc, port)
			if s.Advertised {
				add = append(add, svc)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return c.advertise(ctx, add, nil)
}

// Release takes down what the record names, and nothing else. A mapping or a
// service that is no longer what Publish wrote was changed by the user and
// stays, but a Funnel the daemon opened is closed even then.
// Releasing what is already gone is not an error.
func (c *Client) Release(ctx context.Context, rec state.Record) error {
	var gone []tailcfg.ServiceName
	err := c.mutate(ctx, slices.Sorted(maps.Keys(rec)), func(sc *ipn.ServeConfig, _ ipn.HostPort, port int) error {
		g := rec[port]
		if g.Funnel {
			closeFunnel(sc, port)
		}
		if g.Mapping && written(sc, port) {
			delete(sc.TCP, uint16(port))
			removeWeb(sc, port)
			closeFunnel(sc, port) // it would pass to whatever is served here next
		}
		for _, s := range g.Services {
			svc := tailcfg.ServiceName(s.Name)
			if !c.serviceFree(sc, svc, port) {
				continue
			}
			delete(sc.Services, svc)
			if s.Advertised {
				gone = append(gone, svc)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return c.advertise(ctx, nil, gone)
}

// TakenError says a port serves something this client did not write.
type TakenError struct{ Port int }

func (e *TakenError) Error() string {
	return fmt.Sprintf("port %d already serves something ts-autoserve did not write", e.Port)
}

// ErrNotWritten marks a failure that is certain to have left the serve config
// as it was, so there is nothing to take back.
var ErrNotWritten = errors.New("serve config not changed")

// webConfig is the whole of what Publish writes for a port's web server.
func webConfig(port int) *ipn.WebServerConfig {
	return &ipn.WebServerConfig{Handlers: map[string]*ipn.HTTPHandler{
		"/": {Proxy: fmt.Sprintf("http://127.0.0.1:%d", port)},
	}}
}

// webHosts lists the web entries on a port. There can be one under an earlier
// name of this node, which goes on answering to nobody but counts as the port's.
func webHosts(sc *ipn.ServeConfig, port int) []ipn.HostPort {
	var out []ipn.HostPort
	for hp := range sc.Web {
		if p, ok := hostPort(hp); ok && p == port {
			out = append(out, hp)
		}
	}
	return out
}

func removeWeb(sc *ipn.ServeConfig, port int) {
	for _, hp := range webHosts(sc, port) {
		delete(sc.Web, hp)
	}
}

// free reports that nothing is served on the port, a `tailscale serve` running
// in the foreground included.
func free(sc *ipn.ServeConfig, port int) bool {
	for _, fg := range sc.Foreground {
		if fg != nil && fg.TCP[uint16(port)] != nil {
			return false
		}
	}
	return sc.TCP[uint16(port)] == nil && len(webHosts(sc, port)) == 0
}

// written reports that the port serves exactly what Publish writes. A state
// file proves a port was published by the daemon, not that nobody has changed
// its mapping since.
func written(sc *ipn.ServeConfig, port int) bool {
	hosts := webHosts(sc, port)
	for _, hp := range hosts {
		if !reflect.DeepEqual(sc.Web[hp], webConfig(port)) {
			return false
		}
	}
	return len(hosts) > 0 && reflect.DeepEqual(sc.TCP[uint16(port)], &ipn.TCPPortHandler{HTTPS: true})
}

// serviceConfig is the whole of what Publish writes for a service, which is also
// how Withdraw recognises it.
func (c *Client) serviceConfig(svc tailcfg.ServiceName, port int) *ipn.ServiceConfig {
	return &ipn.ServiceConfig{
		TCP: map[uint16]*ipn.TCPPortHandler{443: {HTTPS: true}},
		Web: map[ipn.HostPort]*ipn.WebServerConfig{
			ipn.HostPort(c.serviceHost(svc) + ":443"): {Handlers: map[string]*ipn.HTTPHandler{
				"/": {Proxy: fmt.Sprintf("http://127.0.0.1:%d", port)},
			}},
		},
	}
}

// serviceFree reports that the name serves nothing, or what Publish would write.
func (c *Client) serviceFree(sc *ipn.ServeConfig, svc tailcfg.ServiceName, port int) bool {
	existing := sc.Services[svc]
	return existing == nil || reflect.DeepEqual(existing, c.serviceConfig(svc, port))
}

// advertise adds and removes services in the node's AdvertiseServices pref,
// which is what tells the tailnet this node is serving them. The others stay as
// they are.
func (c *Client) advertise(ctx context.Context, add, remove []tailcfg.ServiceName) error {
	if len(add) == 0 && len(remove) == 0 {
		return nil
	}
	prefs, err := c.lc.GetPrefs(ctx)
	if err != nil {
		return fmt.Errorf("get prefs: %w", err)
	}
	want := slices.Clone(prefs.AdvertiseServices)
	for _, svc := range add {
		if !slices.Contains(want, svc.String()) {
			want = append(want, svc.String())
		}
	}
	want = slices.DeleteFunc(want, func(s string) bool {
		return slices.Contains(remove, tailcfg.ServiceName(s))
	})
	if slices.Equal(want, prefs.AdvertiseServices) {
		return nil
	}
	if _, err := c.lc.EditPrefs(ctx, &ipn.MaskedPrefs{
		AdvertiseServicesSet: true,
		Prefs:                ipn.Prefs{AdvertiseServices: want},
	}); err != nil {
		return fmt.Errorf("advertise services: %w", err)
	}
	return nil
}

// CheckFunnel reports why Funnel cannot serve these ports, if it cannot:
// HTTPS off for the tailnet, no "funnel" node attribute in the tailnet
// policy, or a port the policy does not open. It is the check the tailscale
// CLI makes before `tailscale funnel`.
func (c *Client) CheckFunnel(ctx context.Context, ports []int) error {
	st, err := c.lc.Status(ctx)
	if err != nil {
		return fmt.Errorf("tailscale status: %w", err)
	}
	if st.Self == nil {
		return fmt.Errorf("tailscale status: no self node")
	}
	for _, port := range ports {
		if err := ipn.CheckFunnelAccess(uint16(port), st.Self); err != nil {
			return fmt.Errorf("funnel on port %d: %w", port, err)
		}
	}
	return nil
}

// closeFunnel matches on the port alone: an entry written under an earlier name
// of this node is just as public.
func closeFunnel(sc *ipn.ServeConfig, port int) {
	for hp := range sc.AllowFunnel {
		if p, ok := hostPort(hp); ok && p == port {
			delete(sc.AllowFunnel, hp)
		}
	}
}

func hostPort(hp ipn.HostPort) (int, bool) {
	_, s, err := net.SplitHostPort(string(hp))
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(s)
	return port, err == nil
}

// Funnelled reports the ports the serve config opens to the internet.
func (c *Client) Funnelled(ctx context.Context) (map[int]bool, error) {
	sc, err := c.lc.GetServeConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("get serve config: %w", err)
	}
	out := map[int]bool{}
	if sc == nil {
		return out, nil
	}
	for hp, open := range sc.AllowFunnel {
		if port, ok := hostPort(hp); ok && open {
			out[port] = true
		}
	}
	return out, nil
}

// Published reports the ports this node currently serves, over any protocol: a
// port taken by raw TCP is as taken as one serving HTTPS.
func (c *Client) Published(ctx context.Context) (map[int]bool, error) {
	sc, err := c.lc.GetServeConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("get serve config: %w", err)
	}
	out := map[int]bool{}
	if sc == nil {
		return out, nil
	}
	for port, h := range sc.TCP {
		if h != nil {
			out[int(port)] = true
		}
	}
	for _, fg := range sc.Foreground {
		if fg == nil {
			continue
		}
		for port := range fg.TCP {
			out[int(port)] = true
		}
	}
	return out, nil
}

// mutate applies fn to each port and writes the result once. If fn fails, or
// the config changed since it was read, nothing is written and the error is an
// ErrNotWritten. Any other error leaves that open.
func (c *Client) mutate(ctx context.Context, ports []int, fn func(*ipn.ServeConfig, ipn.HostPort, int) error) error {
	if len(ports) == 0 {
		return nil
	}
	host, err := c.DNSName(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotWritten, err)
	}
	sc, err := c.lc.GetServeConfig(ctx)
	if err != nil {
		return fmt.Errorf("%w: get serve config: %w", ErrNotWritten, err)
	}
	if sc == nil {
		sc = &ipn.ServeConfig{}
	}
	for _, port := range ports {
		if err := fn(sc, ipn.HostPort(fmt.Sprintf("%s:%d", host, port)), port); err != nil {
			return fmt.Errorf("%w: %w", ErrNotWritten, err)
		}
	}
	// Hand back nil rather than an empty map, so withdrawing the last port
	// leaves the serve config as clean as it was before the daemon ran.
	if len(sc.TCP) == 0 {
		sc.TCP = nil
	}
	if len(sc.Web) == 0 {
		sc.Web = nil
	}
	if len(sc.AllowFunnel) == 0 {
		sc.AllowFunnel = nil
	}
	if len(sc.Services) == 0 {
		sc.Services = nil
	}
	if err := c.lc.SetServeConfig(ctx, sc); err != nil {
		if local.IsPreconditionsFailedError(err) {
			return fmt.Errorf("%w: it changed while being updated: %w", ErrNotWritten, err)
		}
		return fmt.Errorf("set serve config: %w", err)
	}
	return nil
}

// Serving lists the HTTPS ports this node serves, with the proxy target of
// each. It only reads the serve config.
func (c *Client) Serving(ctx context.Context) ([]status.Published, error) {
	host, err := c.DNSName(ctx)
	if err != nil {
		return nil, err
	}
	sc, err := c.lc.GetServeConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("get serve config: %w", err)
	}
	var out []status.Published
	if sc == nil {
		return out, nil
	}
	// A service serving the same proxy target as a node port is that port's
	// own name, whoever set it up.
	serviceURL := map[string]string{}
	for _, svc := range sc.Services {
		if svc == nil {
			continue
		}
		for hp, web := range svc.Web {
			if root := web.Handlers["/"]; root != nil && root.Proxy != "" {
				host, port, _ := strings.Cut(string(hp), ":")
				u := "https://" + host + "/"
				if port != "443" {
					u = "https://" + string(hp) + "/"
				}
				serviceURL[root.Proxy] = u
			}
		}
	}
	for port, h := range sc.TCP {
		if h == nil || !h.HTTPS {
			continue
		}
		hp := ipn.HostPort(fmt.Sprintf("%s:%d", host, port))
		p := status.Published{Port: int(port), Funnel: sc.AllowFunnel[hp]}
		if web := sc.Web[hp]; web != nil {
			if root := web.Handlers["/"]; root != nil {
				p.Proxy = root.Proxy
				p.ServiceURL = serviceURL[root.Proxy]
			}
		}
		out = append(out, p)
	}
	return out, nil
}
