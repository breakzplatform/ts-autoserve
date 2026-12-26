// Command ts-autoserve publishes local dev servers on your tailnet.
//
// It watches the ports that come and go on this machine and keeps a matching
// `tailscale serve` mapping for each one, so a server started on a laptop is
// reachable from a phone at https://<machine>.<tailnet>.ts.net:<port>/ without
// anyone running a command.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/breakzplatform/ts-autoserve/internal/config"
	"github.com/breakzplatform/ts-autoserve/internal/daemon"
	"github.com/breakzplatform/ts-autoserve/internal/discover"
	"github.com/breakzplatform/ts-autoserve/internal/notify"
	"github.com/breakzplatform/ts-autoserve/internal/probe"
	"github.com/breakzplatform/ts-autoserve/internal/service"
	"github.com/breakzplatform/ts-autoserve/internal/state"
	"github.com/breakzplatform/ts-autoserve/internal/status"
	"github.com/breakzplatform/ts-autoserve/internal/tsserve"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0". When it is
// not, buildVersion asks the Go toolchain what it recorded instead.
var version = "dev"

// buildVersion names the build without needing -ldflags. "go install ...@v0.1.0"
// records the module version; a build from a checkout records the commit, so
// a plain "go install ./cmd/ts-autoserve" reports dev+<commit> rather than dev.
func buildVersion() string {
	if version != "dev" {
		return version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev string
	var dirty bool
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return version
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	v := version + "+" + rev
	if dirty {
		v += "-dirty"
	}
	return v
}

func main() {
	// Commands come first, flags after. Everything about the OS service is
	// grouped under "service", because that is a different subject from the
	// daemon's own work: "service status" is whether the daemon is running,
	// while plain "status" is what it has published.
	//   ts-autoserve                      run the daemon
	//   ts-autoserve service install      install and start the user service
	//   ts-autoserve service uninstall    stop and remove it
	//   ts-autoserve service status       is it installed and running?
	//   ts-autoserve status [-json]       what is published, the URLs and processes
	//   ts-autoserve version
	cmd, sub := "", ""
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}

	fs := flag.NewFlagSet("ts-autoserve", flag.ExitOnError)
	fs.Usage = usage(fs)
	var (
		cfgPath = fs.String("config", config.DefaultPath(), "path to config.yaml")
		mode    = fs.String("mode", "", "publish policy: dev, agent, both or all (default: both, or what the config says)")
		once    = fs.Bool("once", false, "run a single pass and exit")
		dryRun  = fs.Bool("dry-run", false, "report what would be published, change nothing")
		verbose = fs.Bool("v", false, "debug logging")
		asJSON  = fs.Bool("json", false, "status: print JSON instead of text")
		showVer = fs.Bool("version", false, "print version and exit")
	)
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	if *showVer {
		cmd = "version"
	}
	var err error
	switch cmd {
	case "":
		err = run(*cfgPath, *mode, *once, *dryRun)
	case "service":
		err = serviceCommand(sub, fs, *cfgPath, *mode)
	case "status":
		err = statusCommand(*cfgPath, *asJSON)
	case "version":
		fmt.Println("ts-autoserve", buildVersion())
	case "help":
		fs.Usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		fs.Usage()
		os.Exit(2)
	}
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func usage(fs *flag.FlagSet) func() {
	return func() {
		fmt.Fprint(os.Stderr, `ts-autoserve publishes local dev servers on your tailnet.

Usage:
  ts-autoserve [flags]              run the daemon
  ts-autoserve service install      install and start it as a user service
                                    (-mode dev|agent|both|all writes the choice
                                    to the config file; default is both)
  ts-autoserve service uninstall    stop the user service and remove it
  ts-autoserve service status       is the service installed and running?
  ts-autoserve status [-json]       published URLs and the process behind each
  ts-autoserve version              print version (also -version)

Flags:
`)
		fs.PrintDefaults()
	}
}

// serviceCommand handles everything about running as an OS service.
func serviceCommand(sub string, fs *flag.FlagSet, cfgPath, mode string) error {
	switch sub {
	case "install":
		return manageService(true, cfgPath, mode)
	case "uninstall":
		return manageService(false, "", "")
	case "status":
		st, err := service.Status()
		if err != nil {
			return err
		}
		state := "not installed"
		switch {
		case st.Installed && st.Running:
			state = "running"
		case st.Installed:
			state = "installed, not running"
		}
		fmt.Printf("service: %s (%s)\n", state, st.Detail)
		fmt.Println("file:", st.Path)
		fmt.Println("config:", config.DefaultPath())
		return nil
	case "":
		fs.Usage()
		return fmt.Errorf("service needs a subcommand: install, uninstall or status")
	default:
		fs.Usage()
		return fmt.Errorf("unknown service subcommand %q", sub)
	}
}

// statusCommand reports what tailscaled publishes. It never writes the serve
// config.
func statusCommand(cfgPath string, asJSON bool) error {
	ctx := context.Background()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	pub := tsserve.New()
	node, err := pub.DNSName(ctx)
	if err != nil {
		return fmt.Errorf("%w (is tailscaled running?)", err)
	}
	published, err := pub.Serving(ctx)
	if err != nil {
		return err
	}
	rec, err := state.New(state.DefaultPath()).Load()
	if err != nil && !errors.Is(err, state.ErrNoRecord) {
		return err
	}
	managed := make(map[int]bool, len(rec))
	for port, grant := range rec {
		managed[port] = grant.Mapping
	}
	st, err := service.Status()
	if err != nil {
		return err
	}
	// The same discovery the daemon polls with names the process behind each
	// port. Without it the report still stands, only with no processes in it.
	listening := map[int]status.Listening{}
	for _, src := range sources(ctx, cfg.Docker) {
		ls, err := src.Listeners(ctx)
		if err != nil {
			slog.Warn("cannot list listening ports; their processes are not shown", "source", src.Name(), "err", err)
		}
		for _, l := range ls {
			if _, dup := listening[l.Port]; !dup { // the daemon's precedence: first source wins
				listening[l.Port] = status.Listening{Process: status.Process{PID: l.PID, Name: l.Proc}, Source: l.Source}
			}
		}
	}
	report := status.Build(node, published, managed, listening, status.Service{
		Installed: st.Installed, Running: st.Running, Detail: st.Detail, File: st.Path,
	})
	if asJSON {
		return status.WriteJSON(os.Stdout, report)
	}
	status.WriteText(os.Stdout, report)
	return nil
}

// manageService installs or removes the OS service, so nobody has to copy a
// plist or a unit file by hand.
func manageService(install bool, cfgPath, mode string) error {
	if !install {
		path, err := service.Uninstall()
		if err != nil {
			return err
		}
		fmt.Println("removed", path)
		return nil
	}

	// A mode chosen at install time goes in the config file rather than into
	// the service definition, so it stays visible and editable afterwards
	// without reinstalling anything.
	if mode != "" {
		m, err := config.ParseMode(mode)
		if err != nil {
			return err
		}
		if err := config.WriteMode(cfgPath, m); err != nil {
			return err
		}
	}

	bin, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot find my own path: %w", err)
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		return err
	}

	// Carry the Telegram token through, if the config asks for one and it is
	// set here: a service does not inherit the shell's environment. With an
	// env_file the daemon reads the token itself, so no copy goes in the
	// service definition to fall out of date.
	env := map[string]string{}
	if cfg, err := config.Load(config.DefaultPath()); err == nil && cfg.EnvFile == "" {
		if name := cfg.Notify.Telegram.TokenEnv; name != "" {
			if v := os.Getenv(name); v != "" {
				env[name] = v
			}
		}
	}

	path, err := service.Install(bin, env)
	if err != nil {
		return err
	}
	fmt.Println("installed and started:", path)
	fmt.Println("running:", bin)
	fmt.Println("config:", config.DefaultPath())
	if hint := service.LingerHint(); hint != "" {
		fmt.Println("note:", hint)
	}
	return nil
}

