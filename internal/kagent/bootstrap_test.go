package kagent

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	runtimev1 "github.com/dimetron/pi-go/internal/kagent/runtimev1"
)

const testRevision = "a547e4890704e066f916e10b0c6f7ae6c98b28504116e9a26ceec61a01655c8b"

func testBundle(t *testing.T, revision, config string) *runtimev1.BootstrapBundle {
	t.Helper()
	b := &runtimev1.BootstrapBundle{
		FormatVersion: bootstrapFormatVersion,
		Revision:      revision,
		ConfigJson:    []byte(config),
		AgentCardJson: []byte(`{"name":"pi-go"}`),
	}
	b.Sha256 = bundleDigest(b)
	return b
}

func testDescriptor(t *testing.T, b *runtimev1.BootstrapBundle) string {
	t.Helper()
	raw, err := json.Marshal(bootstrapDescriptor{
		FormatVersion: bootstrapFormatVersion,
		// An IP literal: gRPC's resolver needs no DNS for it, and the bufconn
		// dialer ignores the address anyway.
		ControlPlaneURL: "http://127.0.0.1:8083",
		Revision:        b.GetRevision(),
		SHA256:          b.GetSha256(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// bootstrapServer answers GetBootstrapConfig with bundle, after failing the
// first unavailable calls, and records what it was asked.
type bootstrapServer struct {
	runtimev1.UnimplementedBootstrapServiceServer
	bundle      *runtimev1.BootstrapBundle
	unavailable int32
	calls       atomic.Int32
	authHeader  atomic.Value
}

func (s *bootstrapServer) GetBootstrapConfig(ctx context.Context, _ *runtimev1.BootstrapServiceGetBootstrapConfigRequest) (*runtimev1.BootstrapServiceGetBootstrapConfigResponse, error) {
	n := s.calls.Add(1)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		s.authHeader.Store(strings.Join(md.Get("authorization"), ","))
	}
	if n <= s.unavailable {
		return nil, status.Error(codes.Unavailable, "template binding pending")
	}
	return &runtimev1.BootstrapServiceGetBootstrapConfigResponse{Bundle: s.bundle}, nil
}

func serveBootstrap(t *testing.T, srv *bootstrapServer) grpc.DialOption {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	runtimev1.RegisterBootstrapServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	return grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() })
}

func TestLoadBootstrapFetchesVerifiesAndSaves(t *testing.T) {
	bundle := testBundle(t, testRevision, `{"agent":{"instruction":"be brief"}}`)
	srv := &bootstrapServer{bundle: bundle, unavailable: 2}
	dial := serveBootstrap(t, srv)
	dir := filepath.Join(t.TempDir(), "bootstrap")

	got, err := LoadBootstrap(context.Background(), testDescriptor(t, bundle), dir, dial)
	if err != nil {
		t.Fatalf("LoadBootstrap: %v", err)
	}
	if string(got.GetConfigJson()) != string(bundle.GetConfigJson()) {
		t.Errorf("config = %s", got.GetConfigJson())
	}
	if n := srv.calls.Load(); n != 3 {
		t.Errorf("calls = %d, want 3 (two Unavailable, then the bundle)", n)
	}
	// The egress gateway only mints the actor's JWT over a header it can replace.
	if h, _ := srv.authHeader.Load().(string); h != "Bearer "+RuntimeActorTokenPlaceholder {
		t.Errorf("authorization = %q", h)
	}
	if _, err := os.Stat(filepath.Join(dir, "bundle.pb")); err != nil {
		t.Fatalf("bundle not saved: %v", err)
	}

	// A Session forked from the golden snapshot has the file and must not need
	// the controller: load again with a dialer that cannot connect.
	offline := grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		t.Error("the saved bundle was not used: the controller was dialed")
		return nil, os.ErrClosed
	})
	again, err := LoadBootstrap(context.Background(), testDescriptor(t, bundle), dir, offline)
	if err != nil {
		t.Fatalf("LoadBootstrap from the saved bundle: %v", err)
	}
	if again.GetSha256() != bundle.GetSha256() {
		t.Errorf("saved bundle digest = %s", again.GetSha256())
	}
}

