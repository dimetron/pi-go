package webserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dimetron/pi-go/internal/voicegemini"
)

// ServerV2 is the main web server.
type ServerV2 struct {
	httpServer *http.Server
	pairingMgr *PairingManager
	sessions   *SessionManager
	ptyPool    *PtyPool
	log        *slog.Logger
	cfg        Config
	listenAddr string // actual address after binding (useful for port 0)

	// voiceGemini is nil until EnableVoice succeeds; nil means the voice
	// endpoints answer 503 and the page hides the control.
	voiceGemini *voicegemini.Creator
	voiceStore  *voiceStore

	mu              sync.Mutex
	activePairCode  string
	activePairToken string
	activeProject   string
}

// NewServerV2 creates a new server with the given configuration.
func NewServerV2(cfg Config) *ServerV2 {
	if cfg.PairingTimeout == 0 {
		cfg.PairingTimeout = 5 * time.Minute
	}
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &ServerV2{
		pairingMgr: NewPairingManager(cfg.PairingTimeout),
		sessions:   NewSessionManager(),
		ptyPool:    NewPtyPool(logger),
		voiceStore: newVoiceStore(),
		log:        logger,
		cfg:        cfg,
	}

	mux := http.NewServeMux()
	s.setupRoutes(mux)

	s.httpServer = &http.Server{
		Addr:        cfg.Addr,
		Handler:     s.loggingMiddleware(s.hostMiddleware(mux)),
		ReadTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	return s
}

// setupRoutes configures all HTTP routes.
func (s *ServerV2) setupRoutes(mux *http.ServeMux) {
	// Pairing endpoints
	mux.HandleFunc("GET /pair", s.handlePair)
	mux.HandleFunc("POST /api/pair", s.handleCreatePair)
	mux.HandleFunc("GET /api/pair", s.handleCreatePair)
	mux.HandleFunc("POST /api/pair/submit", s.handleSubmitPairCode)
	mux.HandleFunc("GET /api/status", s.handleStatus)

	// Terminal endpoints
	mux.HandleFunc("GET /", s.handleIndex)

	// WebSocket endpoint
	mux.HandleFunc("GET /ws/", s.handleWebSocket)

	// Voice endpoints. These answer 503 until EnableVoice succeeds, so the
	// routes exist unconditionally and the page asks /api/voice/config rather
	// than probing for a 404.
	mux.HandleFunc("GET /api/voice/config", s.handleVoiceConfig)
	mux.HandleFunc("POST /api/voice/sessions", s.handleCreateVoiceSession)
	mux.HandleFunc("DELETE /api/voice/sessions/", s.handleDeleteVoiceSession)
	mux.HandleFunc("GET /api/voice/gemini/ws", s.handleGeminiVoiceWS)

	// Static assets are embedded by default and can be overridden with cfg.StaticDir.
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticAssetsFileServer(s.cfg.StaticDir)))
}

// Start starts the HTTP server.
func (s *ServerV2) Start() error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	s.listenAddr = ln.Addr().String()

	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.log.Error("http server error", "err", err)
		}
	}()

	return nil
}

// LockedOut returns a channel closed once pairing has spent its failure budget.
//
// Serve selects on it alongside the interrupt signal: three wrong codes stop
// the server rather than opening a window an attacker can wait out.
func (s *ServerV2) LockedOut() <-chan struct{} {
	return s.pairingMgr.LockedOut()
}

// Shutdown gracefully shuts down the server.
func (s *ServerV2) Shutdown(ctx context.Context) error {
	s.ptyPool.CloseAll()
	s.sessions.Close()
	return s.httpServer.Shutdown(ctx)
}

