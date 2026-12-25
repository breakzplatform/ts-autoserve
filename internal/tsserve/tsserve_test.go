package tsserve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/status"
	"tailscale.com/ipn"
	"tailscale.com/tailcfg"
)

const node = "laptop.example-tailnet.ts.net"

// fakeAPI stands in for tailscaled's local API: the status call and reading
// and writing the serve config, with the same ETag check the real one makes,
// so a write based on a stale read is refused.
type fakeAPI struct {
	mu       sync.Mutex
	dnsName  string   // as tailscaled reports it, with the trailing dot
	caps     []string // node capabilities in the status, as the tailnet policy grants them
	tags     []string // the node's ACL tags; a service host needs one
	adverts  []string // the AdvertiseServices pref
	edits    int      // prefs writes
	serve    []byte   // the serve config JSON, as last written
	deny     bool     // answer every serve-config call with 403
	statuses int      // status calls served
	gets     int      // serve-config reads served
	sets     int      // serve-config writes accepted
}

func etag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/localapi/v0/status":
		f.statuses++
		self := map[string]any{}
		if f.dnsName != "" {
			self["DNSName"] = f.dnsName
		}
		if len(f.caps) > 0 {
			capMap := map[string]any{}
			for _, c := range f.caps {
				capMap[c] = nil
			}
			self["CapMap"] = capMap
		}
		if len(f.tags) > 0 {
			self["Tags"] = f.tags
		}
		json.NewEncoder(w).Encode(map[string]any{
			"BackendState":   "Running",
			"Self":           self,
			"CurrentTailnet": map[string]any{"MagicDNSSuffix": "example-tailnet.ts.net"},
		})
	case "/localapi/v0/prefs":
		switch r.Method {
		case http.MethodGet:
			json.NewEncoder(w).Encode(ipn.Prefs{AdvertiseServices: f.adverts})
		case http.MethodPatch:
			var mp ipn.MaskedPrefs
			if err := json.NewDecoder(r.Body).Decode(&mp); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if mp.AdvertiseServicesSet {
				f.adverts = mp.AdvertiseServices
			}
			f.edits++
			json.NewEncoder(w).Encode(ipn.Prefs{AdvertiseServices: f.adverts})
		}
	case "/localapi/v0/serve-config":
		if f.deny {
			http.Error(w, "serve config denied", http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodGet:
			f.gets++
			w.Header().Set("Etag", etag(f.serve))
			w.Write(f.serve)
		case http.MethodPost:
			if r.Header.Get("If-Match") != etag(f.serve) {
				http.Error(w, "etag mismatch", http.StatusPreconditionFailed)
				return
			}
			body, _ := io.ReadAll(r.Body)
			f.serve = body
			f.sets++
		}
	default:
		http.NotFound(w, r)
	}
}

// config decodes what the client last wrote.
func (f *fakeAPI) config(t *testing.T) *ipn.ServeConfig {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var sc *ipn.ServeConfig
	if err := json.Unmarshal(f.serve, &sc); err != nil {
		t.Fatalf("decode serve config %q: %v", f.serve, err)
	}
	if sc == nil {
		sc = &ipn.ServeConfig{}
	}
	return sc
}

func (f *fakeAPI) set(t *testing.T, sc *ipn.ServeConfig) {
	t.Helper()
	b, err := json.Marshal(sc)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.serve = b
	f.mu.Unlock()
}

// testClient publishes and withdraws by port, keeping the record between the
// two that the daemon keeps in its state file.
type testClient struct {
	*Client
	rec state.Record
}

func (c *testClient) Publish(ctx context.Context, ports []int) error {
	plan, err := c.Plan(ctx, ports, c.rec)
	if err != nil {
		return err
	}
	maps.Copy(c.rec, plan)
	return c.Client.Publish(ctx, plan)
}

func (c *testClient) Withdraw(ctx context.Context, ports []int) error {
	rec := state.Record{}
	for _, port := range ports {
		g, ok := c.rec[port]
		if !ok { // recorded by an earlier run
			g.Mapping = true
			if svc, ok := c.Services[port]; ok {
				g.Services = []state.Service{{Name: svc.String()}}
			}
		}
		rec[port] = g
	}
	return c.Release(ctx, rec)
}

