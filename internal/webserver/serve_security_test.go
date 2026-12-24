package webserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The default bind decides who can reach an endpoint that hands out a shell.
// Anything but loopback here means every host on the network can talk to it
// before a single line of auth code runs.
func TestDefaultAddrIsLoopback(t *testing.T) {
	host, _, err := net.SplitHostPort(DefaultAddr)
	if err != nil {
		t.Fatalf("DefaultAddr %q is not host:port: %v", DefaultAddr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		t.Errorf("DefaultAddr = %q, want a loopback bind", DefaultAddr)
	}
}

// --- the pair response must not carry the token ---

// /api/pair has no authentication, so whatever it returns is public. The token
// approves a pairing and then authenticates /ws/, which spawns the agent on a
// PTY: returning it here is handing out the session.
func TestHandleCreatePair_NoTokenInResponse(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			s := newTestServerV2(t)
			defer s.Shutdown(t.Context())

			var body *strings.Reader
			if method == http.MethodPost {
				body = strings.NewReader(`{"project":"/tmp/leak"}`)
			} else {
				body = strings.NewReader("")
			}
			r := httptest.NewRequest(method, "/api/pair", body)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.handleCreatePair(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", w.Code)
			}

			raw := w.Body.String()
			var fields map[string]any
			if err := json.Unmarshal([]byte(raw), &fields); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if _, ok := fields["token"]; ok {
				t.Errorf("response carries a token field: %s", raw)
			}

			// The server still holds a token for this pair — it just did not
			// travel. Prove it, so the test cannot pass on a broken pair.
			s.mu.Lock()
			token := s.activePairToken
			s.mu.Unlock()
			if token == "" {
				t.Fatal("no active token on the server; the pair never formed")
			}
			if strings.Contains(raw, token) {
				t.Errorf("token %q appears in the response body", token)
			}
			if _, ok := fields["code"]; ok {
				t.Errorf("response carries a code field: %s", raw)
			}
			if code := heldPairCode(t, s); strings.Contains(raw, code) {
				t.Errorf("pair code %q appears in the response body", code)
			}
		})
	}
}

// --- Origin validation ---

