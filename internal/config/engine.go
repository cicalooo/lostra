package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Launch modes for an engine profile.
const (
	LaunchAuto   = "auto"   // attach if a server answers, else start one
	LaunchAttach = "attach" // only attach; wait for a server started elsewhere
	LaunchNever  = "never"  // attach only if already up; never wait
)

// EngineProfile describes one Basalt install + server config.
type EngineProfile struct {
	Name           string   `yaml:"-"`
	Path           string   `yaml:"-"`
	Kind           string   `yaml:"kind"`   // basalt
	Build          string   `yaml:"build"`  // sm86 | sm120
	Root           string   `yaml:"root"`   // dir holding bin/basalt, serve/, .venv
	Config         string   `yaml:"config"` // basalt serve --config JSON
	Model          string   `yaml:"model"`  // model alias served (empty = first)
	URL            string   `yaml:"url"`    // default: from config server{host,port}
	APIKeyFile     string   `yaml:"api_key_file"`
	Launch         string   `yaml:"launch"`
	StopOnExit     bool     `yaml:"stop_on_exit"`
	StartupTimeout Duration `yaml:"startup_timeout"`
	StallTimeout   Duration `yaml:"stall_timeout"`
	// IdleSleep parks the model in RAM after this long without activity,
	// freeing VRAM; lostra wakes it when you type. 0 disables. Only for
	// servers lostra started.
	IdleSleep Duration `yaml:"idle_sleep"`
	// RestartOnCrash relaunches an owned server that dies and retries the
	// interrupted turn.
	RestartOnCrash bool     `yaml:"restart_on_crash"`
	ExtraArgs      []string `yaml:"extra_args"` // appended to basalt serve
}

// Binary returns the basalt launcher path.
func (p EngineProfile) Binary() string { return filepath.Join(p.Root, "bin", "basalt") }

// APIKey reads the API key file, if configured.
func (p EngineProfile) APIKey() (string, error) {
	if p.APIKeyFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(expand(p.APIKeyFile))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// ServeConfig is the subset of a basalt serve JSON config lostra reads.
type ServeConfig struct {
	Version int `json:"version"`
	Models  []struct {
		Model      string `json:"model"`
		Alias      string `json:"alias"`
		MaxContext int    `json:"max-context"`
		Vision     any    `json:"vision"`
	} `json:"models"`
	Server struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	} `json:"server"`
}

// ReadServeConfig parses the profile's basalt JSON config.
func (p EngineProfile) ReadServeConfig() (ServeConfig, error) {
	var sc ServeConfig
	b, err := os.ReadFile(p.Config)
	if err != nil {
		return sc, err
	}
	if err := json.Unmarshal(b, &sc); err != nil {
		return sc, fmt.Errorf("%s: %w", p.Config, err)
	}
	return sc, nil
}

// PackPath returns the pack file of the served model (relative paths resolve
// against the config file's directory, as Basalt does).
func (p EngineProfile) PackPath(sc ServeConfig) string {
	for _, m := range sc.Models {
		if p.Model == "" || m.Alias == p.Model {
			if filepath.IsAbs(m.Model) {
				return m.Model
			}
			return filepath.Join(filepath.Dir(p.Config), m.Model)
		}
	}
	return ""
}

// LoadEngines reads engines/*.yaml from the user dir then the project dir (project wins).
func LoadEngines(dirs Dirs, ws string) (map[string]EngineProfile, error) {
	out := map[string]EngineProfile{}
	for _, dir := range []string{filepath.Join(dirs.Config, "engines"), filepath.Join(ws, ".lostra", "engines")} {
		ents, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if e.IsDir() || !(strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			p, err := LoadEngine(path)
			if err != nil {
				return nil, err
			}
			out[p.Name] = p
		}
	}
	return out, nil
}

// LoadEngine reads and normalizes one engine profile.
func LoadEngine(path string) (EngineProfile, error) {
	var p EngineProfile
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	base := filepath.Base(path)
	p.Name = strings.TrimSuffix(strings.TrimSuffix(base, ".yaml"), ".yml")
	p.Path = path
	return p.Normalized()
}

// Normalized fills defaults (kind, build, launch, timeouts, URL, model) and validates.
func (p EngineProfile) Normalized() (EngineProfile, error) {
	if p.Kind == "" {
		p.Kind = "basalt"
	}
	if p.Build == "" {
		p.Build = "sm86"
	}
	if p.Launch == "" {
		p.Launch = LaunchAuto
	}
	if p.StartupTimeout == 0 {
		p.StartupTimeout = Duration(5 * time.Minute)
	}
	if p.StallTimeout == 0 {
		p.StallTimeout = Duration(3 * time.Minute)
	}
	p.Root = expand(p.Root)
	p.Config = expand(p.Config)
	var errs []error
	if p.Kind != "basalt" {
		errs = append(errs, fmt.Errorf("engine %s: kind %q not supported (only basalt)", p.Name, p.Kind))
	}
	switch p.Launch {
	case LaunchAuto, LaunchAttach, LaunchNever:
	default:
		errs = append(errs, fmt.Errorf("engine %s: launch must be auto|attach|never, got %q", p.Name, p.Launch))
	}
	if p.Launch == LaunchAuto && (p.Root == "" || p.Config == "") {
		errs = append(errs, fmt.Errorf("engine %s: launch auto needs root and config", p.Name))
	}
	if p.URL == "" {
		if p.Config == "" {
			errs = append(errs, fmt.Errorf("engine %s: give url or config", p.Name))
		} else if sc, err := p.ReadServeConfig(); err == nil {
			host, port := sc.Server.Host, sc.Server.Port
			if host == "" || host == "0.0.0.0" {
				host = "127.0.0.1"
			}
			if port == 0 {
				port = 8080
			}
			p.URL = fmt.Sprintf("http://%s:%d", host, port)
		} else {
			errs = append(errs, fmt.Errorf("engine %s: %w", p.Name, err))
		}
	}
	if p.Model == "" && p.Config != "" {
		if sc, err := p.ReadServeConfig(); err == nil && len(sc.Models) == 1 {
			p.Model = sc.Models[0].Alias
		}
	}
	return p, errors.Join(errs...)
}

// EngineNames returns sorted profile names.
func EngineNames(m map[string]EngineProfile) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return os.ExpandEnv(p)
}