// newClient returns a client wired to a fake tailscaled.
func newClient(t *testing.T) (*testClient, *fakeAPI) {
	t.Helper()
	f := &fakeAPI{dnsName: node + ".", serve: []byte("null")}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := New()
	c.lc.OmitAuth = true
	c.lc.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	return &testClient{Client: c, rec: state.Record{}}, f
}

func hp(port string) ipn.HostPort { return ipn.HostPort(node + ":" + port) }

func TestDNSNameTrimsDotAndCaches(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		got, err := c.DNSName(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got != node {
			t.Fatalf("DNSName = %q, want %q", got, node)
		}
	}
	if f.statuses != 1 {
		t.Errorf("status called %d times, want 1 (cached)", f.statuses)
	}
	url, err := c.URL(ctx, 5173)
	if err != nil || url != "https://"+node+":5173/" {
		t.Errorf("URL = %q, %v", url, err)
	}
}

func TestDNSNameMissing(t *testing.T) {
	c, f := newClient(t)
	f.dnsName = ""
	if _, err := c.DNSName(context.Background()); err == nil || !strings.Contains(err.Error(), "no MagicDNS name") {
		t.Fatalf("err = %v, want a missing MagicDNS name error", err)
	}
	// Nothing was cached, so a node that gets its name later is picked up.
	f.dnsName = node + "."
	if got, err := c.DNSName(context.Background()); err != nil || got != node {
		t.Fatalf("DNSName = %q, %v", got, err)
	}
}

func TestDNSNameUnreachable(t *testing.T) {
	c := New()
	c.lc.OmitAuth = true
	c.lc.Dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: io.ErrUnexpectedEOF}
	}
	if _, err := c.DNSName(context.Background()); err == nil || !strings.Contains(err.Error(), "tailscale status") {
		t.Fatalf("err = %v, want a tailscale status error", err)
	}
}

func TestPublishBatchesIntoOneWrite(t *testing.T) {
	c, f := newClient(t)
	if err := c.Publish(context.Background(), []int{3000, 5173}); err != nil {
		t.Fatal(err)
	}
	if f.gets != 1 || f.sets != 1 {
		t.Errorf("gets=%d sets=%d, want one read and one write for the batch", f.gets, f.sets)
	}
	sc := f.config(t)
	for _, port := range []int{3000, 5173} {
		h := sc.TCP[uint16(port)]
		if h == nil || !h.HTTPS {
			t.Errorf("port %d: TCP handler = %+v, want HTTPS", port, h)
		}
		web := sc.Web[ipn.HostPort(node+":"+strconv.Itoa(port))]
		if web == nil || web.Handlers["/"] == nil || web.Handlers["/"].Proxy != "http://127.0.0.1:"+strconv.Itoa(port) {
			t.Errorf("port %d: web = %+v, want a proxy to 127.0.0.1", port, web)
		}
	}
	if len(sc.AllowFunnel) != 0 {
		t.Errorf("AllowFunnel = %v: publishing must never use Funnel", sc.AllowFunnel)
	}
}

func TestPublishKeepsOtherMappings(t *testing.T) {
	c, f := newClient(t)
	f.set(t, &ipn.ServeConfig{
		TCP: map[uint16]*ipn.TCPPortHandler{443: {HTTPS: true}},
		Web: map[ipn.HostPort]*ipn.WebServerConfig{
			hp("443"): {Handlers: map[string]*ipn.HTTPHandler{"/": {Proxy: "http://127.0.0.1:8000"}}},
		},
	})
	if err := c.Publish(context.Background(), []int{3000}); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	if sc.TCP[443] == nil || sc.Web[hp("443")].Handlers["/"].Proxy != "http://127.0.0.1:8000" {
		t.Errorf("the mapping set up by hand changed: %+v", sc)
	}
	if sc.TCP[3000] == nil {
		t.Errorf("3000 not published: %+v", sc.TCP)
	}
}