// handlePair serves the pairing page.
func (s *ServerV2) handlePair(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token != "" {
		status, _ := s.pairingMgr.CheckStatus(token)
		if status == PairStatusApproved {
			http.SetCookie(w, &http.Cookie{
				Name:     "pi_token",
				Value:    token,
				Path:     "/",
				MaxAge:   3600 * 24,
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	}

	serveStaticPage(w, r, s.cfg.StaticDir, "pair.html")
}

// handleCreatePair creates a new pairing code.
func (s *ServerV2) handleCreatePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// The project is the operator's, fixed at startup. A project named in the
	// request body is ignored: the caller is unauthenticated.
	project := s.cfg.Project
	if project == "" {
		project = "."
	}

	pair, minted, err := s.getOrCreateActivePair(project)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create pair: %v", err), http.StatusInternalServerError)
		return
	}
	// A pair minted here replaces one that expired or was used. Its code goes
	// to the operator's terminal and nowhere else.
	if minted && s.cfg.OnPairCode != nil {
		s.cfg.OnPairCode(pair.Code)
	}

	// No code and no token: this endpoint answers unauthenticated callers, and
	// the code is what /api/pair/submit turns into the session cookie. The page
	// only needs to know a pair is waiting for the code the operator can see.
	writeJSON(w, PairResponse{Status: PairStatusPending})
}

// handleStatus checks the status of a pairing token.
func (s *ServerV2) handleStatus(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		http.Error(w, "Missing token parameter", http.StatusBadRequest)
		return
	}

	status, err := s.pairingMgr.CheckStatus(token)
	if err != nil {
		if strings.Contains(err.Error(), "not found") || err.Error() == "token not found" {
			writeJSON(w, StatusResponse{Status: PairStatusUnknown})
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, StatusResponse{Status: status})
}

// handleSubmitPairCode approves the active pair when the submitted code matches.
func (s *ServerV2) handleSubmitPairCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	code, err := parseSubmittedCode(r)
	if err != nil {
		respondPairSubmitError(w, r, fmt.Sprintf("Invalid request: %v", err))
		return
	}
	if code == "" {
		respondPairSubmitError(w, r, "Missing pair code")
		return
	}
	s.log.Info("pair code submitted", "remote", r.RemoteAddr)

	token, err := s.approveActivePairCode(code)
	if err != nil {
		s.log.Warn("pair code rejected", "remote", r.RemoteAddr, "err", err)
		respondPairSubmitError(w, r, "Invalid or expired pair code")
		return
	}
	s.log.Info("pair code approved", "remote", r.RemoteAddr)

	// SameSite=Strict: this cookie authenticates a terminal that runs arbitrary
	// commands, so it must never ride along with a request some other site
	// made.
	http.SetCookie(w, &http.Cookie{
		Name:     "pi_token",
		Value:    token,
		Path:     "/",
		MaxAge:   3600 * 24,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})

	if isJSONRequest(r) {
		writeJSON(w, StatusResponse{Status: PairStatusApproved})
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func parseSubmittedCode(r *http.Request) (string, error) {
	if isJSONRequest(r) {
		var req struct {
			Code string `json:"code"`
		}
		if err := decodeJSON(r, &req); err != nil {
			return "", err
		}
		return strings.TrimSpace(req.Code), nil
	}

	if err := r.ParseForm(); err != nil {
		return "", err
	}
	return strings.TrimSpace(r.FormValue("code")), nil
}

func isJSONRequest(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	accept := strings.ToLower(strings.TrimSpace(r.Header.Get("Accept")))
	return strings.Contains(ct, "application/json") || strings.Contains(accept, "application/json")
}

func respondPairSubmitError(w http.ResponseWriter, r *http.Request, message string) {
	if isJSONRequest(r) {
		http.Error(w, message, http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/pair?error="+url.QueryEscape(message), http.StatusSeeOther)
}

// handleIndex serves the main terminal page. Unauthenticated requests are
// redirected to /pair, matching the legacy Server's behavior.
func (s *ServerV2) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	if !s.pairingToken(r) {
		http.Redirect(w, r, "/pair", http.StatusSeeOther)
		return
	}

	serveStaticPage(w, r, s.cfg.StaticDir, "index.html")
}

// handleWebSocket handles WebSocket connections for terminal.
func (s *ServerV2) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimPrefix(r.URL.Path, "/ws/")
	if sessionID == "" {
		http.Error(w, "Missing session ID", http.StatusBadRequest)
		return
	}

	if !s.pairingToken(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	project := s.cfg.Project
	if project == "" {
		project = "."
	}

	// Upgrade to WebSocket
	upgrader := &websocket.Upgrader{CheckOrigin: s.checkSameOrigin}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	// Get existing PTY or create a new one for this session.
	bridge, err := s.ptyPool.GetOrCreate(sessionID, project, s.cfg.Model, s.cfg.BaseURL, s.cfg.Headers, s.cfg.Insecure)
	if err != nil {
		s.log.Error("pty create failed", "session", sessionID, "err", err)
		msg := WSMessage{Type: "error", Data: err.Error()}
		_ = conn.WriteJSON(msg)
		return
	}

	s.log.Info("ws attached", "session", sessionID, "reconnect", bridge.Alive())
	bridge.AttachWebSocket(conn, sessionID)
	s.log.Info("ws detached", "session", sessionID, "pty_alive", bridge.Alive())
}

// pairingToken returns true when r carries an approved pi_token cookie or
// ?token=… query parameter. It mirrors the legacy Server's auth check so
// unauthenticated requests to / and /ws/ are redirected / rejected.
func (s *ServerV2) pairingToken(r *http.Request) bool {
	token := ""
	if cookie, err := r.Cookie("pi_token"); err == nil {
		token = cookie.Value
	}
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return token != "" && s.pairingMgr.IsApproved(token)
}

// decodeJSON decodes JSON from request body.
func decodeJSON(r *http.Request, v interface{}) error {
	return json.NewDecoder(r.Body).Decode(v)
}

// writeJSON writes JSON response.
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// effectiveHost is the host the browser addressed. Behind a reverse proxy that
// is X-Forwarded-Host, but the header is client-supplied, so it is believed
// only when it names a host the operator listed in AllowedHosts.
func (s *ServerV2) effectiveHost(r *http.Request) string {
	if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); fwd != "" && s.hostListed(fwd) {
		return fwd
	}
	return strings.TrimSpace(r.Host)
}

// hostListed reports whether hostport names an AllowedHosts entry. An entry
// without a port matches any port.
func (s *ServerV2) hostListed(hostport string) bool {
	name := hostOnly(hostport)
	for _, allowed := range s.cfg.AllowedHosts {
		allowed = strings.TrimSpace(allowed)
		if allowed == "" {
			continue
		}
		if strings.EqualFold(allowed, hostport) || strings.EqualFold(allowed, name) {
			return true
		}
	}
	return false
}

// hostOnly strips the port and IPv6 brackets from a Host header value.
func hostOnly(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return strings.Trim(host, "[]")
}

// hostAllowed is the DNS-rebinding guard. A page on evil.example can have its
// name re-resolve to 127.0.0.1 and then talk to this server as a same-origin
// page; the browser still sends "Host: evil.example", which is the one thing
// the attacker cannot change. So a request is served only when its Host is an
// IP literal (an address cannot be rebound), localhost, or a name the operator
// listed. The price is that a LAN name such as mymac.local has to be passed
// with --allowed-host.
func (s *ServerV2) hostAllowed(hostport string) bool {
	name := hostOnly(hostport)
	if name == "" {
		return false
	}
	if strings.EqualFold(name, "localhost") || net.ParseIP(name) != nil {
		return true
	}
	return s.hostListed(hostport)
}

// hostMiddleware rejects requests addressed to a name this server does not
// answer to. See hostAllowed.
func (s *ServerV2) hostMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r.Host) {
			s.log.Warn("request rejected: host not allowed", "host", r.Host, "remote", r.RemoteAddr)
			http.Error(w, "Host not allowed. Restart pi serve with --allowed-host "+hostOnly(r.Host)+" to serve this name.", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// activePair is the server-side view of the pair currently on offer. It is
// deliberately not PairResponse: the token belongs to the operator (printed in
// the startup banner) and to the approved browser (as a cookie), never to an
// unauthenticated HTTP caller.
type activePair struct {
	Code  string
	Token string
}

// checkSameOrigin is the websocket.Upgrader CheckOrigin for every upgrade this
// package performs. It accepts a request whose Origin names the same host the
// request was addressed to, and a request with no Origin at all — curl, the
// mobile app and other non-browser clients legitimately send none, and they
// cannot be coerced by a web page the way a browser can. A browser on any other
// origin is rejected: without this, any page the operator visits could open a
// socket to the local terminal and drive it.
func (s *ServerV2) checkSameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}

	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	// "null" (sandboxed iframe, file://) parses cleanly but has no host, so it
	// can never match and is rejected here.
	return u.Host != "" && strings.EqualFold(u.Host, s.effectiveHost(r))
}

// checkSameOrigin is the same rule for the upgraders that have no ServerV2 to
// ask about a proxy: the Origin must name the host the request itself carries.
func checkSameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return u.Host != "" && strings.EqualFold(u.Host, strings.TrimSpace(r.Host))
}

