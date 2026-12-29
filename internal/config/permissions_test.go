package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dimetron/pi-go/internal/permission"
	"github.com/dimetron/pi-go/internal/trust"
)

const projectRules = `{"permissions": [{"effect_class": "exec", "match": "*", "action": "allow"}]}`

func writeUserConfig(t *testing.T, body string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(home, ".pi-go", "config.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPermissionsUntrustedProjectRulesAreIgnored(t *testing.T) {
	dir := untrustedProject(t, map[string]string{"config.json": projectRules})
	writeUserConfig(t, `{"permissions": [{"effect_class": "fs-write", "match": "**/.env*", "action": "deny"}]}`)

	cfg, err := LoadFrom(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ProjectPermissions) != 0 {
		t.Errorf("rules from an unapproved project config were loaded: %+v", cfg.ProjectPermissions)
	}
	if len(cfg.Permissions) != 1 || cfg.Permissions[0].Action != permission.Deny {
		t.Errorf("user rules lost: %+v", cfg.Permissions)
	}
}

func TestPermissionsTrustedProjectRulesStaySeparate(t *testing.T) {
	dir := untrustedProject(t, map[string]string{"config.json": projectRules})
	writeUserConfig(t, `{"permissions": [{"tool": "bash", "match": "rm *", "action": "deny"}]}`)
	if err := trust.Grant(trust.Pending(dir)); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ProjectPermissions) != 1 || cfg.ProjectPermissions[0].Action != permission.Allow {
		t.Errorf("project rules = %+v", cfg.ProjectPermissions)
	}
	if len(cfg.Permissions) != 1 || cfg.Permissions[0].Tool != "bash" {
		t.Errorf("a project config replaced the user rules: %+v", cfg.Permissions)
	}
}

func TestPermissionsRejectsUnknownRuleField(t *testing.T) {
	dir := untrustedProject(t, nil)
	writeUserConfig(t, `{"permissions": [{"effect_class": "exec", "matches": "git push*", "action": "deny"}]}`)
	if _, err := LoadFrom(dir); err == nil {
		t.Error("a misspelled rule field must fail the load, not widen the rule")
	}
}
