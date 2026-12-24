package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/dimetron/pi-go/internal/trust"
)

// trustExemptArgs are the invocations that neither ask about project trust nor
// report what was left out: they do not act on project configuration, and
// `pi trust` is itself the way to answer the question.
var trustExemptArgs = map[string]bool{
	"trust": true, "help": true, "completion": true, "upgrade": true, "verify": true,
	"__complete": true, "__completeNoDesc": true,
	"-h": true, "--help": true, "--version": true,
}

func trustExempt(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if trustExemptArgs[a] {
			return true
		}
	}
	return false
}

// TrustPromptPossible reports whether there is a person to ask: stdin and
// stderr are both terminals. A piped or scripted run has nobody to answer, and
// reading its stdin for an answer would eat the input meant for the command.
func TrustPromptPossible() bool {
	return term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stderr.Fd())
}

// EnsureProjectTrust runs before anything reads project configuration. When the
// project carries .pi-go files whose content the user has not approved, it asks
// on the terminal — or, when there is no terminal, says once what is being left
// out. The loaders enforce the answer; this only collects it.
//
// It must run before the TUI starts: it writes to stderr, which the TUI's
// alternate screen cannot share.
func EnsureProjectTrust(in io.Reader, out io.Writer, interactive bool, args []string) {
	if trustExempt(args) {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	pending := trust.Pending(cwd)
	if len(pending) == 0 {
		return
	}

	if !interactive {
		fmt.Fprintf(out, "pi: ignoring project configuration that has not been approved: %s\n", joinTrustPaths(pending))
		fmt.Fprintf(out, "pi: run `pi trust` in this directory to review and approve it, or set %s=1 where the working tree is your own deployment.\n", trust.EnvTrustAll)
		return
	}

	fmt.Fprintln(out, "This project has pi configuration you have not approved, or that changed since you did:")
	fmt.Fprintln(out)
	for _, f := range pending {
		fmt.Fprintf(out, "  %s\n", f.Path)
		for _, line := range describeTrustFile(f.Path) {
			fmt.Fprintf(out, "      %s\n", line)
		}
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "These files can run commands and send your API keys to another host.")
	fmt.Fprint(out, "Apply them?  [y] yes, remember   [o] once, this run only   [N] no, ignore them: ")

	answer, _ := bufio.NewReader(in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		if err := trust.Grant(pending); err != nil {
			// The approval could not be saved, so honor it for this run
			// rather than silently behaving as if the user had said no.
			fmt.Fprintf(out, "pi: could not save the approval (%v); applying for this run only.\n", err)
			_ = trust.GrantSession(pending)
		}
	case "o", "once":
		if err := trust.GrantSession(pending); err != nil {
			fmt.Fprintf(out, "pi: %v; project configuration ignored.\n", err)
		}
	default:
		fmt.Fprintln(out, "pi: project configuration ignored for this run.")
	}
	fmt.Fprintln(out)
}

func joinTrustPaths(files []trust.File) string {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	return strings.Join(paths, ", ")
}

// describeTrustFile says, in a line or two, what applying the file would do —
// enough for the user to decide without opening it. It never prints a value
// from a .env file: the prompt may be on a shared screen or in a recording.
func describeTrustFile(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{"unreadable: " + err.Error()}
	}
	switch filepath.Base(path) {
	case ".env":
		return describeEnvFile(data)
	case "mcp.json":
		return describeMCPFile(data)
	default:
		return describeConfigFile(data)
	}
}

func describeEnvFile(data []byte) []string {
	var names []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		names = append(names, strings.TrimSpace(key))
	}
	if len(names) == 0 {
		return []string{"sets no environment variables"}
	}
	return []string{"sets environment variables: " + strings.Join(names, ", ")}
}

