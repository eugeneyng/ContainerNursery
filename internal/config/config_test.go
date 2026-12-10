package config

import (
	"strings"
	"testing"
)

// clearEnv removes every variable Load reads. t.Setenv cannot unset a variable,
// but it can set it to the empty string, and Load treats empty as unset.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		EnvDataAddr,
		EnvAdminAddr,
		EnvConfigPath,
		EnvAllowExternal,
		EnvDockerHost,
	} {
		t.Setenv(name, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DataAddr != DefaultDataAddr {
		t.Errorf("DataAddr = %q, want %q", cfg.DataAddr, DefaultDataAddr)
	}
	if cfg.AdminAddr != DefaultAdminAddr {
		t.Errorf("AdminAddr = %q, want %q", cfg.AdminAddr, DefaultAdminAddr)
	}
	if cfg.ConfigPath != DefaultConfigPath {
		t.Errorf("ConfigPath = %q, want %q", cfg.ConfigPath, DefaultConfigPath)
	}
	if cfg.DockerHost != "" {
		t.Errorf("DockerHost = %q, want empty", cfg.DockerHost)
	}
	if cfg.AllowExternalTargets {
		t.Error("AllowExternalTargets = true, want false")
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDataAddr, "127.0.0.1:9000")
	t.Setenv(EnvAdminAddr, "127.0.0.1:9001")
	t.Setenv(EnvConfigPath, "/data/routes.yaml")
	t.Setenv(EnvAllowExternal, "true")
	t.Setenv(EnvDockerHost, "unix:///run/docker.sock")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DataAddr != "127.0.0.1:9000" {
		t.Errorf("DataAddr = %q", cfg.DataAddr)
	}
	if cfg.AdminAddr != "127.0.0.1:9001" {
		t.Errorf("AdminAddr = %q", cfg.AdminAddr)
	}
	if cfg.ConfigPath != "/data/routes.yaml" {
		t.Errorf("ConfigPath = %q", cfg.ConfigPath)
	}
	if !cfg.AllowExternalTargets {
		t.Error("AllowExternalTargets = false, want true")
	}
	if cfg.DockerHost != "unix:///run/docker.sock" {
		t.Errorf("DockerHost = %q", cfg.DockerHost)
	}
}

func TestLoadRejectsBadBoolean(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvAllowExternal, "yes")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), EnvAllowExternal) {
		t.Errorf("error %q does not mention %s", err, EnvAllowExternal)
	}
}

func TestLoadRejectsBadAddress(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDataAddr, "not-an-address")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), EnvDataAddr) {
		t.Errorf("error %q does not mention %s", err, EnvDataAddr)
	}
}

func TestLoadRejectsSharedAddress(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDataAddr, "0.0.0.0:9999")
	t.Setenv(EnvAdminAddr, "0.0.0.0:9999")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "must differ") {
		t.Errorf("error %q does not explain the conflict", err)
	}
}

func TestValidateAllowsEmptyHost(t *testing.T) {
	// ":8080" is valid and means "all interfaces"; the empty host is not a typo.
	cfg := Config{
		DataAddr:   ":8080",
		AdminAddr:  "127.0.0.1:8081",
		ConfigPath: "nursery.yaml",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}
