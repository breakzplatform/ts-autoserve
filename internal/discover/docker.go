package discover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SkipLabel is the container label that keeps a container's ports off the
// tailnet: ts-autoserve.skip=true.
const SkipLabel = "ts-autoserve.skip"

// Docker reports the TCP ports running containers publish on this host, read
// from the Docker Engine API over its unix socket.
//
// Each published port is one listener, exactly like a host port: one host,
// one port per service, at https://<machine>.<tailnet>.ts.net:<port>/. The
// container name stands in for the process name.
//
// Watch keeps an events stream open; while it is connected, Listeners answers
// from the last list and only asks the API again after a container started,
// stopped, or changed, or once the list is cacheMaxAge old. Without the stream
// it lists containers on every call.
type Docker struct {
	Socket string

	client *http.Client
	now    func() time.Time

	mu        sync.Mutex
	watching  bool       // the events stream is connected
	gen       uint64     // bumped by every container event
	cached    []Listener // the last list, valid while watching and gen matches
	cachedGen uint64
	cachedAt  time.Time
	haveCache bool
}

// NewDocker returns a source that talks to the Docker Engine at socket.
func NewDocker(socket string) *Docker {
	return &Docker{
		Socket: socket,
		now:    time.Now,
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		}},
	}
}

func (*Docker) Name() string { return DockerSource }

// Refresh makes the next call to Listeners ask Docker again.
func (d *Docker) Refresh() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.haveCache = false
}

// cacheMaxAge is how long a quiet events stream is taken to mean nothing changed.
// A wedged dockerd keeps the stream open and silent; asking again turns that into
// a failed source, whose ports go after the grace period.
const cacheMaxAge = time.Minute

// apiTimeout bounds one request that is not the events stream.
const apiTimeout = 10 * time.Second

// Listeners lists the ports published by running containers.
func (d *Docker) Listeners(ctx context.Context) ([]Listener, error) {
	d.mu.Lock()
	if d.watching && d.haveCache && d.cachedGen == d.gen && d.now().Sub(d.cachedAt) < cacheMaxAge {
		out := append([]Listener(nil), d.cached...)
		d.mu.Unlock()
		return out, nil
	}
	gen := d.gen
	d.mu.Unlock()

	var cs []container
	if err := d.get(ctx, "/containers/json", &cs); err != nil {
		return nil, err
	}
	ls := containerListeners(cs)

	d.mu.Lock()
	d.cached, d.cachedGen, d.cachedAt, d.haveCache = ls, gen, d.now(), true
	d.mu.Unlock()
	return append([]Listener(nil), ls...), nil
}

// Ping checks that the API answers, for a clear message at startup.
func (d *Docker) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := d.do(ctx, "/_ping")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (d *Docker) get(ctx context.Context, path string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := d.do(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fmt.Errorf("docker %s: %w", path, err)
	}
	return nil
}