func TestWithdrawLeavesTheRestAlone(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	if err := c.Publish(ctx, []int{3000, 5173}); err != nil {
		t.Fatal(err)
	}
	// Funnel on 3000, as a user might add by hand: withdrawing the port must
	// not leave the Funnel flag behind for whatever binds it next.
	sc := f.config(t)
	sc.AllowFunnel = map[ipn.HostPort]bool{hp("3000"): true}
	f.set(t, sc)

	if err := c.Withdraw(ctx, []int{3000}); err != nil {
		t.Fatal(err)
	}
	sc = f.config(t)
	if sc.TCP[3000] != nil || sc.Web[hp("3000")] != nil || sc.AllowFunnel != nil {
		t.Errorf("3000 not fully withdrawn: %+v", sc)
	}
	if sc.TCP[5173] == nil || sc.Web[hp("5173")] == nil {
		t.Errorf("5173 withdrawn too: %+v", sc)
	}
}

func TestWithdrawLastPortLeavesConfigClean(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	if err := c.Publish(ctx, []int{3000}); err != nil {
		t.Fatal(err)
	}
	if err := c.Withdraw(ctx, []int{3000}); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	if sc.TCP != nil || sc.Web != nil || sc.AllowFunnel != nil {
		t.Errorf("config not clean after the last withdraw: %+v", sc)
	}
	var raw map[string]any
	json.Unmarshal(f.serve, &raw)
	for _, key := range []string{"TCP", "Web", "AllowFunnel"} {
		if _, ok := raw[key]; ok {
			t.Errorf("%s still present in %s", key, f.serve)
		}
	}
}

func TestNoPortsMeansNoRoundTrip(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	if err := c.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Withdraw(ctx, []int{}); err != nil {
		t.Fatal(err)
	}
	if f.statuses+f.gets+f.sets != 0 {
		t.Errorf("calls made for an empty batch: status=%d get=%d set=%d", f.statuses, f.gets, f.sets)
	}
}