// checkFunnel makes sure the ports in funnel_ports can go public, and says
// loudly that they will. A Funnel port asked for in the config and refused by
// the tailnet is an error at startup, not a surprise at the first publish.
func checkFunnel(ctx context.Context, pub *tsserve.Client, funnel map[int]bool, dryRun bool) error {
	if len(funnel) == 0 {
		return nil
	}
	ports := make([]int, 0, len(funnel))
	for port := range funnel {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	if err := pub.CheckFunnel(ctx, ports); err != nil {
		return fmt.Errorf("%w (funnel_ports in the config asks for it)", err)
	}
	pub.Funnel = funnel
	for _, port := range ports {
		slog.Warn("Funnel: this port is published on the PUBLIC INTERNET, with no authentication; anyone with the URL can reach the server behind it",
			"port", port, "dry_run", dryRun)
	}
	return nil
}

// sources lists where listening services come from: Docker, when it is in
// use, then the host. Docker goes first so that a port a container publishes
// is named after the container, not after the proxy process Docker runs for
// it on the host.
func sources(ctx context.Context, cfg config.Docker) []discover.Source {
	if cfg.Enabled != nil && !*cfg.Enabled {
		return []discover.Source{discover.Host{}}
	}
	// With no Docker source, nothing could say whether a container behind
	// Docker's proxy opted out.
	host := discover.Host{HideDockerProxy: true}
	insist := cfg.Enabled != nil && *cfg.Enabled
	socket := discover.DockerSocket(cfg.Socket)
	if socket == "" {
		if insist {
			slog.Warn("docker.enabled is true but no Docker socket was found; set docker.socket")
		}
		return []discover.Source{host}
	}
	if _, err := os.Stat(socket); err != nil && !insist {
		return []discover.Source{host} // DOCKER_HOST names a socket that is not there
	}
	docker := discover.NewDocker(socket)
	// Kept even when Docker does not answer yet: it may start after us, and
	// the source picks it up on the next poll.
	if err := docker.Ping(ctx); err != nil {
		slog.Warn("Docker does not answer; container ports wait until it does (docker.enabled: false turns this off)", "err", err)
	} else {
		slog.Debug("watching Docker containers", "socket", socket)
	}
	return []discover.Source{docker, discover.Host{}}
}

// newDaemon makes the checks that decide whether the daemon may start at all,
// gives pub the Funnel and Services settings they allow, and wires up the rest.
func newDaemon(ctx context.Context, cfg config.Config, pub *tsserve.Client, store *state.Store, dryRun bool) (*daemon.Daemon, error) {
	host, err := pub.DNSName(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w (is tailscaled running, and does this user have serve permission? see README)", err)
	}

	if err := checkFunnel(ctx, pub, cfg.Funnel, dryRun); err != nil {
		return nil, err
	}
	if len(cfg.Service) > 0 {
		if err := pub.CheckServices(ctx); err != nil {
			return nil, fmt.Errorf("%w (the services block in the config asks for it)", err)
		}
		pub.Services = cfg.Service
		for port, svc := range cfg.Service {
			slog.Info("port gets a service name once published; the service must exist in the admin console and this node be approved to host it",
				"port", port, "service", svc)
		}
	}

	d := daemon.New(cfg, sources(ctx, cfg.Docker), pub, nil)
	d.DryRun = dryRun
	d.Store = store
	// Probe the address Serve forwards to: answering there is what keeps the
	// published URL from failing.
	readyTimeout := time.Duration(*cfg.ReadyTimeout)
	if readyTimeout > 0 {
		d.Ready = func(ctx context.Context, port int) bool {
			return probe.HTTP(ctx, fmt.Sprintf("127.0.0.1:%d", port), readyTimeout) == nil
		}
	}

	slog.Info("ts-autoserve starting",
		"version", buildVersion(), "node", host, "mode", cfg.Mode,
		"interval", cfg.Interval, "grace", cfg.Grace, "ready_timeout", readyTimeout, "dry_run", dryRun,
		"state", state.DefaultPath())
	return d, nil
}

func run(cfgPath, mode string, once, dryRun bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return start(ctx, tsserve.New(), cfgPath, mode, once, dryRun)
}

func start(ctx context.Context, pub *tsserve.Client, cfgPath, mode string, once, dryRun bool) error {
	cfg, refused := load(cfgPath, mode)
	store := state.New(state.DefaultPath()) // after load: the env file may move it
	if !dryRun {
		if err := store.Lock(); err != nil {
			return errors.Join(refused, err)
		}
	}
	var d *daemon.Daemon
	if refused == nil {
		d, refused = prepare(ctx, pub, store, cfg, dryRun)
	}
	if refused != nil {
		if dryRun {
			return refused
		}
		return errors.Join(refused, daemon.Abandon(ctx, pub, store))
	}
	return execute(ctx, d, once)
}

// load reads the config, and the env file it names.
func load(cfgPath, mode string) (config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		// Even so: it may say where the state file is, which the cleanup needs.
		return cfg, errors.Join(err, config.ApplyEnvFile(cfg.EnvFile))
	}
	// -mode overrides the file for this run only; `service install -mode` is
	// how a choice is made to stick.
	if mode != "" {
		if cfg.Mode, err = config.ParseMode(mode); err != nil {
			return cfg, errors.Join(err, config.ApplyEnvFile(cfg.EnvFile))
		}
	}
	// Before anything reads a token: the env file is where it may live.
	return cfg, config.ApplyEnvFile(cfg.EnvFile)
}

// prepare builds the daemon the config describes.
func prepare(ctx context.Context, pub *tsserve.Client, store *state.Store, cfg config.Config, dryRun bool) (*daemon.Daemon, error) {
	notifiers, err := notify.FromConfig(cfg.Notify)
	if err != nil {
		return nil, err
	}
	messages, err := notify.ParseMessages(cfg.Notify.Messages)
	if err != nil {
		return nil, err
	}
	d, err := newDaemon(ctx, cfg, pub, store, dryRun)
	if err != nil {
		return nil, err
	}
	d.Notifiers = notifiers
	d.Messages = messages
	return d, nil
}

func execute(ctx context.Context, d *daemon.Daemon, once bool) error {
	if once {
		return d.Once(ctx)
	}
	return d.Run(ctx)
}
