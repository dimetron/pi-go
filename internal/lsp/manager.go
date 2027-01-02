package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Server wraps a Client with higher-level LSP operations.
type Server struct {
	client   *Client
	language string
	rootURI  string
	opened   map[string]int // uri → version the server has
	mu       sync.Mutex     // guards opened

	// docMu makes reading a document and sending it one step, so that versions
	// reach the server in order. It is apart from mu because a send blocks
	// when the server stops reading, and Close must still get through.
	docMu sync.Mutex
}

// Diagnostics requests diagnostics for a file.
// Note: most servers push diagnostics via notifications; this triggers
// didOpen/didChange to prompt a refresh and returns empty.
// Callers should use the Manager's diagnostic cache instead.
func (s *Server) Diagnostics(ctx context.Context, file string) ([]Diagnostic, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	// Diagnostics are pushed asynchronously by servers via publishDiagnostics.
	// Return empty here; the Manager caches them.
	return nil, nil
}

// Definition sends textDocument/definition and returns locations.
func (s *Server) Definition(ctx context.Context, file string, line, col int) ([]Location, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	uri := fileURI(file)
	params := TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     Position{Line: line, Character: col},
	}
	result, err := s.client.Request(ctx, "textDocument/definition", params)
	if err != nil {
		return nil, err
	}
	return parseLocations(result)
}

// References sends textDocument/references and returns locations.
func (s *Server) References(ctx context.Context, file string, line, col int) ([]Location, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	uri := fileURI(file)
	params := ReferenceParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     Position{Line: line, Character: col},
		Context:      ReferenceContext{IncludeDeclaration: true},
	}
	result, err := s.client.Request(ctx, "textDocument/references", params)
	if err != nil {
		return nil, err
	}
	return parseLocations(result)
}

// Hover sends textDocument/hover and returns the result.
func (s *Server) Hover(ctx context.Context, file string, line, col int) (*HoverResult, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	uri := fileURI(file)
	params := TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     Position{Line: line, Character: col},
	}
	result, err := s.client.Request(ctx, "textDocument/hover", params)
	if err != nil {
		return nil, err
	}
	if string(result) == "null" || len(result) == 0 {
		return nil, nil
	}
	var hover HoverResult
	if err := json.Unmarshal(result, &hover); err != nil {
		return nil, fmt.Errorf("parsing hover result: %w", err)
	}
	return &hover, nil
}

// Symbols sends textDocument/documentSymbol and returns symbols.
func (s *Server) Symbols(ctx context.Context, file string) ([]DocumentSymbol, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	uri := fileURI(file)
	params := DocumentSymbolParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	}
	result, err := s.client.Request(ctx, "textDocument/documentSymbol", params)
	if err != nil {
		return nil, err
	}
	var symbols []DocumentSymbol
	if err := json.Unmarshal(result, &symbols); err != nil {
		return nil, fmt.Errorf("parsing symbols: %w", err)
	}
	return symbols, nil
}

// Format sends textDocument/formatting and returns text edits.
func (s *Server) Format(ctx context.Context, file string) ([]TextEdit, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	uri := fileURI(file)
	params := DocumentFormattingParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Options:      FormattingOptions{TabSize: 4, InsertSpaces: false},
	}
	result, err := s.client.Request(ctx, "textDocument/formatting", params)
	if err != nil {
		return nil, err
	}
	if string(result) == "null" || len(result) == 0 {
		return nil, nil
	}
	var edits []TextEdit
	if err := json.Unmarshal(result, &edits); err != nil {
		return nil, fmt.Errorf("parsing formatting edits: %w", err)
	}
	return edits, nil
}

// WorkspaceSymbols sends workspace/symbol and returns symbols matching a query.
func (s *Server) WorkspaceSymbols(ctx context.Context, query string) ([]WorkspaceSymbol, error) {
	params := WorkspaceSymbolParams{Query: query}
	result, err := s.client.Request(ctx, "workspace/symbol", params)
	if err != nil {
		return nil, err
	}
	if string(result) == "null" || len(result) == 0 {
		return nil, nil
	}
	var symbols []WorkspaceSymbol
	if err := json.Unmarshal(result, &symbols); err != nil {
		return nil, fmt.Errorf("parsing workspace symbols: %w", err)
	}
	return symbols, nil
}

