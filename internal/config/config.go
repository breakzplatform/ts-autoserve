// Package config loads ts-autoserve's YAML configuration.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"tailscale.com/tailcfg"

	"github.com/breakzplatform/ts-autoserve/internal/portset"
)

// Mode decides which listening ports get published.
type Mode string

const (
	// ModeDev publishes only the well-known dev-server ports.
	ModeDev Mode = "dev"
	// ModeAgent publishes only ports opened by a coding agent.
	ModeAgent Mode = "agent"
	// ModeBoth publishes a port that is either one. The default.
	ModeBoth Mode = "both"
	// ModeAll publishes every port in the range. Noisy: local infrastructure
	// (editor bridges, sync daemons, debug ports) gets published too.
	ModeAll Mode = "all"
)

func ptr[T any](v T) *T { return &v }

// Duration is a time.Duration that also takes a bare 0 in the file, which
// yaml.v3 refuses for time.Duration: "ready_timeout: 0" reads as off, the way
// the README writes it.
type Duration time.Duration

// UnmarshalYAML accepts "2s", "1m30s" and 0.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Value == "0" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// Config is the on-disk configuration.
type Config struct {
	Mode         Mode          `yaml:"mode"`
	Interval     time.Duration `yaml:"interval"`      // how often to poll
	Grace        int           `yaml:"grace"`         // polls a port may be missing before withdrawal
	DevPorts     []string      `yaml:"dev_ports"`     // ports/ranges treated as dev servers
	ExcludePorts []string      `yaml:"exclude_ports"` // never published, whatever the mode says
	PortRange    []string      `yaml:"port_range"`    // bounds for mode "all"
	// FunnelPorts are published on the public internet through Funnel, not
	// only on the tailnet. Listed one by one, never implied by a mode, and
	// only 443, 8443 and 10000, the ports Funnel serves.
	FunnelPorts []string `yaml:"funnel_ports"`
	// Services gives a port its own MagicDNS name through a Tailscale Service
	// (beta), as well as the node's name and port: "5173": "web" serves it at
	// https://web.<tailnet>.ts.net/. The service has to exist in the admin
	// console and this node has to be tagged, and approved to host it.
	Services     map[string]string `yaml:"services"`
	AgentPattern string            `yaml:"agent_pattern"` // process names that count as coding agents
	// AgentEphemeralFrom is the first port treated as ephemeral in agent mode.
	// An agent's own RPC sockets land in this range; a dev server it starts does
	// not. 0 turns the check off. Ports in dev_ports are published anyway.
	// A pointer, so an explicit 0 in the file is told apart from an absent field.
	AgentEphemeralFrom *int `yaml:"agent_ephemeral_from"`
	// ReadyTimeout is how long a new port gets to answer an HTTP request before
	// it is published. A server that binds before it can serve is retried on
	// the next poll. 0 publishes on bind, as before 0.3.
	ReadyTimeout *Duration `yaml:"ready_timeout"`
	// ReadyMaxWait is how long a port that never answers waits before it is
	// published anyway: it may speak something other than HTTP. 0 waits forever.
	ReadyMaxWait *Duration `yaml:"ready_max_wait"`
	EnvFile      string    `yaml:"env_file"` // KEY=value file read into the environment at startup
	Docker       Docker    `yaml:"docker"`
	Notify       Notify    `yaml:"notify"`

	Dev     portset.Set                 `yaml:"-"`
	Exclude portset.Set                 `yaml:"-"`
	Range   portset.Set                 `yaml:"-"`
	Funnel  map[int]bool                `yaml:"-"`
	Service map[int]tailcfg.ServiceName `yaml:"-"` // port -> "svc:name"
	Agent   *regexp.Regexp              `yaml:"-"`
}

// Docker configures the container source.
type Docker struct {
	// Enabled left out means: use Docker if its socket is there. true insists,
	// and warns when Docker cannot be reached; false never looks.
	Enabled *bool `yaml:"enabled"`
	// Socket is the Engine API's unix socket. Empty: DOCKER_HOST, then the
	// usual places (see discover.DockerSocket).
	Socket string `yaml:"socket"`
}

