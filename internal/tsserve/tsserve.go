// Package tsserve publishes local ports on the tailnet.
//
// It talks to tailscaled over the local API instead of shelling out to the
// tailscale binary: one round trip per change, and the serve config is read
// back as a struct, so the daemon can tell its own mappings from the ones a
// human set up by hand.
package tsserve

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"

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

	// Neither set says more than this run has seen. Serve config records no
	// author, so a service set up by hand exactly as this client would write it
	// is taken for this client's.
	otherService     map[tailcfg.ServiceName]bool // the name serves something else
	advertisedByHand map[tailcfg.ServiceName]bool // was in the pref before this client wrote the service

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
func New() *Client {
	return &Client{
		otherService:     map[tailcfg.ServiceName]bool{},
		advertisedByHand: map[tailcfg.ServiceName]bool{},
	}
}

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
	if !ok || c.otherService[svc] {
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
		return fmt.Errorf("Tailscale Services need this machine to be a tagged node, and it is not (see https://tailscale.com/kb/1552/tailscale-services)")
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

// Publish serves https://<node>:<port>/ as a proxy to 127.0.0.1:<port>.
//
// Every port goes in on one read-modify-write: a service that opens five ports
// at once is one round trip to tailscaled and one node update on the tailnet,
// not five, and nothing the user changes in between can be clobbered halfway.
//
// An error does not mean nothing changed: advertising a service comes after the
// write, so the ports may already be served, on Funnel too. The caller has to
// treat them as possibly up.
//
// A service name that already serves something else is left as it is, with a
// warning, and the port is published without it.
func (c *Client) Publish(ctx context.Context, ports []int) error {
	var written []tailcfg.ServiceName
	err := c.mutate(ctx, ports, func(sc *ipn.ServeConfig, hp ipn.HostPort, port int) {
		if sc.TCP == nil {
			sc.TCP = map[uint16]*ipn.TCPPortHandler{}
		}
		sc.TCP[uint16(port)] = &ipn.TCPPortHandler{HTTPS: true}
		if sc.Web == nil {
			sc.Web = map[ipn.HostPort]*ipn.WebServerConfig{}
		}
		sc.Web[hp] = &ipn.WebServerConfig{
			Handlers: map[string]*ipn.HTTPHandler{
				"/": {Proxy: fmt.Sprintf("http://127.0.0.1:%d", port)},
			},
		}
		if c.Funnel[port] {
			if sc.AllowFunnel == nil {
				sc.AllowFunnel = map[ipn.HostPort]bool{}
			}
			sc.AllowFunnel[hp] = true
		} else {
			closeFunnel(sc, port)
		}
		if svc, ok := c.Services[port]; ok {
			switch existing := sc.Services[svc]; {
			case existing == nil:
				delete(c.otherService, svc)
				written = append(written, svc)
				if sc.Services == nil {
					sc.Services = map[tailcfg.ServiceName]*ipn.ServiceConfig{}
				}
				sc.Services[svc] = c.serviceConfig(svc, port)
			case reflect.DeepEqual(existing, c.serviceConfig(svc, port)):
				delete(c.otherService, svc)
			default:
				c.otherService[svc] = true
				slog.Warn("this service name already serves something else; leaving it, and publishing the port without it", "service", svc, "port", port)
			}
		}
	})
	if err != nil {
		return err
	}
	return c.advertise(ctx, c.servicesOf(ports), nil, written)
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

// servicesOf lists the services of these ports that are this client's to manage.
func (c *Client) servicesOf(ports []int) []tailcfg.ServiceName {
	var out []tailcfg.ServiceName
	for _, port := range ports {
		if svc, ok := c.Services[port]; ok && !c.otherService[svc] {
			out = append(out, svc)
		}
	}
	return out
}

// advertise adds and removes services in the node's AdvertiseServices pref,
// which is what tells the tailnet this node is serving them. Services it is
// not asked about, including ones the user advertises by hand, stay as they
// are. One in written whose name is already in the pref was put there by someone
// else, so it stays when the port goes.
func (c *Client) advertise(ctx context.Context, add, remove, written []tailcfg.ServiceName) error {
	if len(add) == 0 && len(remove) == 0 {
		return nil
	}
	prefs, err := c.lc.GetPrefs(ctx)
	if err != nil {
		return fmt.Errorf("get prefs: %w", err)
	}
	for _, svc := range written {
		if slices.Contains(prefs.AdvertiseServices, svc.String()) {
			c.advertisedByHand[svc] = true
		}
	}
	want := slices.Clone(prefs.AdvertiseServices)
	for _, svc := range add {
		if !slices.Contains(want, svc.String()) {
			want = append(want, svc.String())
		}
	}
	want = slices.DeleteFunc(want, func(s string) bool {
		return slices.Contains(remove, tailcfg.ServiceName(s)) && !c.advertisedByHand[tailcfg.ServiceName(s)]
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

// Withdraw removes the mappings for these ports, leaving the rest of the
// config alone, a service that serves something else included.
func (c *Client) Withdraw(ctx context.Context, ports []int) error {
	err := c.mutate(ctx, ports, func(sc *ipn.ServeConfig, hp ipn.HostPort, port int) {
		delete(sc.TCP, uint16(port))
		delete(sc.Web, hp)
		closeFunnel(sc, port)
		svc, ok := c.Services[port]
		if !ok {
			return
		}
		switch existing := sc.Services[svc]; {
		case existing == nil:
		case reflect.DeepEqual(existing, c.serviceConfig(svc, port)):
			delete(sc.Services, svc)
		default:
			c.otherService[svc] = true
		}
	})
	if err != nil {
		return err
	}
	return c.advertise(ctx, nil, c.servicesOf(ports), nil)
}

// closeFunnel matches on the port alone: an entry written under an earlier name
// of this node is just as public.
func closeFunnel(sc *ipn.ServeConfig, port int) {
	for hp := range sc.AllowFunnel {
		if p, ok := funnelPort(hp); ok && p == port {
			delete(sc.AllowFunnel, hp)
		}
	}
}

func funnelPort(hp ipn.HostPort) (int, bool) {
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
		if port, ok := funnelPort(hp); ok && open {
			out[port] = true
		}
	}
	return out, nil
}

// CloseFunnel takes these ports off the internet. Their mappings stay, reachable
// from the tailnet.
func (c *Client) CloseFunnel(ctx context.Context, ports []int) error {
	return c.mutate(ctx, ports, func(sc *ipn.ServeConfig, _ ipn.HostPort, port int) {
		closeFunnel(sc, port)
	})
}

// Published reports the ports this node currently serves over HTTPS.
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
		if h != nil && h.HTTPS {
			out[int(port)] = true
		}
	}
	return out, nil
}

func (c *Client) mutate(ctx context.Context, ports []int, fn func(*ipn.ServeConfig, ipn.HostPort, int)) error {
	if len(ports) == 0 {
		return nil
	}
	host, err := c.DNSName(ctx)
	if err != nil {
		return err
	}
	sc, err := c.lc.GetServeConfig(ctx)
	if err != nil {
		return fmt.Errorf("get serve config: %w", err)
	}
	if sc == nil {
		sc = &ipn.ServeConfig{}
	}
	for _, port := range ports {
		fn(sc, ipn.HostPort(fmt.Sprintf("%s:%d", host, port)), port)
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