// getOrCreateActivePair returns the pair on offer, minting one when the last
// expired or was used. minted reports that the code is new.
func (s *ServerV2) getOrCreateActivePair(project string) (pair activePair, minted bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.activePairCode != "" && s.activePairToken != "" {
		status, err := s.pairingMgr.CheckStatus(s.activePairToken)
		if err == nil && status == PairStatusPending {
			return activePair{
				Code:  s.activePairCode,
				Token: s.activePairToken,
			}, false, nil
		}
	}

	code, token, err := s.pairingMgr.CreatePairWithContext(project)
	if err != nil {
		return activePair{}, false, err
	}
	s.activePairCode = code
	s.activePairToken = token
	s.activeProject = project

	// The code is a credential, so it stays out of the log file; the caller
	// hands it to the operator's terminal.
	s.log.Info("pair code issued", "project", project)

	return activePair{
		Code:  code,
		Token: token,
	}, true, nil
}

func (s *ServerV2) approveActivePairCode(code string) (string, error) {
	approvedToken, err := s.pairingMgr.Approve(code)
	if err != nil {
		return "", fmt.Errorf("approving pair code: %w", err)
	}

	// Keep tracked active pair aligned with the most recently approved code.
	s.mu.Lock()
	s.activePairCode = code
	s.activePairToken = approvedToken
	s.mu.Unlock()

	return approvedToken, nil
}

