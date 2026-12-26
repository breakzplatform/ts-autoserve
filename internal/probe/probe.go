// Package probe tells a server that answers from one that only holds its
// socket open.
//
// A dev server often binds its port first and starts answering later, once
// the bundler has finished its first build. Publishing at bind time hands the
// phone a URL that answers 502 for the next half minute, so the daemon asks
// once before it publishes.
package probe

import (
	"context"
	"fmt"
	"net"
	"time"
)

// HTTP sends GET / to addr and reports nil once any reply starts to arrive
// within timeout. The status does not matter: a 404, a 403 from a dev
// server's host check, or a redirect all mean something is serving, which is
// what Serve needs. A connection that is refused, closed without a word, or
// still silent when the timeout runs out is not ready.
func HTTP(ctx context.Context, addr string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Read does not watch ctx, and the daemon withdraws nothing on the way out
	// until every probe is back.
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(addr)
	req := fmt.Sprintf("GET / HTTP/1.1\r\nHost: localhost:%s\r\nUser-Agent: ts-autoserve\r\nConnection: close\r\n\r\n", port)
	if _, err := conn.Write([]byte(req)); err != nil {
		return err
	}
	var b [1]byte
	if _, err := conn.Read(b[:]); err != nil {
		return fmt.Errorf("no reply: %w", err)
	}
	return nil
}