func TestCheckSameOrigin(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		fwdFor string
		origin string
		want   bool
	}{
		{name: "same origin", host: "127.0.0.1:8765", origin: "http://127.0.0.1:8765", want: true},
		{name: "same host different scheme", host: "127.0.0.1:8765", origin: "https://127.0.0.1:8765", want: true},
		{name: "absent origin", host: "127.0.0.1:8765", want: true},
		{name: "cross origin", host: "127.0.0.1:8765", origin: "http://evil.example.com", want: false},
		{name: "same name different port", host: "127.0.0.1:8765", origin: "http://127.0.0.1:9999", want: false},
		{name: "null origin", host: "127.0.0.1:8765", origin: "null", want: false},
		{name: "unparseable origin", host: "127.0.0.1:8765", origin: "://nope", want: false},
		{name: "listed forwarded host matches", host: "internal:8765", fwdFor: "pi.example.com", origin: "https://pi.example.com", want: true},
		{name: "listed forwarded host mismatch", host: "internal:8765", fwdFor: "pi.example.com", origin: "https://evil.example.com", want: false},
		// An unlisted X-Forwarded-Host is client-supplied and must not decide
		// which origin is "same": the request's own Host does.
		{name: "unlisted forwarded host is not trusted", host: "127.0.0.1:8765", fwdFor: "evil.example", origin: "http://evil.example", want: false},
		{name: "unlisted forwarded host, origin is real host", host: "127.0.0.1:8765", fwdFor: "evil.example", origin: "http://127.0.0.1:8765", want: true},
	}

	s := NewServerV2(Config{Addr: "127.0.0.1:0", PairingTimeout: time.Minute, AllowedHosts: []string{"pi.example.com"}})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/ws/session", nil)
			r.Host = tt.host
			if tt.fwdFor != "" {
				r.Header.Set("X-Forwarded-Host", tt.fwdFor)
			}
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			if got := s.checkSameOrigin(r); got != tt.want {
				t.Errorf("checkSameOrigin() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The package-level check serves the legacy upgraders, which have no ServerV2
// to ask about a proxy: it must never believe X-Forwarded-Host.
func TestCheckSameOrigin_LegacyIgnoresForwardedHost(t *testing.T) {
	r := httptest.NewRequest("GET", "/ws/session", nil)
	r.Host = "127.0.0.1:8765"
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("Origin", "http://evil.example")
	if checkSameOrigin(r) {
		t.Error("legacy checkSameOrigin trusted X-Forwarded-Host")
	}
	r.Header.Set("Origin", "http://127.0.0.1:8765")
	if !checkSameOrigin(r) {
		t.Error("legacy checkSameOrigin rejected a same-origin request")
	}
	r.Header.Del("Origin")
	if !checkSameOrigin(r) {
		t.Error("legacy checkSameOrigin rejected an absent Origin")
	}
}

// End to end over a real listener: an approved token is not enough if the
// upgrade is offered by a page on another origin.
func TestHandleWebSocket_RejectsCrossOriginUpgrade(t *testing.T) {
	s := newTestServerV2(t)
	defer s.Shutdown(t.Context())

	code, token, err := s.BootstrapPair(t.TempDir())
	if err != nil {
		t.Fatalf("BootstrapPair: %v", err)
	}
	if _, err := s.pairingMgr.Approve(code); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
	defer ts.Close()
	get := func(origin string) int {
		req, err := http.NewRequestWithContext(t.Context(), "GET",
			ts.URL+"/ws/sec-test?token="+url.QueryEscape(token), nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		// A real upgrade handshake, so the request reaches CheckOrigin.
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatalf("round trip: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// Only the rejection is exercised over a live handshake, and deliberately.
	//
	// A cross-origin upgrade is refused inside CheckOrigin, before the handler
	// reaches anything else. An accepted one is not so cheap: the handler goes
	// on to ptyPool.GetOrCreate, which runs exec.Command(os.Executable()) — and
	// in a test os.Executable() is the test binary. Completing the handshake
	// here spawned the suite as a child process on a PTY, which is how this
	// test failed on the Linux runner while passing locally.
	//
	// The accepting side is covered by TestCheckSameOrigin, which calls
	// checkSameOrigin directly across nine cases including same-origin, absent
	// Origin and X-Forwarded-Host. That is the same decision this handler
	// makes, tested without launching anything.
	if got := get("http://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("cross-origin upgrade status = %d, want 403", got)
	}
}

// --- cookie policy ---

func TestPairCookiesAreSameSiteStrict(t *testing.T) {
	assertStrict := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		for _, c := range w.Result().Cookies() {
			if c.Name != "pi_token" {
				continue
			}
			if c.SameSite != http.SameSiteStrictMode {
				t.Errorf("pi_token SameSite = %v, want Strict", c.SameSite)
			}
			if !c.HttpOnly {
				t.Error("pi_token should stay HttpOnly")
			}
			return
		}
		t.Fatal("no pi_token cookie was set")
	}

	t.Run("submit", func(t *testing.T) {
		s := newTestServerV2(t)
		defer s.Shutdown(t.Context())
		code, _, err := s.BootstrapPair("/tmp/cookie")
		if err != nil {
			t.Fatalf("BootstrapPair: %v", err)
		}
		r := httptest.NewRequest("POST", "/api/pair/submit", strings.NewReader(`{"code":"`+code+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.handleSubmitPairCode(w, r)
		assertStrict(t, w)
	})

	t.Run("pair redirect", func(t *testing.T) {
		s := newTestServerV2(t)
		defer s.Shutdown(t.Context())
		code, token, err := s.BootstrapPair("/tmp/cookie")
		if err != nil {
			t.Fatalf("BootstrapPair: %v", err)
		}
		if _, err := s.pairingMgr.Approve(code); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		r := httptest.NewRequest("GET", "/pair?token="+url.QueryEscape(token), nil)
		w := httptest.NewRecorder()
		s.handlePair(w, r)
		assertStrict(t, w)
	})
}

// --- pairing code attempt limiting ---

// A 6-digit code is only worth something if guesses are expensive. After the
// budget is spent every pending pair is gone and further attempts are refused,
// including the one that would have worked.
func TestApprove_LocksOutAfterRepeatedBadCodes(t *testing.T) {
	pm := NewPairingManager(5 * time.Minute)
	code, _, err := pm.CreatePair("/tmp/lockout")
	if err != nil {
		t.Fatalf("CreatePair: %v", err)
	}

	for i := 1; i < pm.maxFailures; i++ {
		if _, err := pm.Approve("000000"); err == nil {
			t.Fatalf("attempt %d: wrong code was approved", i)
		} else if errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("attempt %d: locked out early", i)
		}
	}

	// The attempt that spends the budget reports the lockout, not a plain
	// rejection.
	if _, err := pm.Approve("000000"); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("final attempt error = %v, want ErrTooManyAttempts", err)
	}

	// The code being ground against is destroyed, not merely throttled.
	if _, err := pm.Approve(code); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("approve during lockout = %v, want ErrTooManyAttempts", err)
	}
}

// Spending the budget is terminal, not a pause. A timed window would only slow
// a guessing run down, and an attacker could trigger it deliberately to deny
// the operator their own pairing; stopping the server means the only way back
// is a restart by whoever controls the machine.
func TestApprove_LockoutIsTerminal(t *testing.T) {
	pm := NewPairingManager(5 * time.Minute)

	for i := 0; i < pm.maxFailures; i++ {
		if _, err := pm.Approve("000000"); err == nil {
			t.Fatalf("attempt %d: wrong code was approved", i)
		}
	}

	// A brand new pair, created after the budget is spent, is still refused —
	// there is no window to wait out and no way to mint your way back in.
	code, _, err := pm.CreatePair("/tmp/after-lockout")
	if err != nil {
		t.Fatalf("CreatePair: %v", err)
	}
	if _, err := pm.Approve(code); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("approve after lockout = %v, want ErrTooManyAttempts", err)
	}
}

// TestLockedOutChannelCloses proves the signal the server shuts down on. Without
// it three failures would refuse pairing while leaving the process running.
func TestLockedOutChannelCloses(t *testing.T) {
	pm := NewPairingManager(5 * time.Minute)

	select {
	case <-pm.LockedOut():
		t.Fatal("lockout signaled before any failure")
	default:
	}

	for i := 0; i < pm.maxFailures; i++ {
		_, _ = pm.Approve("000000")
	}

	select {
	case <-pm.LockedOut():
	case <-time.After(time.Second):
		t.Fatal("lockout channel never closed after the budget was spent")
	}
}

func TestApprove_SuccessResetsFailureBudget(t *testing.T) {
	pm := NewPairingManager(5 * time.Minute)

	for i := 0; i < pm.maxFailures-1; i++ {
		if _, err := pm.Approve("000000"); err == nil {
			t.Fatalf("attempt %d: wrong code was approved", i)
		}
	}

	code, _, err := pm.CreatePair("/tmp/reset")
	if err != nil {
		t.Fatalf("CreatePair: %v", err)
	}
	if _, err := pm.Approve(code); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	// One more wrong code must be an ordinary rejection, not a lockout.
	if _, err := pm.Approve("000000"); errors.Is(err, ErrTooManyAttempts) {
		t.Error("failure budget survived a successful approval")
	}
}

// Minting a fresh pair must not hand the attacker a fresh budget: that is the
// obvious way to defeat attempt limiting.
func TestApprove_NewPairDoesNotResetFailureBudget(t *testing.T) {
	pm := NewPairingManager(5 * time.Minute)

	for i := 0; i < pm.maxFailures-1; i++ {
		if _, err := pm.Approve("000000"); err == nil {
			t.Fatalf("attempt %d: wrong code was approved", i)
		}
	}
	if _, _, err := pm.CreatePair("/tmp/no-reset"); err != nil {
		t.Fatalf("CreatePair: %v", err)
	}
	if _, err := pm.Approve("000000"); !errors.Is(err, ErrTooManyAttempts) {
		t.Errorf("err = %v, want ErrTooManyAttempts — CreatePair reset the budget", err)
	}
}

// The HTTP layer surfaces the lockout as a rejection rather than a 500 or a
// stack trace.
func TestHandleSubmitPairCode_LockoutRejects(t *testing.T) {
	s := newTestServerV2(t)
	defer s.Shutdown(t.Context())
	code, _, err := s.BootstrapPair("/tmp/http-lockout")
	if err != nil {
		t.Fatalf("BootstrapPair: %v", err)
	}

	submit := func(c string) int {
		r := httptest.NewRequest("POST", "/api/pair/submit", strings.NewReader(`{"code":"`+c+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.handleSubmitPairCode(w, r)
		return w.Code
	}

	for i := 0; i < s.pairingMgr.maxFailures; i++ {
		if got := submit("000000"); got != http.StatusBadRequest {
			t.Fatalf("attempt %d status = %d, want 400", i, got)
		}
	}
	if got := submit(code); got != http.StatusBadRequest {
		t.Errorf("status after lockout = %d, want 400", got)
	}
}

// --- the pair code must not be obtainable over HTTP ---

// syncBuffer is a log sink the server's goroutines and the test can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// heldPairCode and heldPairToken read the pair on offer the way the operator
// does, from the server itself: neither crosses HTTP. (The e2e-tagged
// activeCode/activeToken do the same; these exist so untagged tests have them.)
func heldPairCode(t *testing.T, srv *ServerV2) string {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.activePairCode == "" {
		t.Fatal("server holds no active pair code")
	}
	return srv.activePairCode
}

func heldPairToken(t *testing.T, srv *ServerV2) string {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.activePairToken == "" {
		t.Fatal("server holds no active pair token")
	}
	return srv.activePairToken
}

// newLoggedServerV2 is a ServerV2 whose log output, at every level, lands in
// the returned buffer.
func newLoggedServerV2(t *testing.T, cfg Config) (*ServerV2, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	if cfg.PairingTimeout == 0 {
		cfg.PairingTimeout = time.Minute
	}
	return NewServerV2(cfg), logs
}

// The bug this pins: GET/POST /api/pair returned the six-digit code, and
// /api/pair/submit turns that code into the pi_token cookie, so anyone who could
// reach the port had a terminal without ever seeing the operator's screen. The
// client below does what such an attacker can do — HTTP only, no access to the
// server's memory, terminal or log — and must come away without a session.
func TestPairing_HTTPOnlyClientCannotObtainSession(t *testing.T) {
	srv, _ := newLoggedServerV2(t, Config{StaticDir: t.TempDir()})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Shutdown(t.Context())
	baseURL := "http://" + srv.Addr()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	var firstBody string
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"project":"/tmp/attacker"}`)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, baseURL+"/api/pair", body)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s /api/pair: %v", method, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s /api/pair status = %d, want 200", method, resp.StatusCode)
		}

		// The server does hold a pair: the check below must not pass because
		// nothing was minted.
		code, token := heldPairCode(t, srv), heldPairToken(t, srv)
		if strings.Contains(string(raw), code) {
			t.Errorf("%s /api/pair body contains the active pair code: %s", method, raw)
		}
		if strings.Contains(string(raw), token) {
			t.Errorf("%s /api/pair body contains the active token: %s", method, raw)
		}
		if method == http.MethodGet {
			firstBody = string(raw)
		}
	}

	// Whatever the first response offered, the client tries as the code: every
	// string value in it, and the raw body.
	guesses := []string{firstBody}
	var fields map[string]any
	if err := json.Unmarshal([]byte(firstBody), &fields); err != nil {
		t.Fatalf("decode /api/pair body: %v", err)
	}
	for _, v := range fields {
		if str, ok := v.(string); ok {
			guesses = append(guesses, str)
		}
	}
	for _, guess := range guesses {
		payload, _ := json.Marshal(map[string]string{"code": guess})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/pair/submit", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST /api/pair/submit: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("submitting %q was accepted", guess)
		}
		for _, c := range resp.Cookies() {
			if c.Name == "pi_token" {
				t.Errorf("submitting %q set a pi_token cookie", guess)
			}
		}
	}

	u, _ := url.Parse(baseURL)
	for _, c := range jar.Cookies(u) {
		if c.Name == "pi_token" {
			t.Fatalf("an HTTP-only client ended up with a pi_token cookie")
		}
	}
}

// The project is the operator's, fixed at startup. /api/pair is unauthenticated,
// so a project in its body must not choose which directory the agent opens in.
func TestHandleCreatePair_IgnoresProjectInBody(t *testing.T) {
	for _, tt := range []struct {
		name, cfgProject, want string
	}{
		{"configured project", "/operator/project", "/operator/project"},
		{"no configured project", "", "."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newLoggedServerV2(t, Config{Project: tt.cfgProject})
			defer s.Shutdown(t.Context())

			r := httptest.NewRequest(http.MethodPost, "/api/pair", strings.NewReader(`{"project":"/tmp/attacker"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.handleCreatePair(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", w.Code)
			}

			s.mu.Lock()
			got := s.activeProject
			s.mu.Unlock()
			if got != tt.want {
				t.Errorf("activeProject = %q, want %q", got, tt.want)
			}
		})
	}
}

// A replacement code reaches the operator through OnPairCode and nowhere else:
// not the HTTP response, not the log file. It fires once per minted pair, so a
// page reload that reuses the pending pair does not reprint (or re-announce) it.
func TestOnPairCode_CalledOnMintAndCodesStayOutOfLogs(t *testing.T) {
	var (
		mu     sync.Mutex
		coded  []string
		onCode = func(code string) {
			mu.Lock()
			defer mu.Unlock()
			coded = append(coded, code)
		}
		got = func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), coded...)
		}
	)
	s, logs := newLoggedServerV2(t, Config{OnPairCode: onCode})
	defer s.Shutdown(t.Context())

	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleCreatePair(w, httptest.NewRequest(http.MethodGet, "/api/pair", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		return w
	}
	submit := func(code string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/pair/submit", strings.NewReader(`{"code":"`+code+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.handleSubmitPairCode(w, r)
		return w.Code
	}

	// The bootstrap pair is the startup banner's job, not the callback's.
	bootstrap, _, err := s.BootstrapPair(".")
	if err != nil {
		t.Fatalf("BootstrapPair: %v", err)
	}
	if n := len(got()); n != 0 {
		t.Fatalf("OnPairCode called %d times for the bootstrap pair, want 0", n)
	}

	// A pending pair is reused, not re-minted.
	get()
	get()
	if n := len(got()); n != 0 {
		t.Fatalf("OnPairCode called %d times while the pair was pending, want 0", n)
	}

	// Once that pair is approved, the next request mints a replacement.
	if submit(bootstrap) != http.StatusOK {
		t.Fatal("submitting the bootstrap code failed")
	}
	w := get()
	fresh := heldPairCode(t, s)
	if fresh == bootstrap {
		t.Fatal("no replacement pair was minted")
	}
	if calls := got(); len(calls) != 1 || calls[0] != fresh {
		t.Fatalf("OnPairCode calls = %v, want exactly [%s]", calls, fresh)
	}
	if strings.Contains(w.Body.String(), fresh) {
		t.Errorf("response carries the replacement code: %s", w.Body)
	}

	// Reusing the replacement does not announce it again.
	get()
	if n := len(got()); n != 1 {
		t.Fatalf("OnPairCode called %d times after reuse, want 1", n)
	}

	// Drive a wrong and a right submission through the handler, then read the
	// log: no code, wrong or right, may be in it.
	wrong := "000000"
	if wrong == fresh {
		wrong = "000001"
	}
	if submit(wrong) == http.StatusOK {
		t.Fatal("wrong code was approved")
	}
	if submit(fresh) != http.StatusOK {
		t.Fatal("the replacement code was not accepted")
	}
	for name, secret := range map[string]string{"bootstrap code": bootstrap, "replacement code": fresh, "wrong code": wrong} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log output contains the %s %q:\n%s", name, secret, logs.String())
		}
	}
}

// --- Host validation (DNS rebinding) ---

func TestHostAllowed(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		host    string
		want    bool
	}{
		{name: "IPv4 loopback", host: "127.0.0.1:8765", want: true},
		{name: "IPv6 loopback", host: "[::1]:8765", want: true},
		{name: "localhost", host: "localhost:8765", want: true},
		{name: "LAN address", host: "192.168.1.5:8765", want: true},
		{name: "localhost is case-insensitive", host: "LOCALHOST", want: true},
		{name: "foreign name with port", host: "evil.example:8765", want: false},
		{name: "foreign name", host: "evil.example", want: false},
		{name: "empty", host: "", want: false},
		{name: "IP as a label of a foreign name", host: "127.0.0.1.evil.example", want: false},
		{name: "mDNS name is refused by default", host: "mymac.local:8765", want: false},

		// An entry without a port matches that name on any port, and bare.
		{name: "listed name, port", allowed: []string{"mymac.local"}, host: "mymac.local:8765", want: true},
		{name: "listed name, other port", allowed: []string{"mymac.local"}, host: "mymac.local:9999", want: true},
		{name: "listed name, bare", allowed: []string{"mymac.local"}, host: "mymac.local", want: true},
		{name: "listed name is case-insensitive", allowed: []string{"MyMac.local"}, host: "mymac.LOCAL:8765", want: true},
		{name: "listing one name does not admit another", allowed: []string{"mymac.local"}, host: "evil.example:8765", want: false},
		{name: "listing is not a suffix match", allowed: []string{"mymac.local"}, host: "evil.mymac.local:8765", want: false},
		{name: "listing is not a prefix match", allowed: []string{"mymac.local"}, host: "mymac.local.evil.example", want: false},

		// An entry with a port matches only that exact host:port spelling.
		{name: "listed host:port, same", allowed: []string{"mymac.local:8765"}, host: "mymac.local:8765", want: true},
		{name: "listed host:port, other port", allowed: []string{"mymac.local:8765"}, host: "mymac.local:9999", want: false},
		{name: "listed host:port, bare name", allowed: []string{"mymac.local:8765"}, host: "mymac.local", want: false},

		{name: "blank entries match nothing", allowed: []string{"", "  "}, host: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServerV2(Config{Addr: "127.0.0.1:0", PairingTimeout: time.Minute, AllowedHosts: tt.allowed})
			defer s.Shutdown(t.Context())
			if got := s.hostAllowed(tt.host); got != tt.want {
				t.Errorf("hostAllowed(%q) with %v = %v, want %v", tt.host, tt.allowed, got, tt.want)
			}
		})
	}
}

// Through the real handler chain, as a browser on a rebound name would reach it:
// the Host header is the one thing the attacker's page cannot change.
func TestHostMiddleware_RejectsForeignHostBeforeAnyHandler(t *testing.T) {
	minted := 0
	s, _ := newLoggedServerV2(t, Config{OnPairCode: func(string) { minted++ }})
	defer s.Shutdown(t.Context())
	h := s.httpServer.Handler

	do := func(method, host, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"code":"123456"}`))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	cases := []struct{ method, path string }{
		{http.MethodGet, "/api/pair"},
		{http.MethodPost, "/api/pair"},
		{http.MethodGet, "/"},
		{http.MethodGet, "/ws/x"},
		{http.MethodPost, "/api/pair/submit"},
	}
	for _, c := range cases {
		t.Run("evil "+c.method+" "+c.path, func(t *testing.T) {
			w := do(c.method, "evil.example:8765", c.path)
			if w.Code != http.StatusMisdirectedRequest {
				t.Errorf("status = %d, want 421; body %q", w.Code, w.Body)
			}
		})
	}

	// A refused request reaches no handler: nothing was minted or announced,
	// and nothing about the pair was written to the response.
	s.mu.Lock()
	code, token := s.activePairCode, s.activePairToken
	s.mu.Unlock()
	if code != "" || token != "" || minted != 0 {
		t.Fatalf("rejected requests minted a pair: code=%q token=%q announced=%d", code, token, minted)
	}

	t.Run("loopback host is served", func(t *testing.T) {
		w := do(http.MethodGet, "127.0.0.1:8765", "/api/pair")
		if w.Code != http.StatusOK {
			t.Fatalf("/api/pair status = %d, want 200", w.Code)
		}
		if got := heldPairCode(t, s); strings.Contains(w.Body.String(), got) {
			t.Errorf("response carries the pair code: %s", w.Body)
		}
		// The other routes are past the Host gate: whatever they answer, it is
		// not 421.
		for _, c := range cases[2:] {
			if w := do(c.method, "127.0.0.1:8765", c.path); w.Code == http.StatusMisdirectedRequest {
				t.Errorf("%s %s with a loopback Host got 421", c.method, c.path)
			}
		}
	})
}