func TestLoadBootstrapReplacesSavedBundleOfAnotherRevision(t *testing.T) {
	old := testBundle(t, strings.Repeat("0", 64), `{"agent":{"instruction":"old"}}`)
	dir := t.TempDir()
	if err := saveBundle(filepath.Join(dir, "bundle.pb"), old); err != nil {
		t.Fatal(err)
	}
	current := testBundle(t, testRevision, `{"agent":{"instruction":"new"}}`)
	dial := serveBootstrap(t, &bootstrapServer{bundle: current})

	got, err := LoadBootstrap(context.Background(), testDescriptor(t, current), dir, dial)
	if err != nil {
		t.Fatalf("LoadBootstrap: %v", err)
	}
	if got.GetRevision() != testRevision {
		t.Errorf("revision = %s, want the descriptor's", got.GetRevision())
	}
	saved, err := readBundle(filepath.Join(dir, "bundle.pb"))
	if err != nil || saved.GetRevision() != testRevision {
		t.Errorf("saved bundle was not replaced: %v %s", err, saved.GetRevision())
	}
}

func TestLoadBootstrapRefusesWhatTheDescriptorDoesNotPin(t *testing.T) {
	pinned := testBundle(t, testRevision, `{"agent":{}}`)
	descriptor := testDescriptor(t, pinned)

	t.Run("another payload under the pinned revision", func(t *testing.T) {
		other := testBundle(t, testRevision, `{"agent":{"instruction":"swapped"}}`)
		dial := serveBootstrap(t, &bootstrapServer{bundle: other})
		dir := t.TempDir()
		if _, err := LoadBootstrap(context.Background(), descriptor, dir, dial); err == nil {
			t.Fatal("a bundle with another digest was accepted")
		}
		if _, err := os.Stat(filepath.Join(dir, "bundle.pb")); err == nil {
			t.Error("a refused bundle was saved")
		}
	})
	t.Run("a payload changed after it was hashed", func(t *testing.T) {
		tampered := testBundle(t, testRevision, `{"agent":{}}`)
		tampered.ConfigJson = []byte(`{"agent":{"instruction":"x"}}`)
		dial := serveBootstrap(t, &bootstrapServer{bundle: tampered})
		if _, err := LoadBootstrap(context.Background(), descriptor, t.TempDir(), dial); err == nil {
			t.Fatal("a bundle whose digest does not match its content was accepted")
		}
	})
	t.Run("a corrupt saved bundle", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "bundle.pb"), []byte("not a bundle"), 0o600); err != nil {
			t.Fatal(err)
		}
		dial := serveBootstrap(t, &bootstrapServer{bundle: pinned})
		if _, err := LoadBootstrap(context.Background(), descriptor, dir, dial); err == nil {
			t.Fatal("a corrupt saved bundle was replaced silently")
		}
	})
	t.Run("a permanent refusal is not retried", func(t *testing.T) {
		srv := &refusingServer{}
		lis := bufconn.Listen(1 << 20)
		g := grpc.NewServer()
		runtimev1.RegisterBootstrapServiceServer(g, srv)
		go func() { _ = g.Serve(lis) }()
		t.Cleanup(g.Stop)
		dial := grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() })
		if _, err := LoadBootstrap(context.Background(), descriptor, t.TempDir(), dial); err == nil {
			t.Fatal("PermissionDenied was not an error")
		}
		if n := srv.calls.Load(); n != 1 {
			t.Errorf("calls = %d, want 1", n)
		}
	})
}

type refusingServer struct {
	runtimev1.UnimplementedBootstrapServiceServer
	calls atomic.Int32
}

func (s *refusingServer) GetBootstrapConfig(context.Context, *runtimev1.BootstrapServiceGetBootstrapConfigRequest) (*runtimev1.BootstrapServiceGetBootstrapConfigResponse, error) {
	s.calls.Add(1)
	return nil, status.Error(codes.PermissionDenied, "no bundle for this actor")
}

func TestBootstrapDescriptorValidation(t *testing.T) {
	good := bootstrapDescriptor{FormatVersion: 1, ControlPlaneURL: "http://c:8083", Revision: testRevision, SHA256: testRevision}
	if err := good.validate(); err != nil {
		t.Fatalf("valid descriptor refused: %v", err)
	}
	for name, mutate := range map[string]func(*bootstrapDescriptor){
		"format version": func(d *bootstrapDescriptor) { d.FormatVersion = 2 },
		"userinfo":       func(d *bootstrapDescriptor) { d.ControlPlaneURL = "http://u:p@c:8083" },
		"path":           func(d *bootstrapDescriptor) { d.ControlPlaneURL = "http://c:8083/x" },
		"scheme":         func(d *bootstrapDescriptor) { d.ControlPlaneURL = "ftp://c" },
		"short revision": func(d *bootstrapDescriptor) { d.Revision = "abc" },
		"upper digest":   func(d *bootstrapDescriptor) { d.SHA256 = strings.ToUpper(testRevision) },
	} {
		d := good
		mutate(&d)
		if err := d.validate(); err == nil {
			t.Errorf("%s: an invalid descriptor was accepted", name)
		}
	}
}