// CodeActions sends textDocument/codeAction and returns available code actions.
func (s *Server) CodeActions(ctx context.Context, file string, startLine, startChar, endLine, endChar int) ([]CodeAction, error) {
	if err := s.ensureOpen(file); err != nil {
		return nil, err
	}
	uri := fileURI(file)
	params := CodeActionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Range: Range{
			Start: Position{Line: startLine, Character: startChar},
			End:   Position{Line: endLine, Character: endChar},
		},
		Context: CodeActionContext{},
	}
	result, err := s.client.Request(ctx, "textDocument/codeAction", params)
	if err != nil {
		return nil, err
	}
	if string(result) == "null" || len(result) == 0 {
		return nil, nil
	}
	var actions []CodeAction
	if err := json.Unmarshal(result, &actions); err != nil {
		return nil, fmt.Errorf("parsing code actions: %w", err)
	}
	return actions, nil
}

// NotifyChange tells the server that file now holds content. A file the server
// has not been told about yet is opened with that content: a server ignores
// didChange for a document that is not open, which would leave it answering
// from the text it read at startup.
func (s *Server) NotifyChange(file string, content string) error {
	s.docMu.Lock()
	defer s.docMu.Unlock()
	return s.sendDocument(fileURI(file), content)
}

// sendDocument sends the next version of a document: didOpen for the first,
// didChange after that. The version counts only once it is sent. The caller
// holds docMu.
func (s *Server) sendDocument(uri, content string) error {
	ver := s.version(uri) + 1
	var err error
	if ver == 1 {
		err = s.client.Notify("textDocument/didOpen", DidOpenTextDocumentParams{
			TextDocument: TextDocumentItem{
				URI:        uri,
				LanguageID: s.language,
				Version:    ver,
				Text:       content,
			},
		})
	} else {
		err = s.client.Notify("textDocument/didChange", DidChangeTextDocumentParams{
			TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: ver},
			ContentChanges: []TextDocumentContentChangeEvent{{Text: content}},
		})
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.opened[uri] = ver
	s.mu.Unlock()
	return nil
}

// version returns the version of a document the server has, 0 if none.
func (s *Server) version(uri string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened[uri]
}

// Close sends didClose for all open files.
func (s *Server) Close() error {
	s.mu.Lock()
	uris := make([]string, 0, len(s.opened))
	for uri := range s.opened {
		uris = append(uris, uri)
	}
	s.mu.Unlock()

	for _, uri := range uris {
		_ = s.client.Notify("textDocument/didClose", DidCloseTextDocumentParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
		})
	}
	return s.client.Close()
}

// ensureOpen sends didOpen for a file if not already opened.
func (s *Server) ensureOpen(file string) error {
	uri := fileURI(file)
	s.docMu.Lock()
	defer s.docMu.Unlock()
	if s.version(uri) > 0 {
		return nil
	}
	content, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading file for didOpen: %w", err)
	}

	return s.sendDocument(uri, string(content))
}

// --- Manager ---

// ManagerConfig holds optional overrides for language server configurations.
type ManagerConfig struct {
	Languages map[string]*LanguageConfig `json:"languages,omitempty"`
	Disabled  []string                   `json:"disabled,omitempty"`

	// AutoInstall installs a missing server the first time a file of its
	// language is used, when the runtime that can install it is on PATH. It is
	// off by default so that embedding the package never downloads anything;
	// uvx then runs ty only from its cache.
	AutoInstall bool `json:"autoInstall,omitempty"`
}

// Manager manages LSP server lifecycle — starting servers on demand,
// caching running servers, and shutting them down.
type Manager struct {
	languages   map[string]*LanguageConfig
	servers     map[string]*Server      // language+root → server
	diagnostics map[string][]Diagnostic // uri → latest diagnostics
	available   map[string]bool         // language → binary found
	recipes     map[string]*recipe      // language → how to install its server
	installs    map[string]error        // language → ErrInstalling or the failure
	verified    map[string]bool         // language → recipe.present has passed
	installer   *installer
	mu          sync.Mutex
}