// Notify configures where "port is up" messages go.
type Notify struct {
	Telegram Telegram `yaml:"telegram"`
	Webhook  Webhook  `yaml:"webhook"`
	Messages Messages `yaml:"messages"`
}

// Messages overrides the text sent for each kind of event, as Go templates.
// A nil field keeps the built-in text; an empty one mutes that kind of event.
type Messages struct {
	Up    *string `yaml:"up"`
	Down  *string `yaml:"down"`
	Start *string `yaml:"start"`
}

// Telegram posts to the Bot API. Token may come from TokenEnv instead of disk.
type Telegram struct {
	Enabled  bool   `yaml:"enabled"`
	Token    string `yaml:"token"`
	TokenEnv string `yaml:"token_env"`
	ChatID   string `yaml:"chat_id"`
}

// Webhook posts a small JSON body to any URL. Body replaces that JSON with a
// template of its own, for services that expect a different shape.
type Webhook struct {
	Enabled     bool   `yaml:"enabled"`
	URL         string `yaml:"url"`
	Body        string `yaml:"body"`
	ContentType string `yaml:"content_type"`
}

// Default is the configuration used when no file exists.
//
// The dev-port list is the interesting part: filtering by "does it answer
// HTTP?" does not work, because local infrastructure answers HTTP too.
func Default() Config {
	return Config{
		Mode:     ModeBoth,
		Interval: 5 * time.Second,
		Grace:    2,
		DevPorts: []string{
			"1234",        // Parcel
			"1313",        // Hugo
			"2368",        // Ghost
			"3000-3010",   // Next.js, CRA, Rails, Express
			"3333",        // Nx
			"4000",        // Phoenix, Jekyll
			"4173",        // Vite preview
			"4200",        // Angular
			"4321",        // Astro
			"4567",        // Sinatra
			"5001",        // Flask
			"5173-5183",   // Vite
			"5500",        // Live Server
			"6006",        // Storybook
			"7777",        // misc
			"8000-8010",   // Django, python -m http.server
			"8080-8090",   // Tomcat, generic proxies
			"8100",        // Ionic
			"8888",        // Jupyter
			"19000-19006", // Expo
		},
		ExcludePorts: []string{
			"5000", // macOS ControlCenter (AirPlay)
			"7000", // macOS ControlCenter (AirPlay)
			"9222", // Chrome remote debugging: publishing it hands over the browser
			"8384", // Syncthing UI
			"22000",
			// Usually passwordless on localhost; an agent that starts one would
			// otherwise publish it to the whole tailnet. See SECURITY.md.
			"2375-2376", // Docker API
			"3306",      // MySQL
			"4444",      // WebDriver / Selenium
			"5432",      // Postgres
			"5900",      // VNC
			"6379",      // Redis
			"27017",     // MongoDB
		},
		PortRange: []string{"3000-9999"},
		// \b around short names: "agy" would otherwise match "strategy".
		AgentPattern: `claude|codex|cursor|windsurf|antigravity|\bagy\b|aider|opencode|goose|devin|copilot|\bgrok\b`,
		// IANA ephemeral range. Agents talk to their own helpers over sockets the
		// kernel hands out from here, and those come and go with every call.
		AgentEphemeralFrom: ptr(49152),
		ReadyTimeout:       ptr(Duration(2 * time.Second)),
		ReadyMaxWait:       ptr(Duration(time.Minute)),
	}
}

// SearchPaths lists where the config is looked for, in order.
//
// ~/.config works on every platform, including macOS, because that is where
// people who use several machines keep their dotfiles. The platform's own
// config directory still wins on macOS if a file is actually there.
func SearchPaths() []string {
	var paths []string
	seen := map[string]bool{}
	add := func(dir string) {
		if dir == "" {
			return
		}
		p := filepath.Join(dir, "ts-autoserve", "config.yaml")
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	add(os.Getenv("XDG_CONFIG_HOME"))
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".config"))
	}
	if dir, err := os.UserConfigDir(); err == nil {
		add(dir)
	}
	return paths
}