// The rebinding shape for the terminal's WebSocket: the page is on
// evil.example, the name resolves to loopback, so Origin and Host agree and the
// plain same-origin comparison alone would pass it. The Host gate is what stops
// it, and a forwarded-host header cannot talk the origin check into it either.
func TestWebSocketOrigin_RebindingShape(t *testing.T) {
	t.Run("rebound name is refused by the middleware", func(t *testing.T) {
		s, _ := newLoggedServerV2(t, Config{})
		defer s.Shutdown(t.Context())

		r := httptest.NewRequest(http.MethodGet, "/ws/x", nil)
		r.Host = "evil.example:8765"
		r.Header.Set("Origin", "http://evil.example:8765")
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("status = %d, want 421", w.Code)
		}
	})

	forwarded := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/ws/x", nil)
		r.Host = "127.0.0.1:8765"
		r.Header.Set("Origin", "http://evil.example")
		r.Header.Set("X-Forwarded-Host", "evil.example")
		return r
	}

	t.Run("unlisted X-Forwarded-Host is not believed", func(t *testing.T) {
		s, _ := newLoggedServerV2(t, Config{})
		defer s.Shutdown(t.Context())
		if s.checkSameOrigin(forwarded()) {
			t.Error("checkSameOrigin accepted an Origin vouched for only by an unlisted X-Forwarded-Host")
		}
	})

	t.Run("listed X-Forwarded-Host is believed", func(t *testing.T) {
		s, _ := newLoggedServerV2(t, Config{AllowedHosts: []string{"proxy.example"}})
		defer s.Shutdown(t.Context())
		r := forwarded()
		r.Header.Set("Origin", "https://proxy.example")
		r.Header.Set("X-Forwarded-Host", "proxy.example")
		if !s.checkSameOrigin(r) {
			t.Error("checkSameOrigin rejected the reverse proxy's own name once it was listed")
		}
		// Listing proxy.example does not make a different forwarded name trusted.
		r.Header.Set("X-Forwarded-Host", "evil.example")
		r.Header.Set("Origin", "http://evil.example")
		if s.checkSameOrigin(r) {
			t.Error("listing one name made another forwarded name trusted")
		}
	})
}

// A blank --allowed-host entry must not turn into "any host".
func TestHostAllowed_BlankEntriesAllowNothing(t *testing.T) {
	s := NewServerV2(Config{Addr: "127.0.0.1:0", AllowedHosts: []string{"", "  "}})
	defer s.Shutdown(t.Context())
	if s.hostAllowed("evil.example:8765") {
		t.Fatal("a blank allowed-host entry let a foreign host through")
	}
}

// An Origin that does not parse is not a same-origin request.
func TestCheckSameOrigin_UnparseableOriginIsRejected(t *testing.T) {
	s := NewServerV2(Config{Addr: "127.0.0.1:0"})
	defer s.Shutdown(t.Context())
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/ws/x", nil)
	r.Header.Set("Origin", "http://[::1")
	if checkSameOrigin(r) {
		t.Error("the legacy check accepted an unparseable Origin")
	}
	if s.checkSameOrigin(r) {
		t.Error("the server check accepted an unparseable Origin")
	}
}
