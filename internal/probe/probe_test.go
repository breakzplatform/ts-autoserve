package probe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPAcceptsAnyReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "ts-autoserve" || r.URL.Path != "/" {
			t.Errorf("unexpected request %s %s", r.URL.Path, r.UserAgent())
		}
		http.Error(w, "blocked host", http.StatusForbidden) // still an answer
	}))
	defer srv.Close()
	if err := HTTP(context.Background(), srv.Listener.Addr().String(), time.Second); err != nil {
		t.Fatalf("HTTP: %v, want ready", err)
	}
}

// listen opens a socket that accepts connections and hands each to serve.
func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return ln.Addr().String()
}

func TestHTTPTimesOutOnASilentServer(t *testing.T) {
	// Bound and accepting, but still building: the request is never answered.
	release := make(chan struct{})
	defer close(release)
	addr := listen(t, func(c net.Conn) {
		defer c.Close()
		<-release
	})
	start := time.Now()
	if err := HTTP(context.Background(), addr, 100*time.Millisecond); err == nil {
		t.Fatal("HTTP: ready, want a timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want about the timeout", elapsed)
	}
}

func TestHTTPRejectsAConnectionClosedWithoutAReply(t *testing.T) {
	addr := listen(t, func(c net.Conn) { c.Close() })
	if err := HTTP(context.Background(), addr, time.Second); err == nil {
		t.Fatal("HTTP: ready, want not ready")
	}
}

func TestHTTPRejectsAClosedPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	if err := HTTP(context.Background(), addr, time.Second); err == nil {
		t.Fatal("HTTP: ready, want refused")
	}
}

func TestCancelEndsASilentProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if err := HTTP(ctx, ln.Addr().String(), time.Minute); err == nil {
		t.Fatal("a silent server is not ready")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("returned %v after the context was cancelled", took)
	}
}