// NewManager creates a Manager with the given config merged over defaults.
// It checks which language servers are installed and logs warnings for missing ones.
func NewManager(cfg *ManagerConfig) *Manager {
	langs := DefaultLanguages()
	recipes := defaultRecipes()

	// Apply user overrides.
	if cfg != nil {
		maps.Copy(langs, cfg.Languages)
		// A server the user configured is theirs to install.
		for name := range cfg.Languages {
			delete(recipes, name)
		}
		for _, name := range cfg.Disabled {
			delete(langs, name)
			delete(recipes, name)
		}
	}

	// Check which servers are installed.
	root := installRoot()
	install := cfg != nil && autoInstallAllowed(cfg.AutoInstall) && root != ""
	available := make(map[string]bool, len(langs))
	verified := make(map[string]bool)
	for name, lcfg := range langs {
		r := recipes[name]
		// A server that is installed by itself wins over a command that would
		// download it.
		if r != nil && lcfg.Command != r.server {
			if p := resolveCommand(r.server); p != "" {
				langs[name] = r.configFor(lcfg, p)
				available[name], verified[name] = true, true
				continue
			}
		}
		cmd := resolveCommand(lcfg.Command)
		if cmd != "" {
			lcfg.Command = cmd
			if r != nil && !install {
				lcfg.Args = slices.Concat(r.offline, lcfg.Args)
			}
			available[name] = true
			continue
		}
		// Use one that pi installed earlier.
		if r != nil {
			if p := r.installed(root); p != "" {
				langs[name] = r.configFor(lcfg, p)
				available[name] = true
			}
		}
	}

	return &Manager{
		languages:   langs,
		servers:     make(map[string]*Server),
		diagnostics: make(map[string][]Diagnostic),
		available:   available,
		recipes:     recipes,
		installs:    make(map[string]error),
		verified:    verified,
		installer:   newInstaller(root, install),
	}
}

// ServerFor returns a Server for the given file, starting one if needed.
// Returns (nil, nil) if no language server is configured for the file type.
// A missing server is installed in the background when that is enabled and
// possible; until it is there, the error wraps ErrInstalling.
func (m *Manager) ServerFor(filePath string) (*Server, error) {
	m.mu.Lock()
	lang := DetectLanguage(filePath, m.languages)
	m.mu.Unlock()
	if lang == "" {
		return nil, nil
	}

	lcfg, err := m.ensureInstalled(lang)
	if err != nil {
		return nil, err
	}

	// Find project root.
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		absPath = filePath
	}
	root := FindRoot(absPath, lcfg.RootMarkers)

	key := lang + ":" + root

	m.mu.Lock()
	if srv, ok := m.servers[key]; ok {
		m.mu.Unlock()
		return srv, nil
	}
	m.mu.Unlock()

	// Start new server outside lock (starting a process can be slow).
	srv, err := m.startServer(lang, lcfg, root)
	if err != nil {
		return nil, fmt.Errorf("starting %s server: %w", lang, err)
	}

	m.mu.Lock()
	// Double-check in case another goroutine started one concurrently.
	if existing, ok := m.servers[key]; ok {
		m.mu.Unlock()
		_ = srv.Close()
		return existing, nil
	}
	m.servers[key] = srv
	m.mu.Unlock()

	return srv, nil
}

