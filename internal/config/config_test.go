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
		EnvRecreate,
		EnvBlueprints,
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
	if cfg.AllowExternalTargets {
		t.Error("AllowExternalTargets = true, want false")
	}
	if cfg.RecreateMissing {
		t.Error("RecreateMissing = true, want false")
	}
	if cfg.BlueprintPath != "blueprints" {
		t.Errorf("BlueprintPath = %q, want %q next to the default config", cfg.BlueprintPath, "blueprints")
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDataAddr, "127.0.0.1:9000")
	t.Setenv(EnvAdminAddr, "127.0.0.1:9001")
	t.Setenv(EnvConfigPath, "/data/routes.yaml")
	t.Setenv(EnvAllowExternal, "true")
	t.Setenv(EnvRecreate, "true")
	t.Setenv(EnvBlueprints, "/data/snapshots")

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
	if !cfg.RecreateMissing {
		t.Error("RecreateMissing = false, want true")
	}
	if cfg.BlueprintPath != "/data/snapshots" {
		t.Errorf("BlueprintPath = %q", cfg.BlueprintPath)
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

func TestLoadDerivesBlueprintPathFromConfig(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvConfigPath, "/data/routes.yaml")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.BlueprintPath != "/data/blueprints" {
		t.Errorf("BlueprintPath = %q, want /data/blueprints", cfg.BlueprintPath)
	}
}

func TestLoadRejectsBadRecreateBoolean(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvRecreate, "yes")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), EnvRecreate) {
		t.Errorf("error %q does not mention %s", err, EnvRecreate)
	}
}

func TestValidateRequiresBlueprintPathWhenRecreating(t *testing.T) {
	cfg := Config{
		DataAddr:        ":8080",
		AdminAddr:       "127.0.0.1:8081",
		ConfigPath:      "config.yaml",
		RecreateMissing: true,
	}
	if err := cfg.Validate(); err == nil {
		t.Error("Validate() error = nil with recreation enabled and no path, want an error")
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
		ConfigPath: "config.yaml",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}