// do sends a GET to the Engine API. The path carries no API version, so the
// engine answers with its own; the fields read here have been stable since
// long before the oldest version a supported engine still speaks.
func (d *Docker) do(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker %s: %w", d.Socket, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("docker %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

// container is the part of a /containers/json entry this source reads.
type container struct {
	Names      []string
	State      string
	Labels     map[string]string
	Ports      []containerPort
	HostConfig struct{ NetworkMode string }
}

type containerPort struct {
	IP          string
	PrivatePort int
	PublicPort  int
	Type        string
}

// containerListeners turns a container list into listeners.
//
//   - Only running containers, and only TCP ports published on the host
//     (PublicPort set). A port range (-p 8000-8005:8000-8005) is listed by the
//     API one port at a time, so each port is its own listener.
//   - A port counts when Serve's 127.0.0.1:<port> reaches it: published on
//     every interface (0.0.0.0, ::, or no address) or on 127.0.0.1. One bound
//     to a single other address (-p 192.168.1.20:3000:80, -p [::1]:3000:80) is
//     left out, as a host server bound that way is.
//   - A host-network container publishes nothing through Docker; its server
//     listens on the host itself, and the host source finds it.
//   - A container labelled ts-autoserve.skip=true still reports its ports, as
//     Skip, so the host source cannot publish them through the docker-proxy
//     process that listens on the host for each one.
func containerListeners(cs []container) []Listener {
	seen := map[int]Listener{}
	for _, c := range cs {
		if c.State != "running" || c.HostConfig.NetworkMode == "host" {
			continue
		}
		name := containerName(c)
		skip := optedOut(c.Labels)
		for _, p := range c.Ports {
			if p.Type != "tcp" || p.PublicPort == 0 {
				continue
			}
			port, ok := localPort(net.JoinHostPort(p.IP, strconv.Itoa(p.PublicPort)))
			if !ok {
				continue
			}
			l := Listener{Port: port, Proc: name, Label: name, Source: "docker", Skip: skip}
			// The same port is listed once for IPv4 and once for IPv6. Two
			// containers can only share it on different addresses, and which
			// one Serve reaches is not worth guessing: an opt-out keeps the
			// port off.
			if prev, dup := seen[port]; dup {
				prev.Skip = prev.Skip || l.Skip
				seen[port] = prev
				continue
			}
			seen[port] = l
		}
	}
	return values(seen)
}

// optedOut reads the skip label. Anything but a plain no counts: whoever set the
// label wanted something, and a value this code cannot read should not put the
// container on the tailnet, or on the internet.
func optedOut(labels map[string]string) bool {
	value, set := labels[SkipLabel]
	if !set {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "f", "0", "no", "n", "off":
		return false
	}
	return true
}

func containerName(c container) string {
	for _, n := range c.Names {
		if n = strings.TrimPrefix(n, "/"); n != "" && !strings.Contains(n, "/") {
			return n // a legacy link alias looks like /other/name
		}
	}
	return ""
}

// Watch follows container events until ctx ends, and signals on the returned
// channel each time the list of published ports may have changed. When the
// stream drops it reconnects with backoff; meanwhile Listeners asks the API
// directly.
func (d *Docker) Watch(ctx context.Context) <-chan struct{} {
	changed := make(chan struct{}, 1)
	go func() {
		backoff := time.Second
		for {
			connected, err := d.stream(ctx, changed)
			d.mu.Lock()
			d.watching = false
			d.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			if connected {
				backoff = time.Second
			}
			slog.Debug("docker events unavailable; listing containers on every poll", "err", err, "retry", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 30*time.Second)
		}
	}()
	return changed
}

// containerEvents are the events that can change which ports are published.
var containerEvents = url.Values{"filters": {`{"type":["container"],"event":["start","die","destroy","pause","unpause","rename"]}`}}

// stream reads the events endpoint until it fails. connected reports whether
// it got as far as an open stream.
func (d *Docker) stream(ctx context.Context, changed chan<- struct{}) (connected bool, err error) {
	resp, err := d.do(ctx, "/events?"+containerEvents.Encode())
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	// Anything may have happened while nobody was listening.
	d.bump(changed, true)
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct{ Type, Action string }
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("events stream closed")
			}
			return true, err
		}
		d.bump(changed, false)
	}
}

func (d *Docker) bump(changed chan<- struct{}, connect bool) {
	d.mu.Lock()
	d.gen++
	if connect {
		d.watching = true
	}
	d.mu.Unlock()
	select {
	case changed <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// DockerSocket finds the Engine's socket: the configured path, else
// DOCKER_HOST when it names a unix socket, else the first of the usual places
// that exists. It returns "" when there is none.
func DockerSocket(configured string) string {
	home, _ := os.UserHomeDir()
	candidates := []string{"/var/run/docker.sock"}
	if home != "" {
		candidates = append(candidates, filepath.Join(home, ".docker", "run", "docker.sock")) // Docker Desktop
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "docker.sock")) // rootless Docker
	}
	return dockerSocket(configured, os.Getenv("DOCKER_HOST"), candidates)
}

func dockerSocket(configured, dockerHost string, candidates []string) string {
	if configured != "" {
		return strings.TrimPrefix(configured, "unix://")
	}
	if dockerHost != "" {
		// A tcp:// or ssh:// engine is not on this host, so its ports are not
		// ours to publish either.
		path, ok := strings.CutPrefix(dockerHost, "unix://")
		if !ok {
			return ""
		}
		return path
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}