// ensureInstalled returns the configuration to start lang's server with. When
// the server is missing it starts an install, if it can, and returns an error
// either way. It never waits longer than presentWait.
func (m *Manager) ensureInstalled(lang string) (*LanguageConfig, error) {
	m.mu.Lock()
	lcfg, r := m.languages[lang], m.recipes[lang]
	err, available := m.installs[lang], m.available[lang]
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if available && (r == nil || r.present == nil || m.verified[lang]) {
		m.mu.Unlock()
		return lcfg, nil
	}
	if (m.installer != nil && m.installer.ctx.Err() != nil) || (!available && !m.canInstall(r)) {
		m.mu.Unlock()
		return nil, notFoundError(lang, lcfg.Command)
	}
	err = fmt.Errorf("%w: %s, try again in a minute", ErrInstalling, r.label())
	m.installs[lang] = err
	m.installer.wg.Add(1)
	m.mu.Unlock()

	if !available {
		go m.runInstall(lang, r)
		return nil, err
	}

	// The command is there, but it may be only a stand-in for the server.
	checked := make(chan struct{})
	go m.checkPresent(lang, r, lcfg.Command, checked)
	select {
	case <-checked:
	case <-time.After(presentWait):
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.installs[lang]; err != nil {
		return nil, err
	}
	return m.languages[lang], nil
}

func (m *Manager) canInstall(r *recipe) bool {
	return m.installer != nil && m.installer.enabled && r != nil && r.runtimeAvailable()
}

func notFoundError(lang, command string) error {
	return fmt.Errorf("%s not found in PATH (install with: %s)", command, installHint(lang))
}

// checkPresent runs the recipe's check, closes checked once the answer is
// recorded, and installs the server if it is not there.
func (m *Manager) checkPresent(lang string, r *recipe, command string, checked chan<- struct{}) {
	present := r.present(m.installer.ctx, command)
	install := !present && m.canInstall(r)
	m.mu.Lock()
	switch {
	case present:
		m.verified[lang] = true
		delete(m.installs, lang)
	case !install:
		m.installs[lang] = notFoundError(lang, r.server)
	}
	m.mu.Unlock()
	close(checked)
	if install {
		m.runInstall(lang, r)
		return
	}
	m.installer.wg.Done()
}

// runInstall installs lang's server and makes it available.
func (m *Manager) runInstall(lang string, r *recipe) {
	in := m.installer
	defer in.wg.Done()

	if in.ctx.Err() == nil {
		in.notify("installing %s for %s files; this happens once", r.label(), lang)
	}
	command, err := in.install(r)
	if err != nil {
		m.mu.Lock()
		m.installs[lang] = fmt.Errorf("%w: %s (install with: %s)", ErrInstallFailed, r.label(), installHint(lang))
		m.mu.Unlock()
		if in.ctx.Err() == nil {
			in.notify("could not install %s: %v. To install it yourself: %s. To stop automatic installs, set \"lsp\": {\"autoInstall\": false} in ~/.pi-go/config.json",
				r.label(), err, installHint(lang))
		}
		return
	}

	m.mu.Lock()
	if r.provides != "" {
		c := *m.languages[lang]
		c.Command = command
		m.languages[lang] = &c
	} else {
		m.languages[lang] = r.configFor(m.languages[lang], command)
	}
	m.available[lang] = true
	m.verified[lang] = true
	delete(m.installs, lang)
	m.mu.Unlock()
	in.notify("%s is installed", r.label())
}

// CachedDiagnostics returns the latest diagnostics for a file URI.
func (m *Manager) CachedDiagnostics(fileURI string) []Diagnostic {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.diagnostics[fileURI]
}

// Languages returns the configured language map (for inspection/testing).
func (m *Manager) Languages() map[string]*LanguageConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.languages)
}

// Available returns whether a language server binary was found.
func (m *Manager) Available(lang string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.available[lang]
}

// AvailableLanguages returns the languages whose server binary was found, sorted.
func (m *Manager) AvailableLanguages() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	langs := make([]string, 0, len(m.available))
	for name, ok := range m.available {
		if ok {
			langs = append(langs, name)
		}
	}
	slices.Sort(langs)
	return langs
}

// AnyAvailable reports whether at least one language server is installed.
func (m *Manager) AnyAvailable() bool {
	return len(m.AvailableLanguages()) > 0
}

// AnyUsable reports whether at least one language server is installed or can be
// installed on first use. Callers use it to decide whether registering the LSP
// tools is worth the context they cost: seven tool declarations are ~1.4k
// tokens on every request, and with no server every call they enable fails.
func (m *Manager) AnyUsable() bool {
	if m.AnyAvailable() {
		return true
	}
	for _, r := range m.recipes {
		if m.canInstall(r) {
			return true
		}
	}
	return false
}

// Shutdown gracefully shuts down all running servers.
func (m *Manager) Shutdown() {
	if m.installer != nil {
		// Under the lock, so that no install starts once the wait has begun.
		m.mu.Lock()
		m.installer.cancel()
		m.mu.Unlock()
		m.installer.wait()
	}

	m.mu.Lock()
	servers := make(map[string]*Server, len(m.servers))
	maps.Copy(servers, m.servers)
	m.servers = make(map[string]*Server)
	m.mu.Unlock()

	for _, srv := range servers {
		_ = srv.Close()
	}
}

