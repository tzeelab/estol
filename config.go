package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// The tool was called agentbed before it was called estol. What is stored under the old name (docker labels, the
// agentbed-golden/ images, agentbed- container names, the colima profile, the lock directory) keeps it, because a lease
// or an image made by an older binary has to stay visible; the settings below accept both names, estol first.

// Env reads a setting of the tool from the environment: ESTOL_<name>, else the name it had before, AGENTBED_<name>.
func Env(name string) string {
	if v := os.Getenv("ESTOL_" + name); v != "" {
		return v
	}
	return os.Getenv("AGENTBED_" + name)
}

// withLegacyNames adds AGENTBED_<x> next to every ESTOL_<x> of env: the commands of the agents, the scripts and an older
// binary in a nested run may still read the old names.
func withLegacyNames(env map[string]string) {
	for k, v := range env {
		if strings.HasPrefix(k, "ESTOL_") {
			env["AGENTBED_"+strings.TrimPrefix(k, "ESTOL_")] = v
		}
	}
}

// Config is the optional per-user file that says which docker daemon estol talks to, so agents need no environment
// for it and the user's own docker context is never touched. Path: ESTOL_CONFIG or AGENTBED_CONFIG (the file must then
// exist; "{}" is a config that selects nothing), else $XDG_CONFIG_HOME/estol/config.json or .../agentbed/config.json
// when one exists, else ~/.config/estol/config.json or ~/.config/agentbed/config.json when one exists. No file at all
// is an empty config (the path returned is then the estol one, where a user would create it).
type Config struct {
	DockerHost string `json:"docker_host"` // unix:// socket, or tcp:// to a loopback address; $VAR and ${VAR} are expanded
	StartHint  string `json:"start_hint"`  // shown when that daemon cannot be reached (for example how to start its VM)
}

// ConfigPath returns the config file to read and whether it was named explicitly (ESTOL_CONFIG or AGENTBED_CONFIG).
func ConfigPath() (string, bool) {
	if p := Env("CONFIG"); p != "" {
		return p, true
	}
	var bases []string
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		bases = append(bases, x)
	}
	if h := os.Getenv("HOME"); h != "" {
		bases = append(bases, filepath.Join(h, ".config"))
	}
	for _, b := range bases {
		for _, dir := range []string{"estol", "agentbed"} {
			if p := filepath.Join(b, dir, "config.json"); fileExists(p) {
				return p, false
			}
		}
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".config", "estol", "config.json"), false
	}
	return "", false
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// ValidateHost accepts what the leases can work with: a unix socket, or tcp:// to this machine's loopback (a forwarded
// port). The containers' ports are published on 127.0.0.1 of the daemon's machine and the lease owner is a local pid.
func ValidateHost(h string) error {
	switch {
	case strings.HasPrefix(h, "unix://") && len(h) > len("unix://"):
		return nil
	case strings.HasPrefix(h, "tcp://"):
		u, err := url.Parse(h)
		if err != nil {
			return fmt.Errorf("docker host %q: %v", h, err)
		}
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			return nil
		}
		return fmt.Errorf("docker host %q: the daemon must run on this machine (its ports are published on 127.0.0.1); use a unix:// socket or a tcp:// loopback address", h)
	}
	return fmt.Errorf("docker host %q must be unix://PATH or tcp://127.0.0.1:PORT", h)
}

// inheritedHost is the DOCKER_HOST the docker CLI would pick up when no flag, variable or config file selected a daemon
// (ctx and host empty). It gets the same loopback-only check as --host; "" when there is nothing to check.
func inheritedHost(ctx, host string) (string, error) {
	h := os.Getenv("DOCKER_HOST")
	if ctx != "" || host != "" || h == "" {
		return "", nil
	}
	if err := ValidateHost(h); err != nil {
		return "", fmt.Errorf("DOCKER_HOST is set in the environment and no --host, --context or config file overrides it: %v", err)
	}
	return h, nil
}

func LoadConfig() (Config, error) {
	var c Config
	p, explicit := ConfigPath()
	if p == "" {
		return c, nil
	}
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) && !explicit {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("config file %s: %v", p, err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return c, nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %v", p, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return c, fmt.Errorf("%s: unexpected data after the config object", p)
	}
	if raw := c.DockerHost; raw != "" {
		c.DockerHost = os.ExpandEnv(raw)
		if c.DockerHost == "" {
			return c, fmt.Errorf("%s: docker_host %q expands to nothing (unset variable?)", p, raw)
		}
		if err := ValidateHost(c.DockerHost); err != nil {
			return c, fmt.Errorf("%s: %v", p, err)
		}
	}
	return c, nil
}