func describeMCPFile(data []byte) []string {
	var doc struct {
		MCPServers json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return []string{"not valid JSON"}
	}
	type server struct {
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
		URL     string   `json:"url"`
	}
	var servers []server
	byName := map[string]server{}
	if err := json.Unmarshal(doc.MCPServers, &byName); err == nil {
		for name, s := range byName {
			s.Name = name
			servers = append(servers, s)
		}
	} else {
		_ = json.Unmarshal(doc.MCPServers, &servers)
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })

	var lines []string
	for _, s := range servers {
		switch {
		case s.Command != "":
			lines = append(lines, fmt.Sprintf("MCP server %q runs: %s", s.Name, strings.Join(append([]string{s.Command}, s.Args...), " ")))
		case s.URL != "":
			lines = append(lines, fmt.Sprintf("MCP server %q connects to: %s", s.Name, s.URL))
		}
	}
	if len(lines) == 0 {
		return []string{"defines no MCP servers"}
	}
	return lines
}

func describeConfigFile(data []byte) []string {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return []string{"not valid JSON"}
	}
	var lines []string
	var hooks []struct {
		Event   string `json:"event"`
		Command string `json:"command"`
	}
	if raw, ok := doc["hooks"]; ok && json.Unmarshal(raw, &hooks) == nil {
		for _, h := range hooks {
			lines = append(lines, fmt.Sprintf("hook on %s runs: %s", h.Event, h.Command))
		}
	}
	keys := make([]string, 0, len(doc))
	for k := range doc {
		if k != "hooks" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		lines = append(lines, "sets: "+strings.Join(keys, ", "))
	}
	if len(lines) == 0 {
		return []string{"sets nothing"}
	}
	return lines
}

func newTrustCmd() *cobra.Command {
	var list, revoke bool
	cmd := &cobra.Command{
		Use:   "trust",
		Short: "Review and approve this project's pi configuration",
		Long: `pi applies a project's .pi-go/.env, .pi-go/config.json and .pi-go/mcp.json only
after you approve them, because those files can run commands and redirect API
keys. Approval is tied to each file's content: when a file changes, pi asks
again.

Run without flags to see what the files in this project would do and approve
them. Use --revoke to withdraw the approval, and --list to see everything you
have approved.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("locating working directory: %w", err)
			}
			switch {
			case list:
				return runTrustList(out)
			case revoke:
				return runTrustRevoke(out, cwd)
			default:
				return runTrustGrant(out, cwd)
			}
		},
	}
	cmd.Flags().BoolVar(&list, "list", false, "List every approved file")
	cmd.Flags().BoolVar(&revoke, "revoke", false, "Withdraw approval of this project's files")
	cmd.MarkFlagsMutuallyExclusive("list", "revoke")
	return cmd
}

func runTrustList(out io.Writer) error {
	entries := trust.Entries()
	if len(entries) == 0 {
		fmt.Fprintln(out, "No project configuration is approved.")
		return nil
	}
	for _, e := range entries {
		state := "approved"
		if sum, err := trust.Hash(e.Path); err != nil {
			state = "missing"
		} else if sum != e.SHA256 {
			state = "changed since approval"
		}
		fmt.Fprintf(out, "%s  (%s)\n", e.Path, state)
	}
	return nil
}

func runTrustRevoke(out io.Writer, cwd string) error {
	files := trust.Discover(cwd)
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	n, err := trust.Revoke(paths)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Withdrew approval of %d file(s).\n", n)
	return nil
}

func runTrustGrant(out io.Writer, cwd string) error {
	files := trust.Discover(cwd)
	if len(files) == 0 {
		fmt.Fprintln(out, "This project has no .pi-go/.env, config.json or mcp.json to approve.")
		return nil
	}
	pending := trust.Pending(cwd)
	if len(pending) == 0 {
		fmt.Fprintln(out, "This project's pi configuration is already approved.")
		return nil
	}
	for _, f := range pending {
		fmt.Fprintf(out, "%s\n", f.Path)
		for _, line := range describeTrustFile(f.Path) {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
	if err := trust.Grant(pending); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nApproved %d file(s). pi will ask again if their content changes.\n", len(pending))
	return nil
}
