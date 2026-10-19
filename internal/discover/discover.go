// Package discover finds local services worth publishing on the tailnet.
//
// A Source answers one question: what is listening right now? The host source
// reads the kernel's socket table; the Docker source maps the ports containers
// publish onto the same shape, so the daemon judges and publishes both alike.
package discover

import "context"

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