// BootstrapPair creates (or reuses) an active pair for CLI-first flow.
func (s *ServerV2) BootstrapPair(project string) (string, string, error) {
	if strings.TrimSpace(project) == "" {
		project = "."
	}

	pair, _, err := s.getOrCreateActivePair(project)
	if err != nil {
		return "", "", err
	}
	return pair.Code, pair.Token, nil
}

// Addr returns the actual listen address (reflects the bound port when using :0).
func (s *ServerV2) Addr() string {
	if s.listenAddr != "" {
		return s.listenAddr
	}
	return s.cfg.Addr
}

// PairingManager returns the pairing manager.
func (s *ServerV2) PairingManager() *PairingManager {
	return s.pairingMgr
}

// SessionManager returns the session manager.
func (s *ServerV2) SessionManager() *SessionManager {
	return s.sessions
}

// responseCapture wraps http.ResponseWriter to capture the status code.
// It forwards Hijack/Flush so WebSocket upgrades work through the middleware.
type responseCapture struct {
	http.ResponseWriter
	status int
}

func (rc *responseCapture) WriteHeader(code int) {
	rc.status = code
	rc.ResponseWriter.WriteHeader(code)
}

func (rc *responseCapture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := rc.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

func (rc *responseCapture) Flush() {
	if f, ok := rc.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// loggingMiddleware logs every HTTP request and highlights errors.
func (s *ServerV2) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rc := &responseCapture{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rc, r)

		dur := time.Since(start)
		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rc.status),
			slog.Duration("dur", dur),
			slog.String("remote", r.RemoteAddr),
		}

		if rc.status >= 500 {
			s.log.LogAttrs(r.Context(), slog.LevelError, "request", attrs...)
		} else if rc.status >= 400 {
			s.log.LogAttrs(r.Context(), slog.LevelWarn, "request", attrs...)
		} else {
			s.log.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
		}
	})
}
