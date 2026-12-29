package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNewUpgradeCmd(t *testing.T) {
	cmd := newUpgradeCmd()
	if cmd.Use != "upgrade" {
		t.Fatalf("Use = %q", cmd.Use)
	}
	if cmd.Short == "" || cmd.Long == "" {
		t.Fatal("expected help text")
	}
	if cmd.RunE == nil {
		t.Fatal("expected RunE")
	}
	if err := cmd.Args(cmd, []string{"extra"}); err == nil {
		t.Fatal("expected NoArgs error")
	}
}

func TestFetchLatestVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got == "" {
			t.Error("expected User-Agent header")
		}
		fmt.Fprint(w, `{"tag_name":"v1.2.3"}`)
	}))
	defer srv.Close()

	version, err := fetchLatestVersion(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("fetchLatestVersion: %v", err)
	}
	if version != "v1.2.3" {
		t.Fatalf("version = %q, want v1.2.3", version)
	}
}

func TestFetchLatestVersionHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	if _, err := fetchLatestVersion(context.Background(), srv.Client(), srv.URL); err == nil {
		t.Fatal("expected HTTP status error")
	}
}

func TestCheckForUpdateSkipsDisabledAndDevVersions(t *testing.T) {
	t.Setenv("PI_GO_UPDATE_CHECK", "0")
	checkForUpdate(context.Background(), "v1.0.0")
	checkForUpdate(context.Background(), "")
	checkForUpdate(context.Background(), "dev")
}

func TestFetchLatestVersionInvalidURLAndBadJSON(t *testing.T) {
	if _, err := fetchLatestVersion(context.Background(), http.DefaultClient, "://bad-url"); err == nil {
		t.Fatal("expected invalid URL error")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{`)
	}))
	defer srv.Close()
	if _, err := fetchLatestVersion(context.Background(), srv.Client(), srv.URL); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestFetchLatestVersionMissingTag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	if _, err := fetchLatestVersion(context.Background(), srv.Client(), srv.URL); err == nil {
		t.Fatal("expected missing tag_name error")
	}
}

func TestParseVersionPartsInvalidInputs(t *testing.T) {
	for _, version := range []string{"", "1..2", "1.x.2"} {
		if got := parseVersionParts(version); got != nil {
			t.Fatalf("parseVersionParts(%q) = %v, want nil", version, got)
		}
	}
}

func TestIsNewerVersion(t *testing.T) {
	tests := []struct {
		current string
		latest  string
		want    bool
	}{
		{"1.2.3", "v1.2.4", true},
		{"1.2.3+abc123", "v1.3.0", true},
		{"1.2.3", "v1.2.3", false},
		{"1.2.3", "v1.2.2", false},
		{"dev", "v1.2.3", false},
		{"1.10.0", "v1.9.9", false},
	}
	for _, tt := range tests {
		t.Run(tt.current+"/"+tt.latest, func(t *testing.T) {
			if got := isNewerVersion(tt.current, tt.latest); got != tt.want {
				t.Fatalf("isNewerVersion(%q, %q) = %v, want %v", tt.current, tt.latest, got, tt.want)
			}
		})
	}
}

// TestRunUpgradePowerShellCommand pins that the Windows upgrade runs PowerShell
// with the install script URL piped into iex — the same one-liner as the
// quickinstall command — rather than downloading the script to a temp file.
func TestRunUpgradePowerShellCommand(t *testing.T) {
	cmd := runUpgradePowerShellCommand("https://example.com/install.ps1")
	if cmd == nil {
		t.Fatal("expected a command")
	}
	// exec.Command resolves Path via LookPath: on Windows that yields a full
	// path (e.g. C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe)
	// while on other platforms the binary can't be resolved, leaving the raw
	// name. Assert on the basename so the test passes on both.
	if filepath.Base(cmd.Path) != "powershell.exe" {
		t.Errorf("Path = %q, want powershell.exe", cmd.Path)
	}
	args := cmd.Args
	if len(args) < 4 {
		t.Fatalf("args = %v, want -NoProfile -Command <iwr ... | iex>", args)
	}
	if args[1] != "-NoProfile" || args[2] != "-Command" {
		t.Errorf("args = %v, want -NoProfile -Command", args)
	}
	want := "iwr https://example.com/install.ps1 -UseBasicParsing | iex"
	if args[3] != want {
		t.Errorf("command = %q, want %q", args[3], want)
	}
}

// TestRunUpgradeShellCommand runs the Unix upgrade command against stub
// downloaders: it must work with only wget (Alpine has no curl or bash) and
// must fail when the download does.
// TestRunUpgradeShell checks the installer exit status reaches the caller.
func TestRunUpgradeShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix upgrade path")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	dir := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(dir, "sh")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\necho 'exit 3'\n"), 0o755); err != nil { //nolint:gosec // test stub must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	var exit *exec.ExitError
	if err := runUpgradeShell("https://example.com/install.sh"); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("err = %v, want exit status 3", err)
	}
}

func TestRunUpgradeShellCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix upgrade path")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	const serveScript = "#!/bin/sh\necho 'echo installed'\n"
	tests := []struct {
		name    string
		tool    string
		stub    string
		wantErr bool
	}{
		{"curl", "curl", serveScript, false},
		{"wget only", "wget", serveScript, false},
		{"failed download", "curl", "#!/bin/sh\nexit 22\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Symlink(sh, filepath.Join(dir, "sh")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tt.tool), []byte(tt.stub), 0o755); err != nil { //nolint:gosec // test stub must be executable
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)

			out, err := runUpgradeShellCommand("https://example.com/install.sh").Output()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want an error, got output %q", out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(out)); got != "installed" {
				t.Errorf("output = %q, want %q", got, "installed")
			}
		})
	}
}