// A write based on a config that changed since it was read is refused by
// tailscaled; the client must report that rather than retry over the change.
func TestStaleWriteIsRefused(t *testing.T) {
	c, f := newClient(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// Someone else wrote between our read and our write.
			f.mu.Lock()
			f.serve = []byte(`{"TCP":{"8080":{"HTTPS":true}}}`)
			f.mu.Unlock()
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c.lc.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	err := c.Publish(context.Background(), []int{3000})
	if err == nil || !errors.Is(err, ErrNotWritten) {
		t.Fatalf("err = %v, want the write refused", err)
	}
	if sc := f.config(t); sc.TCP[3000] != nil || sc.TCP[8080] == nil {
		t.Errorf("the other writer's change was overwritten: %+v", sc.TCP)
	}
}

func TestAccessDenied(t *testing.T) {
	c, f := newClient(t)
	f.deny = true
	ctx := context.Background()
	if err := c.Publish(ctx, []int{3000}); err == nil || !strings.Contains(err.Error(), "get serve config") {
		t.Errorf("Publish err = %v, want get serve config denied", err)
	}
	if _, err := c.Published(ctx); err == nil {
		t.Error("Published: want an error when access is denied")
	}
	if _, err := c.Serving(ctx); err == nil {
		t.Error("Serving: want an error when access is denied")
	}
}

func TestPublishedAndServing(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()

	// An empty config, as tailscaled reports it before anything is served.
	got, err := c.Published(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("Published on an empty config = %v, %v", got, err)
	}
	serving, err := c.Serving(ctx)
	if err != nil || len(serving) != 0 {
		t.Fatalf("Serving on an empty config = %v, %v", serving, err)
	}

	f.set(t, &ipn.ServeConfig{
		TCP: map[uint16]*ipn.TCPPortHandler{
			3000: {HTTPS: true},
			443:  {HTTPS: true},
			2222: {TCPForward: "127.0.0.1:22"}, // not HTTPS: not a URL
		},
		Web: map[ipn.HostPort]*ipn.WebServerConfig{
			hp("3000"): {Handlers: map[string]*ipn.HTTPHandler{"/": {Proxy: "http://127.0.0.1:3000"}}},
			hp("443"):  {Handlers: map[string]*ipn.HTTPHandler{"/": {Text: "hello"}}},
		},
	})
	got, err = c.Published(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[int]bool{3000: true, 443: true, 2222: true}; !reflect.DeepEqual(got, want) {
		t.Errorf("Published = %v, want %v", got, want)
	}

	serving, err = c.Serving(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(serving, func(i, j int) bool { return serving[i].Port < serving[j].Port })
	want := []status.Published{{Port: 443, Proxy: ""}, {Port: 3000, Proxy: "http://127.0.0.1:3000"}}
	if !reflect.DeepEqual(serving, want) {
		t.Errorf("Serving = %+v, want %+v", serving, want)
	}
	if f.sets != 0 {
		t.Errorf("reading wrote the serve config %d times", f.sets)
	}
}

func TestPublishOpensOnlyFunnelPorts(t *testing.T) {
	c, f := newClient(t)
	c.Funnel = map[int]bool{8443: true}
	if err := c.Publish(context.Background(), []int{3000, 8443}); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	if !sc.AllowFunnel[hp("8443")] || sc.AllowFunnel[hp("3000")] || len(sc.AllowFunnel) != 1 {
		t.Fatalf("AllowFunnel = %v, want only 8443", sc.AllowFunnel)
	}

	// Taken out of funnel_ports: publishing again makes it tailnet-only.
	c.Funnel = nil
	if err := c.Publish(context.Background(), []int{8443}); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.AllowFunnel != nil {
		t.Fatalf("AllowFunnel = %v, want none once 8443 is no longer listed", sc.AllowFunnel)
	}
}

func TestWithdrawClosesFunnel(t *testing.T) {
	c, f := newClient(t)
	c.Funnel = map[int]bool{8443: true}
	ctx := context.Background()
	if err := c.Publish(ctx, []int{8443}); err != nil {
		t.Fatal(err)
	}
	if err := c.Withdraw(ctx, []int{8443}); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.AllowFunnel != nil || sc.TCP != nil {
		t.Fatalf("after withdraw: %+v, want a clean config", sc)
	}
}

func TestFunnelledReadsTheConfig(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	got, err := c.Funnelled(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty config: %v, %v", got, err)
	}
	f.set(t, &ipn.ServeConfig{AllowFunnel: map[ipn.HostPort]bool{
		hp("8443"):                      true,
		hp("443"):                       false,
		"old-name.example.ts.net:10000": true,
		"not-a-host-port":               true,
	}})
	got, err = c.Funnelled(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[int]bool{8443: true, 10000: true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Funnelled = %v, want %v", got, want)
	}
	f.deny = true
	if _, err := c.Funnelled(ctx); err == nil {
		t.Fatal("want an error when the config cannot be read")
	}
}

func TestCloseFunnelKeepsTheMapping(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	c.Funnel = map[int]bool{8443: true, 10000: true}
	if err := c.Publish(ctx, []int{8443, 10000}); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	sc.AllowFunnel["old-name.example.ts.net:8443"] = true
	f.set(t, sc)
	if err := c.Release(ctx, state.Record{8443: {Funnel: true}}); err != nil {
		t.Fatal(err)
	}
	sc = f.config(t)
	if want := map[ipn.HostPort]bool{hp("10000"): true}; !reflect.DeepEqual(sc.AllowFunnel, want) {
		t.Errorf("AllowFunnel = %v, want %v", sc.AllowFunnel, want)
	}
	if sc.TCP[8443] == nil || sc.Web[hp("8443")] == nil {
		t.Errorf("the mapping went too: %+v", sc)
	}
}

func TestServingReportsFunnel(t *testing.T) {
	c, _ := newClient(t)
	c.Funnel = map[int]bool{443: true}
	ctx := context.Background()
	if err := c.Publish(ctx, []int{443, 3000}); err != nil {
		t.Fatal(err)
	}
	got, err := c.Serving(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		if p.Funnel != (p.Port == 443) {
			t.Errorf("port %d: funnel %v", p.Port, p.Funnel)
		}
	}
}

func TestCheckFunnel(t *testing.T) {
	const (
		https = "https"
		attr  = "funnel"
		ports = "https://tailscale.com/cap/funnel-ports?ports=443,8443"
	)
	for _, tc := range []struct {
		name string
		caps []string
		port int
		want string // part of the error, "" for none
	}{
		{"allowed", []string{https, attr, ports}, 8443, ""},
		{"no https", []string{attr, ports}, 8443, "HTTPS must be enabled"},
		{"no funnel attribute", []string{https, ports}, 8443, `"funnel" node attribute not set`},
		{"port not in the policy", []string{https, attr, ports}, 10000, "port 10000 is not allowed for funnel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newClient(t)
			f.caps = tc.caps
			err := c.CheckFunnel(context.Background(), []int{tc.port})
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("CheckFunnel: %v, want ok", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("CheckFunnel: %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestPublishServesAndAdvertisesTheService(t *testing.T) {
	c, f := newClient(t)
	f.adverts = []string{"svc:by-hand"} // advertised by the user; left alone
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	ctx := context.Background()
	if err := c.Publish(ctx, []int{3000, 5173}); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	svc := sc.Services["svc:web"]
	if svc == nil || len(sc.Services) != 1 {
		t.Fatalf("services = %v, want svc:web only", sc.Services)
	}
	if h := svc.TCP[443]; h == nil || !h.HTTPS {
		t.Errorf("svc:web TCP = %v, want HTTPS on 443", svc.TCP)
	}
	web := svc.Web["web.example-tailnet.ts.net:443"]
	if web == nil || web.Handlers["/"].Proxy != "http://127.0.0.1:5173" {
		t.Errorf("svc:web web = %v, want a proxy to 127.0.0.1:5173", svc.Web)
	}
	// The node's own name and port still serve it too.
	if sc.TCP[5173] == nil || sc.Web[hp("5173")] == nil {
		t.Error("5173 is no longer served on the node's name")
	}
	if !reflect.DeepEqual(f.adverts, []string{"svc:by-hand", "svc:web"}) {
		t.Errorf("advertised %v, want the user's service kept and svc:web added", f.adverts)
	}
	if u, ok := c.ServiceURL(ctx, 5173); !ok || u != "https://web.example-tailnet.ts.net/" {
		t.Errorf("ServiceURL = %q, %v", u, ok)
	}
	if _, ok := c.ServiceURL(ctx, 3000); ok {
		t.Error("3000 has no service, but ServiceURL gave one")
	}

	// Published again (a restart re-adopting it): nothing new to advertise.
	edits := f.edits
	if err := c.Publish(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	if f.edits != edits {
		t.Errorf("prefs written again for a service already advertised")
	}
}

func TestWithdrawRemovesTheService(t *testing.T) {
	c, f := newClient(t)
	f.adverts = []string{"svc:by-hand"}
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	ctx := context.Background()
	if err := c.Publish(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	if err := c.Withdraw(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.Services != nil || sc.TCP != nil {
		t.Fatalf("after withdraw: %+v, want a clean config", sc)
	}
	if !reflect.DeepEqual(f.adverts, []string{"svc:by-hand"}) {
		t.Errorf("advertised %v, want only the user's own service left", f.adverts)
	}
}

func handMadeService() *ipn.ServeConfig {
	return &ipn.ServeConfig{Services: map[tailcfg.ServiceName]*ipn.ServiceConfig{
		"svc:web": {
			TCP: map[uint16]*ipn.TCPPortHandler{443: {HTTPS: true}},
			Web: map[ipn.HostPort]*ipn.WebServerConfig{
				"web.example-tailnet.ts.net:443": {Handlers: map[string]*ipn.HTTPHandler{"/": {Proxy: "http://127.0.0.1:9999"}}},
			},
		},
	}}
}

func TestHandMadeServiceIsLeftAlone(t *testing.T) {
	c, f := newClient(t)
	f.set(t, handMadeService())
	f.adverts = []string{"svc:web"}
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	ctx := context.Background()
	want := handMadeService().Services["svc:web"]

	if err := c.Publish(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	sc := f.config(t)
	if !reflect.DeepEqual(sc.Services["svc:web"], want) {
		t.Errorf("Publish overwrote the service: %+v", sc.Services["svc:web"])
	}
	if sc.TCP[5173] == nil {
		t.Error("the port itself should still be published")
	}
	if g := c.rec[5173]; len(g.Services) != 0 {
		t.Errorf("planned %+v, but that name serves something else", g.Services)
	}

	if err := c.Withdraw(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	sc = f.config(t)
	if !reflect.DeepEqual(sc.Services["svc:web"], want) {
		t.Errorf("Withdraw removed the service: %+v", sc.Services)
	}
	if sc.TCP[5173] != nil {
		t.Error("the port itself should be withdrawn")
	}
	if !reflect.DeepEqual(f.adverts, []string{"svc:web"}) {
		t.Errorf("advertised %v, want the user's service kept", f.adverts)
	}
}

func TestReleaseLeavesAServiceTheUserChanged(t *testing.T) {
	c, f := newClient(t)
	f.set(t, handMadeService())
	f.adverts = []string{"svc:web"}
	rec := state.Record{5173: {Services: []state.Service{{Name: "svc:web", Advertised: true}}}}
	if err := c.Release(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if f.config(t).Services["svc:web"] == nil || len(f.adverts) != 1 {
		t.Fatalf("removed a hand-made service: %+v, adverts %v", f.config(t).Services, f.adverts)
	}
}

func TestReleaseFinishesWhatWasCutShort(t *testing.T) {
	c, f := newClient(t)
	f.adverts = []string{"svc:web", "svc:by-hand"} // the serve config is clean already
	rec := state.Record{5173: {Services: []state.Service{{Name: "svc:web", Advertised: true}}}}
	if err := c.Release(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.adverts, []string{"svc:by-hand"}) {
		t.Fatalf("advertised %v, want only the user's", f.adverts)
	}
}

func TestServiceAdvertisedByHandStaysAdvertised(t *testing.T) {
	c, f := newClient(t)
	f.adverts = []string{"svc:web"} // advertised, with nothing in the serve config yet
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	ctx := context.Background()
	if err := c.Publish(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	if f.config(t).Services["svc:web"] == nil {
		t.Fatal("not served")
	}
	if err := c.Withdraw(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	if f.config(t).Services != nil {
		t.Error("the config this client wrote should go")
	}
	if !reflect.DeepEqual(f.adverts, []string{"svc:web"}) {
		t.Errorf("advertised %v, want the user's advertisement kept", f.adverts)
	}
}

func TestNoServicesMeansNoPrefsWrites(t *testing.T) {
	c, f := newClient(t)
	ctx := context.Background()
	if err := c.Publish(ctx, []int{3000}); err != nil {
		t.Fatal(err)
	}
	if err := c.Withdraw(ctx, []int{3000}); err != nil {
		t.Fatal(err)
	}
	if f.edits != 0 {
		t.Errorf("%d prefs writes without any service configured", f.edits)
	}
}

func TestCheckServicesNeedsATaggedNode(t *testing.T) {
	c, f := newClient(t)
	if err := c.CheckServices(context.Background()); err == nil || !strings.Contains(err.Error(), "tagged node") {
		t.Fatalf("untagged: %v, want an error about tags", err)
	}
	f.tags = []string{"tag:dev"}
	if err := c.CheckServices(context.Background()); err != nil {
		t.Fatalf("tagged: %v", err)
	}
}

func TestServingReportsTheServiceURL(t *testing.T) {
	c, _ := newClient(t)
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	ctx := context.Background()
	if err := c.Publish(ctx, []int{3000, 5173}); err != nil {
		t.Fatal(err)
	}
	got, err := c.Serving(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		want := ""
		if p.Port == 5173 {
			want = "https://web.example-tailnet.ts.net/"
		}
		if p.ServiceURL != want {
			t.Errorf("port %d: service URL %q, want %q", p.Port, p.ServiceURL, want)
		}
	}
}

func TestMappingsTheUserChangedAreLeftAlone(t *testing.T) {
	ctx := context.Background()
	own := func(target string) map[ipn.HostPort]*ipn.WebServerConfig {
		return map[ipn.HostPort]*ipn.WebServerConfig{hp("8443"): {Handlers: map[string]*ipn.HTTPHandler{"/": {Proxy: target}}}}
	}
	https := map[uint16]*ipn.TCPPortHandler{8443: {HTTPS: true}}
	for name, sc := range map[string]*ipn.ServeConfig{
		"another target": {TCP: https, Web: own("http://127.0.0.1:9999")},
		"raw tcp":        {TCP: map[uint16]*ipn.TCPPortHandler{8443: {TCPForward: "127.0.0.1:22"}}},
	} {
		sc.AllowFunnel = map[ipn.HostPort]bool{hp("8443"): true}
		c, f := newClient(t)
		f.set(t, sc)
		before := f.config(t)
		var taken *TakenError
		if err := c.Publish(ctx, []int{3000, 8443}); !errors.As(err, &taken) || taken.Port != 8443 || !errors.Is(err, ErrNotWritten) {
			t.Errorf("%s: Publish = %v, want 8443 taken", name, err)
		}
		if err := c.Withdraw(ctx, []int{8443}); err != nil {
			t.Fatal(err)
		}
		if got := f.config(t); !reflect.DeepEqual(got.TCP, before.TCP) || !reflect.DeepEqual(got.Web, before.Web) || !got.AllowFunnel[hp("8443")] {
			t.Errorf("%s: changed to %+v", name, got)
		}
	}
}

func TestWithdrawFindsAMappingUnderAnEarlierNodeName(t *testing.T) {
	c, f := newClient(t)
	old := ipn.HostPort("before.example-tailnet.ts.net:8443")
	f.set(t, &ipn.ServeConfig{
		TCP:         map[uint16]*ipn.TCPPortHandler{8443: {HTTPS: true}},
		Web:         map[ipn.HostPort]*ipn.WebServerConfig{old: webConfig(8443)},
		AllowFunnel: map[ipn.HostPort]bool{old: true},
	})
	if err := c.Withdraw(context.Background(), []int{8443}); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.TCP != nil || sc.Web != nil || sc.AllowFunnel != nil {
		t.Fatalf("left %+v", sc)
	}
}

func TestReleaseOfAServiceKeepsThePort(t *testing.T) {
	ctx := context.Background()
	c, f := newClient(t)
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	if err := c.Publish(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	if err := c.Release(ctx, state.Record{5173: {Services: c.rec[5173].Services}}); err != nil {
		t.Fatal(err)
	}
	if f.config(t).Services != nil || len(f.adverts) != 0 {
		t.Errorf("svc:web still up: adverts %v", f.adverts)
	}
	if f.config(t).TCP[5173] == nil {
		t.Error("the port's own mapping went too")
	}
}

func TestPublishPutsUpOnlyWhatWasPlanned(t *testing.T) {
	c, f := newClient(t)
	c.Funnel = map[int]bool{8443: true}
	c.Services = map[int]tailcfg.ServiceName{8443: "svc:web"}
	if err := c.Client.Publish(context.Background(), state.Record{8443: {Mapping: true}}); err != nil {
		t.Fatal(err)
	}
	if sc := f.config(t); sc.AllowFunnel != nil || sc.Services != nil || len(f.adverts) != 0 {
		t.Fatalf("published more than the plan: %+v, adverts %v", sc, f.adverts)
	}
}

func TestAnIdenticalServiceMadeByHandIsTheUsers(t *testing.T) {
	ctx := context.Background()
	c, f := newClient(t)
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	if err := c.Publish(ctx, []int{5173}); err != nil {
		t.Fatal(err)
	}
	// The same config, but nothing recorded: someone else made it.
	c.rec = state.Record{}
	plan, err := c.Plan(ctx, []int{5173}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Release(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if f.config(t).Services["svc:web"] == nil || len(f.adverts) != 1 {
		t.Fatalf("took a service it did not make: %+v, advertised %v", f.config(t).Services, f.adverts)
	}
}

func TestPublishAdvertisesOnlyWhatIsPlanned(t *testing.T) {
	ctx := context.Background()
	c, f := newClient(t)
	c.Services = map[int]tailcfg.ServiceName{5173: "svc:web"}
	f.adverts = []string{"svc:web"} // by hand, and gone before Publish
	plan, err := c.Plan(ctx, []int{5173}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.adverts = nil
	if err := c.Client.Publish(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if len(f.adverts) != 0 {
		t.Fatalf("advertised %v, which the plan does not say is the daemon's", f.adverts)
	}
}

// The service left port 5173, but the advertisement could not be taken back.
func TestAuthorshipOfAnAdvertisementMovesWithTheService(t *testing.T) {
	c, f := newClient(t)
	c.Services = map[int]tailcfg.ServiceName{3000: "svc:web"}
	f.adverts = []string{"svc:web"}
	held := state.Record{5173: {Services: []state.Service{{Name: "svc:web", Advertised: true}}}}
	plan, err := c.Plan(context.Background(), []int{3000}, held)
	if err != nil {
		t.Fatal(err)
	}
	if s := plan[3000].Services; len(s) != 1 || !s[0].Advertised {
		t.Fatalf("planned %+v, want svc:web advertised by the daemon", s)
	}
}
