package config

import (
	"os"
	"path/filepath"
	"testing"
)

// ReadConfig layers onto a package-level koanf instance, so these cases share
// state. Each one asserts only on what it sets itself.

func TestReadConfigMissingDefaultPathIsNotAnError(t *testing.T) {
	t.Chdir(t.TempDir())

	if _, err := ReadConfig(DefaultConfigPath); err != nil {
		t.Fatalf("missing %s should fall back to defaults and env vars, got: %v", DefaultConfigPath, err)
	}
}

func TestReadConfigMissingExplicitPathIsAnError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.toml")

	_, err := ReadConfig(missing)
	if err == nil {
		t.Fatalf("explicitly requested config %s is missing, expected an error", missing)
	}
}

func TestReadConfigLoadsExplicitPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.toml")
	if err := os.WriteFile(path, []byte("port = 12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("ReadConfig(%s): %v", path, err)
	}
	if cfg.Port != 12345 {
		t.Errorf("Port = %d, want 12345 from %s", cfg.Port, path)
	}
}

func TestDerivationEventsDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.toml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("ReadConfig(%s): %v", path, err)
	}
	de := cfg.DerivationEvents
	if de.Enabled || de.Dir != "logs" || de.BucketMinutes != 15 || de.RetainDays != 14 {
		t.Errorf("DerivationEvents = %+v, want disabled, logs, 15, 14", de)
	}
}

func TestDerivationModifiersConfigDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.toml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("ReadConfig(%s): %v", path, err)
	}
	m := cfg.DerivationModifiers
	if m.Enabled || m.Start != 3 || m.Confirm != 10 || m.WindowSeconds != 1800 || m.UnseenSeconds != 3600 {
		t.Errorf("DerivationModifiers = %+v, want disabled, 3/10/1800/3600", m)
	}
}

// The removed end and zone_wide_cells keys are ignored (with a warning), not
// an error: a config written for the earlier learner still loads.
func TestDerivationModifiersConfigIgnoresRemovedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.toml")
	old := "[derivation_modifiers]\nenabled = true\nstart = 4\nend = 8\nzone_wide_cells = 3\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("ReadConfig(%s): %v", path, err)
	}
	if m := cfg.DerivationModifiers; !m.Enabled || m.Start != 4 || m.Confirm != 10 {
		t.Errorf("DerivationModifiers = %+v, want enabled with start 4, confirm 10", m)
	}
}

func TestConfigDerivationEventsChecks(t *testing.T) {
	read := func(body string) (configDefinition, error) {
		path := filepath.Join(t.TempDir(), "c.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return ReadConfig(path)
	}
	cfg, err := read("")
	if err != nil || cfg.DerivationEvents.Checks != "deviations" {
		t.Errorf("default: %q, %v; want deviations", cfg.DerivationEvents.Checks, err)
	}
	cfg, err = read("[derivation_events]\nchecks = \"all\"\n")
	if err != nil || cfg.DerivationEvents.Checks != "all" {
		t.Errorf("all: %q, %v", cfg.DerivationEvents.Checks, err)
	}
	if _, err := read("[derivation_events]\nchecks = \"bogus\"\n"); err == nil {
		t.Error("checks = bogus accepted")
	}
}
