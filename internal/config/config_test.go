package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultAgentPatternMatchesAgents(t *testing.T) {
	cfg, err := Load("no-such-config.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, cmd := range []string{
		"/Users/me/.local/bin/claude",
		"node /opt/homebrew/bin/codex --resume",
		"/usr/local/bin/agy",
		"agy chat",
		"/opt/homebrew/bin/grok",
		"/Applications/Antigravity.app/Contents/MacOS/Antigravity",
	} {
		if !cfg.Agent.MatchString(cmd) {
			t.Errorf("agent pattern did not match %q", cmd)
		}
	}
}

func TestDefaultAgentPatternAvoidsSubstringTraps(t *testing.T) {
	// "agy" and "grok" are short enough to appear inside other names ("strategy", "ngrok").
	for _, cmd := range []string{
		"node /Users/me/strategy-dashboard/node_modules/.bin/vite",
		"/usr/bin/python3 /opt/legacy/server.py",
		"ngrok http 3000",
	} {
		if cfg, _ := Load("no-such-config.yaml"); cfg.Agent.MatchString(cmd) {
			t.Errorf("agent pattern wrongly matched %q", cmd)
		}
	}
}

func TestDefaultExcludesPortsSecurityMdCallsCatastrophic(t *testing.T) {
	cfg, err := Load("no-such-config.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, port := range []int{9222, 2375, 2376, 3306, 4444, 5432, 5900, 6379, 27017} {
		if !cfg.Exclude.Has(port) {
			t.Errorf("port %d is not excluded by default", port)
		}
	}
}

func TestLoadRejectsBadMode(t *testing.T) {
	cfg := Default()
	cfg.Mode = "sometimes"
	if _, err := compile(cfg); err == nil {
		t.Error("compile accepted an unknown mode")
	}
}

func TestWriteModeCreatesAConfigThatLoadsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.yaml")
	if err := WriteMode(path, ModeAgent); err != nil {
		t.Fatalf("WriteMode: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Mode != ModeAgent {
		t.Errorf("mode = %q, want agent", cfg.Mode)
	}
	// The rest of the defaults must survive a config that only sets the mode.
	if !cfg.Dev.Has(5173) || !cfg.Exclude.Has(9222) {
		t.Errorf("writing a mode dropped the default port lists")
	}
}

func TestWriteModeNeverRewritesSomeoneElsesConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := "# mine\nmode: dev\ngrace: 7\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := WriteMode(path, ModeAgent); err == nil {
		t.Error("WriteMode overwrote a config that sets another mode")
	}
	if err := WriteMode(path, ModeDev); err != nil {
		t.Errorf("WriteMode on a config already in that mode: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Errorf("config was rewritten:\n%s", got)
	}
}

func TestParseMode(t *testing.T) {
	for _, s := range []string{"dev", "agent", "both", "all"} {
		if _, err := ParseMode(s); err != nil {
			t.Errorf("ParseMode(%q): %v", s, err)
		}
	}
	if _, err := ParseMode("agents"); err == nil {
		t.Error("ParseMode accepted an unknown mode")
	}
}

func TestReadyProbeDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load("no-such-config.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if *cfg.ReadyTimeout != Duration(2*time.Second) || *cfg.ReadyMaxWait != Duration(time.Minute) {
		t.Errorf("defaults: ready_timeout %v, ready_max_wait %v", *cfg.ReadyTimeout, *cfg.ReadyMaxWait)
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ready_timeout: 0\nready_max_wait: 30s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	// An explicit 0 turns the probe off rather than falling back to the default.
	if *cfg.ReadyTimeout != 0 || *cfg.ReadyMaxWait != Duration(30*time.Second) {
		t.Errorf("file: ready_timeout %v, ready_max_wait %v", *cfg.ReadyTimeout, *cfg.ReadyMaxWait)
	}
}

func TestReadyProbeRejectsNegativeDurations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, body := range []string{"ready_timeout: -1s\n", "ready_max_wait: -1s\n", "ready_timeout: 5\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("Load accepted %q", body)
		}
	}
}

func TestDockerBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for body, want := range map[string]string{
		"mode: dev\n":                 "auto ",
		"docker:\n  enabled: false\n": "false ",
		"docker:\n  enabled: true\n  socket: /run/user/1000/docker.sock\n": "true /run/user/1000/docker.sock",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		got := "auto"
		if e := cfg.Docker.Enabled; e != nil {
			got = map[bool]string{true: "true", false: "false"}[*e]
		}
		if got += " " + cfg.Docker.Socket; got != want {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
}

func TestFunnelPorts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	load := func(body string) (Config, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := load("mode: dev\n")
	if err != nil || len(cfg.Funnel) != 0 {
		t.Fatalf("default: funnel %v, err %v; want nothing public", cfg.Funnel, err)
	}
	cfg, err = load(`funnel_ports: ["8443", "10000"]` + "\n")
	if err != nil || !cfg.Funnel[8443] || !cfg.Funnel[10000] || cfg.Funnel[443] {
		t.Fatalf("funnel %v, err %v; want 8443 and 10000", cfg.Funnel, err)
	}
	for body, want := range map[string]string{
		`funnel_ports: ["5173"]`:                              "only serves ports 443, 8443 and 10000, not 5173",
		`funnel_ports: ["8000-9000"]`:                         "not a port",
		"funnel_ports: [\"8443\"]\nexclude_ports: [\"8443\"]": "also in exclude_ports",
	} {
		if _, err := load(body + "\n"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want one containing %q", body, err, want)
		}
	}
}

func TestServices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	load := func(body string) (Config, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := load("services:\n  \"5173\": web\n  \"3000\": svc:api\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Service[5173] != "svc:web" || cfg.Service[3000] != "svc:api" || len(cfg.Service) != 2 {
		t.Fatalf("services = %v", cfg.Service)
	}
	for body, want := range map[string]string{
		"services:\n  \"web\": web\n":                               "not a port",
		"services:\n  \"5173\": Not_A_Label\n":                      "not a valid DNS label",
		"services:\n  \"5173\": web\n  \"5174\": svc:web\n":         "given to both 5173 and 5174",
		"services:\n  \"5432\": db\n":                               "also in exclude_ports",
		"funnel_ports: [\"8443\"]\nservices:\n  \"8443\": public\n": "also in funnel_ports",
	} {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err %v, want one containing %q", body, err, want)
		}
	}
}
