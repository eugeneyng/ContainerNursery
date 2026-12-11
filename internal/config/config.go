// Package config defines the operational settings nursery reads from its
// environment at startup.
//
// This package deliberately does not know about routes. Which public host maps
// to which container is user data, stored in the YAML file owned by the store
// package and edited through the admin page. Keeping the two apart means the
// route file can be read, validated, and rewritten without touching the
// process-level settings that only change when nursery is (re)started.
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
)

// Default listen addresses and config location.
//
// Both listeners bind to every interface on purpose: nursery usually runs in a
// container, where 0.0.0.0 simply means "all interfaces of this container".
// Whether that is reachable from outside depends on which ports the container
// publishes. The admin listener has no authentication for now, so binding it
// publicly is a deliberate, documented risk rather than an oversight.
const (
	DefaultDataAddr   = "0.0.0.0:8080"
	DefaultAdminAddr  = "0.0.0.0:8081"
	DefaultConfigPath = "config.yaml"
)

// Environment variable names, kept as constants so tests and documentation
// cannot drift from the code.
const (
	EnvDataAddr      = "NURSERY_ADDR"
	EnvAdminAddr     = "NURSERY_ADMIN_ADDR"
	EnvConfigPath    = "NURSERY_CONFIG"
	EnvAllowExternal = "NURSERY_ALLOW_EXTERNAL_TARGETS"
	EnvRecreate      = "NURSERY_RECREATE_MISSING"
	EnvBlueprints    = "NURSERY_BLUEPRINTS"
)

// Config is the set of operational knobs that do not belong in the route file.
//
// DataAddr is where proxied traffic arrives (normally from the front proxy),
// AdminAddr is the separate admin UI, and ConfigPath points at the YAML route
// file. BlueprintPath is the directory used when RecreateMissing is enabled.
// The Docker endpoint is read directly by the Docker client from its standard
// environment variables, so it does not appear here.
type Config struct {
	DataAddr             string
	AdminAddr            string
	ConfigPath           string
	BlueprintPath        string
	AllowExternalTargets bool
	RecreateMissing      bool
}

// Load reads configuration from the environment, applies defaults, and
// validates the result. Any error means the process should not start: a bad
// listen address discovered at startup is much easier to diagnose than one
// discovered when the first request arrives.
func Load() (Config, error) {
	configPath := envOrDefault(EnvConfigPath, DefaultConfigPath)
	cfg := Config{
		DataAddr:      envOrDefault(EnvDataAddr, DefaultDataAddr),
		AdminAddr:     envOrDefault(EnvAdminAddr, DefaultAdminAddr),
		ConfigPath:    configPath,
		BlueprintPath: envOrDefault(EnvBlueprints, filepath.Join(filepath.Dir(configPath), "blueprints")),
	}

	// ParseBool is strict on purpose: a typo like "yes" or "1 " should fail
	// loudly rather than silently leaving a feature disabled.
	allowExternal, err := envBool(EnvAllowExternal)
	if err != nil {
		return Config{}, err
	}
	cfg.AllowExternalTargets = allowExternal

	recreate, err := envBool(EnvRecreate)
	if err != nil {
		return Config{}, err
	}
	cfg.RecreateMissing = recreate

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks the settings that can be checked without touching the
// network. In particular, the two listeners must not share an address: the
// data and admin handlers are mounted on separate servers, so an accidental
// duplicate would mean one of them silently never starts.
func (c Config) Validate() error {
	if err := validateAddr(EnvDataAddr, c.DataAddr); err != nil {
		return err
	}
	if err := validateAddr(EnvAdminAddr, c.AdminAddr); err != nil {
		return err
	}
	if c.DataAddr == c.AdminAddr {
		return fmt.Errorf("%s and %s must differ (both are %q)", EnvDataAddr, EnvAdminAddr, c.DataAddr)
	}
	if c.ConfigPath == "" {
		return fmt.Errorf("%s must not be empty", EnvConfigPath)
	}
	if c.BlueprintPath == "" && c.RecreateMissing {
		return fmt.Errorf("%s must not be empty when %s is enabled", EnvBlueprints, EnvRecreate)
	}
	return nil
}

// envBool parses an optional boolean variable. An unset or empty variable means
// false; malformed values fail instead of being silently treated as false.
func envBool(name string) (bool, error) {
	raw, ok := os.LookupEnv(name)
	if !ok || raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %q is not a boolean: %w", name, raw, err)
	}
	return value, nil
}

// validateAddr uses net.SplitHostPort rather than a regular expression so the
// same rules apply as when the listener is actually created: an empty host is
// allowed (":8080"), IPv6 needs brackets, and the port must parse.
func validateAddr(name, addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: %q is not a valid host:port: %w", name, addr, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("%s: %q has an invalid port %q", name, addr, port)
	}
	return nil
}

// envOrDefault treats an empty variable the same as an unset one. That makes
// `NURSERY_ADDR= binary` in a shell behave like deleting the variable, which is
// what people usually mean.
func envOrDefault(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
