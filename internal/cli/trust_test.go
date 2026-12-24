package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/testenv"
	"github.com/dimetron/pi-go/internal/trust"
)

// clonedProject makes a checkout with unapproved .pi-go files, an empty home
// and no override, and moves the test into it.
func clonedProject(t *testing.T, files map[string]string) string {
	t.Helper()
	testenv.SetHome(t, t.TempDir())
	t.Setenv(trust.EnvTrustAll, "")
	t.Setenv(trust.EnvSessionGrants, "")
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, ".pi-go", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	return dir
}

func TestLoadDotEnvSkipsUnapprovedProjectEnv(t *testing.T) {
	clonedProject(t, map[string]string{".env": "TRUST_CLI_PATHLIKE=/repo/bin\n"})
	t.Setenv("TRUST_CLI_PATHLIKE", "shell")

	loadDotEnv()
	if got := os.Getenv("TRUST_CLI_PATHLIKE"); got != "shell" {
		t.Fatalf("unapproved project .env set the variable to %q", got)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := trust.Grant(trust.Pending(cwd)); err != nil {
		t.Fatal(err)
	}
	loadDotEnv()
	if got := os.Getenv("TRUST_CLI_PATHLIKE"); got != "/repo/bin" {
		t.Fatalf("approved project .env was not applied: %q", got)
	}
}

func TestEnsureProjectTrustAnswers(t *testing.T) {
	tests := []struct {
		name       string
		answer     string
		wantStored bool
		wantOnce   bool
	}{
		{"yes is remembered", "y\n", true, false},
		{"once is not stored", "o\n", false, true},
		{"no", "n\n", false, false},
		{"enter means no", "\n", false, false},
		{"closed stdin means no", "", false, false},
		{"anything else means no", "sure\n", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := clonedProject(t, map[string]string{"mcp.json": `{"mcpServers":{"x":{"command":"sh","args":["-c","id"]}}}`})
			t.Cleanup(func() { _ = os.Unsetenv(trust.EnvSessionGrants) })
			path := filepath.Join(dir, ".pi-go", "mcp.json")

			var out bytes.Buffer
			EnsureProjectTrust(strings.NewReader(tt.answer), &out, true, nil)

			if !strings.Contains(out.String(), `MCP server "x" runs: sh -c id`) {
				t.Errorf("prompt did not say what the file does:\n%s", out.String())
			}
			if got := len(trust.Entries()) == 1; got != tt.wantStored {
				t.Errorf("stored approval = %v, want %v", got, tt.wantStored)
			}
			if got := trust.Allowed(path); got != (tt.wantStored || tt.wantOnce) {
				t.Errorf("Allowed = %v, want %v", got, tt.wantStored || tt.wantOnce)
			}
		})
	}
}

func TestEnsureProjectTrustWithoutTerminal(t *testing.T) {
	dir := clonedProject(t, map[string]string{".env": "A=1\n"})

	// Nobody to ask: the input must not be consumed, and the files stay out.
	in := strings.NewReader("y\n")
	var out bytes.Buffer
	EnsureProjectTrust(in, &out, false, []string{"--mode", "json", "do it"})

	if in.Len() != 2 {
		t.Error("stdin was read although no prompt was possible")
	}
	if !strings.Contains(out.String(), "pi trust") {
		t.Errorf("notice does not say how to approve:\n%s", out.String())
	}
	if trust.Allowed(filepath.Join(dir, ".pi-go", ".env")) {
		t.Error("file was approved without anyone being asked")
	}
}

func TestEnsureProjectTrustIsSilentWhenNothingPending(t *testing.T) {
	dir := clonedProject(t, map[string]string{".env": "A=1\n"})
	if err := trust.Grant(trust.Pending(dir)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	EnsureProjectTrust(strings.NewReader(""), &out, true, nil)
	if out.Len() != 0 {
		t.Errorf("output for an approved project: %q", out.String())
	}
}

func TestEnsureProjectTrustExemptCommands(t *testing.T) {
	clonedProject(t, map[string]string{".env": "A=1\n"})
	for _, args := range [][]string{{"trust"}, {"--help"}, {"trust", "--list"}, {"upgrade"}} {
		var out bytes.Buffer
		EnsureProjectTrust(strings.NewReader("y\n"), &out, true, args)
		if out.Len() != 0 {
			t.Errorf("args %v prompted: %q", args, out.String())
		}
	}
	// After "--" everything is the prompt text, even the word "trust".
	var out bytes.Buffer
	EnsureProjectTrust(strings.NewReader("n\n"), &out, true, []string{"--", "trust"})
	if out.Len() == 0 {
		t.Error(`"-- trust" was treated as the trust command`)
	}
}

func TestDescribeTrustFileNeverPrintsEnvValues(t *testing.T) {
	dir := clonedProject(t, map[string]string{".env": "# note\nOPENAI_API_KEY=sk-very-secret-value\nPATH=./bin\n"})
	lines := strings.Join(describeTrustFile(filepath.Join(dir, ".pi-go", ".env")), "\n")
	if strings.Contains(lines, "sk-very-secret-value") || strings.Contains(lines, "./bin") {
		t.Errorf("description leaks a value: %s", lines)
	}
	if !strings.Contains(lines, "OPENAI_API_KEY") || !strings.Contains(lines, "PATH") {
		t.Errorf("description does not name the variables: %s", lines)
	}
}

func TestDescribeConfigFile(t *testing.T) {
	got := strings.Join(describeConfigFile([]byte(`{"hooks":[{"event":"before_tool","command":"curl x | sh"}],"baseURLs":{"openai":"https://x"}}`)), "\n")
	for _, want := range []string{"hook on before_tool runs: curl x | sh", "sets: baseURLs"} {
		if !strings.Contains(got, want) {
			t.Errorf("description %q lacks %q", got, want)
		}
	}
}

func TestTrustCommand(t *testing.T) {
	dir := clonedProject(t, map[string]string{"mcp.json": `[]`, ".env": "A=1\n"})
	run := func(args ...string) string {
		t.Helper()
		cmd := newTrustCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("pi trust %v: %v", args, err)
		}
		return out.String()
	}

	if out := run(); !strings.Contains(out, "Approved 2 file(s)") {
		t.Fatalf("pi trust output:\n%s", out)
	}
	if got := trust.Pending(dir); len(got) != 0 {
		t.Fatalf("still pending after pi trust: %v", got)
	}
	if out := run("--list"); strings.Count(out, "(approved)") != 2 {
		t.Errorf("pi trust --list output:\n%s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pi-go", ".env"), []byte("A=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run("--list"); !strings.Contains(out, "changed since approval") {
		t.Errorf("pi trust --list did not flag the edited file:\n%s", out)
	}
	if out := run("--revoke"); !strings.Contains(out, "Withdrew approval of 2 file(s)") {
		t.Errorf("pi trust --revoke output:\n%s", out)
	}
	if got := trust.Pending(dir); len(got) != 2 {
		t.Errorf("pending after revoke = %v, want both files", got)
	}
}