// startServer launches an LSP server process and completes the initialize handshake.
func (m *Manager) startServer(_ string, lcfg *LanguageConfig, root string) (*Server, error) {
	client, err := newClient(m.cacheDiagnostics, lcfg.Command, lcfg.Args...)
	if err != nil {
		return nil, err
	}

	// Resolved like the file URIs are: a root that still contains a symlink
	// makes the server treat every file as outside its workspace.
	rootURI := fileURI(root)

	// Send initialize request.
	initParams := InitializeParams{
		ProcessID:        os.Getpid(),
		RootURI:          rootURI,
		WorkspaceFolders: []WorkspaceFolder{{URI: rootURI, Name: filepath.Base(root)}},
		Capabilities: ClientCapabilities{
			TextDocument: &TextDocumentClientCapabilities{
				Synchronization: &TextDocumentSyncClientCapabilities{DidSave: true},
				PublishDiagnostics: &PublishDiagnosticsClientCapabilities{
					RelatedInformation: true,
				},
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), DefaultRequestTimeout)
	defer cancel()

	result, err := client.Request(ctx, "initialize", initParams)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}

	// Parse server capabilities (for potential future use).
	var initResult InitializeResult
	_ = json.Unmarshal(result, &initResult)

	// Send initialized notification.
	if err := client.Notify("initialized", struct{}{}); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("initialized notification: %w", err)
	}

	srv := &Server{
		client:   client,
		language: lcfg.LanguageID,
		rootURI:  rootURI,
		opened:   make(map[string]int),
	}

	return srv, nil
}

// cacheDiagnostics records the diagnostics a server pushes.
func (m *Manager) cacheDiagnostics(method string, params json.RawMessage) {
	if method != "textDocument/publishDiagnostics" {
		return
	}
	var dp PublishDiagnosticsParams
	if err := json.Unmarshal(params, &dp); err != nil {
		return
	}
	m.mu.Lock()
	m.diagnostics[dp.URI] = dp.Diagnostics
	m.mu.Unlock()
}

// --- Helpers ---

// fileURI converts a file path to a file:// URI.
//
// The path is symlink-resolved before conversion. Servers (jdtls in
// particular) canonicalize the URIs they publish back, so a cache key built
// from an unresolved path never matches the notification. On macOS this bites
// on every temp path, where /var is a symlink to /private/var: the URI would
// be cached under "file:///private/var/..." while callers looked it up as
// "file:///var/...". EvalSymlinks is best-effort — a path that cannot be
// resolved falls back to its absolute form.
func fileURI(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return pathToURI(abs)
}

// pathToURI converts an absolute path to a file:// URI.
//
// The path component comes from URIPath, which on Windows puts the leading
// slash in front of the drive letter that url.URL needs to emit "file:///C:/x"
// rather than reading "C:" as the authority.
func pathToURI(path string) string {
	u := &url.URL{Scheme: "file", Path: URIPath(path)}
	return u.String()
}

// resolveCommand tries exec.LookPath first, then checks well-known locations
// like GOPATH/bin, GOROOT/bin, CARGO_HOME/bin, and ~/.local/bin.
func resolveCommand(cmd string) string {
	if p, err := exec.LookPath(cmd); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, "go", "bin", cmd),
		filepath.Join(home, ".cargo", "bin", cmd),
		filepath.Join(home, ".local", "bin", cmd),
	}
	if gopath := os.Getenv("GOPATH"); gopath != "" {
		candidates = append([]string{filepath.Join(gopath, "bin", cmd)}, candidates...)
	}
	if goroot := os.Getenv("GOROOT"); goroot != "" {
		candidates = append([]string{filepath.Join(goroot, "bin", cmd)}, candidates...)
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// installHint returns an install command suggestion for a language server.
func installHint(lang string) string {
	hints := map[string]string{
		"go":         "go install golang.org/x/tools/gopls@latest",
		"typescript": "npm install -g typescript-language-server typescript@5",
		"python":     "install uv (https://docs.astral.sh/uv/); pi then runs ty through uvx",
		"rust":       "rustup component add rust-analyzer",
		"java":       "brew install jdtls",
	}
	if h, ok := hints[lang]; ok {
		return h
	}
	return "see language server documentation"
}

// parseLocations parses a JSON result that may be a single Location,
// an array of Location, or null.
func parseLocations(result json.RawMessage) ([]Location, error) {
	if string(result) == "null" || len(result) == 0 {
		return nil, nil
	}

	// Try as array first.
	var locs []Location
	if err := json.Unmarshal(result, &locs); err == nil {
		return locs, nil
	}

	// Try as single location.
	var loc Location
	if err := json.Unmarshal(result, &loc); err != nil {
		return nil, fmt.Errorf("parsing locations: %w", err)
	}
	return []Location{loc}, nil
}