func TestMaterializeBootstrapSetsTheVariablesTheRuntimeReads(t *testing.T) {
	config := `{"agent":{"instruction":"be brief","http_tools":[{"name":"agent-memory","params":{"url":"http://gw:8080/mcp/agent-memory","headers":{"Authorization":"__KAGENT_ENV[KAGENT_CREDENTIAL_AB12]__"}},"tools":["note_read"]}]}}`
	bundle := testBundle(t, testRevision, config)
	dial := serveBootstrap(t, &bootstrapServer{bundle: bundle})
	env := map[string]string{
		BootstrapEnv:               testDescriptor(t, bundle),
		"KAGENT_CREDENTIAL_AB12":   "kagent-credential-injected",
		"SOMETHING_ELSE_UNRELATED": "x",
	}
	getenv := func(k string) string { return env[k] }
	setenv := func(k, v string) error { env[k] = v; return nil }

	res, err := MaterializeBootstrap(context.Background(), getenv, setenv, t.TempDir(), dial)
	if err != nil {
		t.Fatalf("MaterializeBootstrap: %v", err)
	}
	if res.Source != "bootstrap" || res.Revision != testRevision {
		t.Errorf("result = %+v", res)
	}
	var got struct {
		Agent struct {
			Instruction string `json:"instruction"`
			HTTPTools   []struct {
				Params struct {
					Headers map[string]string `json:"headers"`
				} `json:"params"`
			} `json:"http_tools"`
		} `json:"agent"`
	}
	if err := json.Unmarshal([]byte(env[ConfigEnv]), &got); err != nil {
		t.Fatalf("%s is not JSON: %v", ConfigEnv, err)
	}
	if got.Agent.Instruction != "be brief" {
		t.Errorf("instruction = %q", got.Agent.Instruction)
	}
	// The placeholder names the variable that carries the value the egress
	// gateway swaps for the real credential; the literal must not go out.
	if h := got.Agent.HTTPTools[0].Params.Headers["Authorization"]; h != "kagent-credential-injected" {
		t.Errorf("Authorization = %q, want the expanded value", h)
	}
	if env[AgentCardEnv] != `{"name":"pi-go"}` {
		t.Errorf("%s = %q", AgentCardEnv, env[AgentCardEnv])
	}
}

func TestMaterializeBootstrapLeavesOtherDeploymentsAlone(t *testing.T) {
	never := func(string, string) error { t.Error("setenv was called"); return nil }
	offline := grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		t.Error("the controller was dialed")
		return nil, os.ErrClosed
	})

	// Not a kagent harness.
	res, err := MaterializeBootstrap(context.Background(), func(string) string { return "" }, never, t.TempDir(), offline)
	if err != nil || res.Source != "" {
		t.Errorf("no descriptor: %+v, %v", res, err)
	}
	// kagent before v1.1: the configuration is already in the environment.
	old := func(k string) string {
		if k == ConfigEnv {
			return `{"agent":{}}`
		}
		return ""
	}
	res, err = MaterializeBootstrap(context.Background(), old, never, t.TempDir(), offline)
	if err != nil || res.Source != "env" {
		t.Errorf("config in the environment: %+v, %v", res, err)
	}
}

func TestMaterializeBootstrapFailsOnAnUnsetPlaceholder(t *testing.T) {
	bundle := testBundle(t, testRevision, `{"agent":{"http_tools":[{"params":{"url":"http://gw/mcp/x","headers":{"Authorization":"__KAGENT_ENV[KAGENT_CREDENTIAL_MISSING]__"}}}]}}`)
	dial := serveBootstrap(t, &bootstrapServer{bundle: bundle})
	env := map[string]string{BootstrapEnv: testDescriptor(t, bundle)}
	_, err := MaterializeBootstrap(context.Background(), func(k string) string { return env[k] },
		func(k, v string) error { env[k] = v; return nil }, t.TempDir(), dial)
	if err == nil || !strings.Contains(err.Error(), "KAGENT_CREDENTIAL_MISSING") {
		t.Fatalf("err = %v, want one that names the variable", err)
	}
	if env[ConfigEnv] != "" {
		t.Errorf("%s was set from a configuration that could not be completed", ConfigEnv)
	}
}