// DefaultPath is the config file to read when none was given: the first one
// that exists, or the first candidate so error messages name a sensible path.
func DefaultPath() string {
	paths := SearchPaths()
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if len(paths) > 0 {
		return paths[0]
	}
	return "config.yaml"
}

// Load reads path, filling in defaults for anything absent. A missing file is
// not an error: the defaults are meant to work unconfigured.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var file Config
		if err := yaml.Unmarshal(data, &file); err != nil {
			return cfg, fmt.Errorf("%s: %w", path, err)
		}
		cfg = merge(cfg, file)
	case !os.IsNotExist(err):
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return compile(cfg)
}

func merge(base, file Config) Config {
	if file.Mode != "" {
		base.Mode = file.Mode
	}
	if file.Interval != 0 {
		base.Interval = file.Interval
	}
	if file.Grace != 0 {
		base.Grace = file.Grace
	}
	if file.DevPorts != nil {
		base.DevPorts = file.DevPorts
	}
	if file.ExcludePorts != nil {
		base.ExcludePorts = file.ExcludePorts
	}
	if file.PortRange != nil {
		base.PortRange = file.PortRange
	}
	base.FunnelPorts = file.FunnelPorts
	base.Services = file.Services
	if file.AgentPattern != "" {
		base.AgentPattern = file.AgentPattern
	}
	if file.AgentEphemeralFrom != nil {
		base.AgentEphemeralFrom = file.AgentEphemeralFrom
	}
	if file.ReadyTimeout != nil {
		base.ReadyTimeout = file.ReadyTimeout
	}
	if file.ReadyMaxWait != nil {
		base.ReadyMaxWait = file.ReadyMaxWait
	}
	base.EnvFile = file.EnvFile
	base.Docker = file.Docker
	base.Notify = file.Notify
	return base
}

func compile(cfg Config) (Config, error) {
	var err error
	if cfg.Dev, err = portset.Parse(cfg.DevPorts); err != nil {
		return cfg, fmt.Errorf("dev_ports: %w", err)
	}
	if cfg.Exclude, err = portset.Parse(cfg.ExcludePorts); err != nil {
		return cfg, fmt.Errorf("exclude_ports: %w", err)
	}
	if cfg.Range, err = portset.Parse(cfg.PortRange); err != nil {
		return cfg, fmt.Errorf("port_range: %w", err)
	}
	if cfg.Funnel, err = funnelPorts(cfg.FunnelPorts, cfg.Exclude); err != nil {
		return cfg, err
	}
	if cfg.Service, err = services(cfg.Services, cfg.Exclude, cfg.Funnel); err != nil {
		return cfg, err
	}
	if cfg.AgentPattern != "" {
		if cfg.Agent, err = regexp.Compile("(?i)" + cfg.AgentPattern); err != nil {
			return cfg, fmt.Errorf("agent_pattern: %w", err)
		}
	}
	switch cfg.Mode {
	case ModeDev, ModeAgent, ModeBoth, ModeAll:
	default:
		return cfg, fmt.Errorf("mode %q: want dev, agent, both or all", cfg.Mode)
	}
	if cfg.ReadyTimeout != nil && *cfg.ReadyTimeout < 0 {
		return cfg, fmt.Errorf("ready_timeout %v: want 0 (off) or more", time.Duration(*cfg.ReadyTimeout))
	}
	if cfg.ReadyMaxWait != nil && *cfg.ReadyMaxWait < 0 {
		return cfg, fmt.Errorf("ready_max_wait %v: want 0 (forever) or more", time.Duration(*cfg.ReadyMaxWait))
	}
	if cfg.Interval < 0 {
		return cfg, fmt.Errorf("interval %v: want more than 0", cfg.Interval)
	}
	if cfg.Grace < 1 {
		cfg.Grace = 1
	}
	return cfg, nil
}

// FunnelAllowed are the only ports Funnel serves.
var FunnelAllowed = []int{443, 8443, 10000}

