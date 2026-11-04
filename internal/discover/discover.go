// Package discover finds local services worth publishing on the tailnet.
//
// A Source answers one question: what is listening right now? The host source
// reads the kernel's socket table; the Docker source maps the ports containers
// publish onto the same shape, so the daemon judges and publishes both alike.
package discover

import (
	"context"
	"strings"
)

// DockerSource is the Name of the Docker source.
const DockerSource = "docker"

// Listener is one local service found by a Source.
type Listener struct {
	Port   int    // local TCP port
	PID    int    // owning process, 0 when the source cannot tell
	Proc   string // process or container name, for the notification text
	Source string // "host", "docker", ...
	Label  string // optional human label (container name, project dir)
	// Skip claims the port for this source while asking that it not be
	// published: a container labelled ts-autoserve.skip=true. Claiming it
	// matters because the same port also shows up on the host, held by
	// Docker's proxy process.
	Skip bool

	viaIPv6 bool // an IPv6 socket, which loses to an IPv4 one on the same port
}

// dockerProxies are the processes that hold a container's published port on the
// host, cut to the 9 characters lsof prints by default.
var dockerProxies = []string{"docker-pr", "com.docke", "vpnkit", "rootlessk", "rootlessp"}

// DockerProxy reports whether this host listener is, by its name, Docker's
// proxy for a container's port. Only Docker can say which container that is, and
// whether it opted out.
func (l Listener) DockerProxy() bool {
	for _, name := range dockerProxies {
		if strings.HasPrefix(l.Proc, name) {
			return true
		}
	}
	return false
}

// MaybeDockerProxy also counts a listener with no process name: Docker's proxy
// runs as root, and ss run by another user cannot name it.
func (l Listener) MaybeDockerProxy() bool {
	return l.DockerProxy() || l.Proc == ""
}

// Source reports the services currently listening.
type Source interface {
	Name() string
	Listeners(ctx context.Context) ([]Listener, error)
}

// Watcher is a Source that can tell when its answer may have changed, so the
// daemon polls right away instead of on the next tick. Watch runs until ctx
// ends; the channel may be signalled more often than things actually change.
type Watcher interface {
	Watch(ctx context.Context) <-chan struct{}
}
