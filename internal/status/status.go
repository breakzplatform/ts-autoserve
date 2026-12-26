// Package status builds the report behind `ts-autoserve status`.
//
// The report is read-only: it describes what tailscaled publishes, which local
// process answers behind each port, and whether the user service runs. It
// never touches the serve config. The JSON form is a contract for scripts and
// agents: fields may be added, but a field is never removed or changed in
// meaning without bumping Version.
package status

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

// Version is the schema version of the JSON report.
const Version = 1

// Report is everything `status` knows.
type Report struct {
	Version   int        `json:"version"`
	Node      string     `json:"node"`
	Endpoints []Endpoint `json:"endpoints"`
	Service   Service    `json:"service"`
}

// Endpoint is one HTTPS port tailscaled serves on this node.
type Endpoint struct {
	Port int    `json:"port"`
	URL  string `json:"url"`
	// Proxy is where the port forwards to, empty for a mapping that is not a
	// plain reverse proxy.
	Proxy string `json:"proxy"`
	// Managed is true when ts-autoserve published the port, false for a
	// mapping set up by hand.
	Managed bool `json:"managed"`
	// Funnel is true when the port is open to the public internet through
	// Funnel, not only to the tailnet.
	Funnel bool `json:"funnel"`
	// ServiceURL is the port's own name, when a Tailscale Service serves the
	// same local target: https://web.<tailnet>.ts.net/. Empty otherwise.
	ServiceURL string `json:"service_url"`
	// Process is what listens on the local port the mapping forwards to. Nil
	// when nothing local listens there: the server is stopped, or the mapping
	// does not point at a loopback port.
	Process *Process `json:"process"`
	// Source is where discovery found that process: "host" for the machine's
	// own sockets, "docker" for a port a container publishes. Empty when
	// Process is nil.
	Source string `json:"source"`
}

// Process is a local process listening on a port.
type Process struct {
	// PID is 0 when the OS does not say who owns the socket, as ss does for
	// another user's process.
	PID int `json:"pid"`
	// Name is the command name as lsof or ss report it, or the container
	// name for a Docker port; empty when unknown.
	Name string `json:"name"`
}

// Listening is what discovery found on a local port.
type Listening struct {
	Process Process
	Source  string // "host" or "docker"
}

// Service is the state of the OS user service.
type Service struct {
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Detail    string `json:"detail"`
	File      string `json:"file"`
}

// Published is a port served over HTTPS and where it forwards to.
type Published struct {
	Port   int
	Proxy  string
	Funnel bool // also open to the public internet
	// ServiceURL is the Tailscale Service that serves the same target, if any.
	ServiceURL string
}

// Build assembles a report. managed is the set of ports the daemon published;
// listening maps each local listening port to its process and source, as the
// daemon's own discovery reports it.
func Build(node string, published []Published, managed map[int]bool, listening map[int]Listening, svc Service) Report {
	endpoints := make([]Endpoint, 0, len(published))
	for _, p := range published {
		e := Endpoint{
			Port:       p.Port,
			URL:        fmt.Sprintf("https://%s:%d/", node, p.Port),
			Proxy:      p.Proxy,
			Managed:    managed[p.Port],
			Funnel:     p.Funnel,
			ServiceURL: p.ServiceURL,
		}
		if target, ok := LocalTarget(p.Proxy); ok {
			if l, ok := listening[target]; ok {
				proc := l.Process
				e.Process = &proc
				e.Source = l.Source
			}
		}
		endpoints = append(endpoints, e)
	}
	sort.Slice(endpoints, func(i, j int) bool { return endpoints[i].Port < endpoints[j].Port })
	return Report{Version: Version, Node: node, Endpoints: endpoints, Service: svc}
}

// LocalTarget reports the local port a proxy target points at. The daemon
// always proxies to http://127.0.0.1:<port>, but a mapping made by hand can
// forward a served port to a different local one, or to another machine,
// which has no local process to report.
func LocalTarget(proxy string) (int, bool) {
	if proxy == "" {
		return 0, false
	}
	if !strings.Contains(proxy, "://") {
		proxy = "http://" + proxy
	}
	u, err := url.Parse(proxy)
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	host := u.Hostname()
	if host == "localhost" {
		return port, true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return 0, false
	}
	return port, true
}

// WriteJSON prints the report as indented JSON.
func WriteJSON(w io.Writer, r Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// WriteText prints the report for a person.
func WriteText(w io.Writer, r Report) {
	fmt.Fprintf(w, "node: %s\n", r.Node)
	state := "not installed"
	switch {
	case r.Service.Installed && r.Service.Running:
		state = "running"
	case r.Service.Installed:
		state = "installed, not running"
	}
	fmt.Fprintf(w, "service: %s (%s)\n", state, r.Service.Detail)
	if len(r.Endpoints) == 0 {
		fmt.Fprintln(w, "published: nothing")
		return
	}
	fmt.Fprintln(w, "published:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, e := range r.Endpoints {
		origin := "manual"
		if e.Managed {
			origin = "ts-autoserve"
		}
		if e.Funnel {
			origin += ", public"
		}
		target := e.Proxy
		if target == "" {
			target = "-"
		}
		who := describe(e.Process, e.Source)
		if e.ServiceURL != "" {
			who += ", also " + e.ServiceURL
		}
		fmt.Fprintf(tw, "  %s\t->  %s\t(%s)\t%s\n", e.URL, strings.TrimPrefix(target, "http://"), origin, who)
	}
	tw.Flush()
}

// describe names the process behind an endpoint in a few words.
func describe(p *Process, source string) string {
	if p != nil && source == "docker" {
		if p.Name == "" {
			return "container"
		}
		return "container " + p.Name
	}
	switch {
	case p == nil:
		return "not listening"
	case p.PID != 0 && p.Name != "":
		return p.Name + " (pid " + strconv.Itoa(p.PID) + ")"
	case p.PID != 0:
		return "pid " + strconv.Itoa(p.PID)
	case p.Name != "":
		return p.Name
	default:
		return "listening, owner unknown"
	}
}