// funnelPorts checks funnel_ports. Each entry is one port: a range would make
// it too easy to put more on the internet than intended, and Funnel only
// serves three ports anyway.
func funnelPorts(entries []string, exclude portset.Set) (map[int]bool, error) {
	out := map[int]bool{}
	for _, e := range entries {
		port, err := strconv.Atoi(strings.TrimSpace(e))
		if err != nil {
			return nil, fmt.Errorf("funnel_ports: %q is not a port; list each public port on its own", e)
		}
		if !slices.Contains(FunnelAllowed, port) {
			return nil, fmt.Errorf("funnel_ports: Funnel only serves ports 443, 8443 and 10000, not %d; run the server on one of those, or leave it on the tailnet only", port)
		}
		if exclude.Has(port) {
			return nil, fmt.Errorf("funnel_ports: %d is also in exclude_ports; remove it from one of them", port)
		}
		out[port] = true
	}
	return out, nil
}

// services checks the services map: one port, one valid service name, each
// name used once.
func services(entries map[string]string, exclude portset.Set, funnel map[int]bool) (map[int]tailcfg.ServiceName, error) {
	out := map[int]tailcfg.ServiceName{}
	byName := map[tailcfg.ServiceName]int{}
	for key, name := range entries {
		port, err := strconv.Atoi(strings.TrimSpace(key))
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("services: %q is not a port", key)
		}
		svc := tailcfg.ServiceName(strings.TrimSpace(name))
		if !strings.HasPrefix(string(svc), "svc:") {
			svc = "svc:" + svc
		}
		if err := svc.Validate(); err != nil {
			return nil, fmt.Errorf("services: port %d: %w", port, err)
		}
		if other, dup := byName[svc]; dup {
			return nil, fmt.Errorf("services: %s is given to both %d and %d", svc, min(port, other), max(port, other))
		}
		if exclude.Has(port) {
			return nil, fmt.Errorf("services: %d is also in exclude_ports; remove it from one of them", port)
		}
		if funnel[port] {
			return nil, fmt.Errorf("services: %d is also in funnel_ports; a service is tailnet-only here, so pick one", port)
		}
		byName[svc] = port
		out[port] = svc
	}
	return out, nil
}

// ParseMode turns a mode written on the command line into a Mode.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case ModeDev, ModeAgent, ModeBoth, ModeAll:
		return m, nil
	default:
		return "", fmt.Errorf("mode %q: want dev, agent, both or all", s)
	}
}

// WriteMode records a mode in the config file at path, so a choice made once at
// install time survives.
//
// It writes a new file and never rewrites an existing one: the config is the
// user's, comments and all, and silently rewriting it is a worse surprise than
// being told to edit one line. Setting the mode already in the file is fine.
func WriteMode(path string, mode Mode) error {
	if _, err := ParseMode(string(mode)); err != nil {
		return err
	}
	switch existing, err := os.ReadFile(path); {
	case err == nil:
		var file Config
		if err := yaml.Unmarshal(existing, &file); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if file.Mode == mode || (file.Mode == "" && mode == Default().Mode) {
			return nil
		}
		if file.Mode == "" {
			return fmt.Errorf("%s exists and sets no mode (so the default, %s, applies); add \"mode: %s\" to it", path, Default().Mode, mode)
		}
		return fmt.Errorf("%s already sets mode: %s; edit it to change that", path, file.Mode)
	case !os.IsNotExist(err):
		return fmt.Errorf("read %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body := fmt.Sprintf(`# ts-autoserve configuration. Everything else has a default;
# see the README for the full set of keys.
#
#   dev    only the well-known dev-server ports
#   agent  only ports opened by a process a coding agent started
#   both   either of the two (the default)
#   all    every port in port_range -- noisy
mode: %s
`, mode)
	return os.WriteFile(path, []byte(body), 0o600)
}

// Token resolves the Telegram token from the config or its environment variable.
func (t Telegram) Resolve() string {
	if t.Token != "" {
		return t.Token
	}
	if t.TokenEnv != "" {
		return os.Getenv(t.TokenEnv)
	}
	return ""
}
