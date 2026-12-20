package kagent

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	runtimev1 "github.com/dimetron/pi-go/internal/kagent/runtimev1"
)

// kagent v1.1 stopped injecting the compiled agent configuration into the
// workload's environment. The ActorTemplate now carries only a small descriptor
// (BootstrapEnv) that pins an immutable bundle by revision and digest; the
// runtime fetches the bundle from the controller's BootstrapService during
// golden initialization and keeps it on the durable volume, so every Session
// forked from the snapshot starts with it and never calls the controller.
//
// A runtime that only reads ConfigEnv therefore starts with no configuration at
// all under v1.1: no MCP servers, no template systemPrompt and no ModelConfig,
// with nothing in the log to say so. MaterializeBootstrap closes that gap.
const (
	// BootstrapEnv holds the bootstrap descriptor (kagent >= v1.1).
	BootstrapEnv = "KAGENT_BOOTSTRAP_JSON"
	// ConfigEnv holds the compiled agent configuration. kagent < v1.1 sets it;
	// under v1.1 MaterializeBootstrap sets it from the bundle.
	ConfigEnv = "KAGENT_CONFIG_JSON"
	// AgentCardEnv holds the compiled Agent Card, set the same two ways.
	AgentCardEnv = "KAGENT_AGENT_CARD_JSON"
	// BootstrapDir is where the bundle is kept. It is on the durable volume, so
	// it is part of the golden snapshot.
	BootstrapDir = "/data/kagent/bootstrap"

	bootstrapFormatVersion uint32 = 1
	bootstrapMaxPayload           = 256 << 10
	// The bundle is the payload plus protobuf framing.
	bootstrapMaxBundle = bootstrapMaxPayload + (1 << 10)
	// The wakeup probe allows 30 seconds; leave headroom, as kagent's own
	// runtimes do. Past it startup fails and the controller retries the golden.
	bootstrapDeadline = 20 * time.Second
	bootstrapAttempt  = 3 * time.Second

	envPlaceholderPrefix = "__KAGENT_ENV["
	envPlaceholderSuffix = "]__"
)

// bootstrapDescriptor is the value of BootstrapEnv.
type bootstrapDescriptor struct {
	FormatVersion   uint32 `json:"format_version"`
	ControlPlaneURL string `json:"control_plane_url"`
	Revision        string `json:"revision"`
	SHA256          string `json:"sha256"`
}

func (d bootstrapDescriptor) validate() error {
	u, err := url.Parse(d.ControlPlaneURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid bootstrap control-plane URL")
	}
	if d.FormatVersion != bootstrapFormatVersion || !isSHA256Hex(d.Revision) || !isSHA256Hex(d.SHA256) {
		return errors.New("invalid bootstrap descriptor version or digest")
	}
	return nil
}

func isSHA256Hex(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

// bundleDigest hashes the version, then revision, config and card, each with a
// 64-bit big-endian length in front. It must match the controller's digest.
func bundleDigest(b *runtimev1.BootstrapBundle) string {
	h := sha256.New()
	_ = binary.Write(h, binary.BigEndian, b.GetFormatVersion())
	for _, field := range [][]byte{[]byte(b.GetRevision()), b.GetConfigJson(), b.GetAgentCardJson()} {
		_ = binary.Write(h, binary.BigEndian, uint64(len(field)))
		_, _ = h.Write(field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func validateBundle(b *runtimev1.BootstrapBundle) error {
	if b.GetFormatVersion() != bootstrapFormatVersion || !isSHA256Hex(b.GetRevision()) {
		return errors.New("invalid bootstrap bundle version or revision")
	}
	if len(b.GetConfigJson())+len(b.GetAgentCardJson()) > bootstrapMaxPayload {
		return fmt.Errorf("bootstrap configuration and Agent Card exceed %d bytes", bootstrapMaxPayload)
	}
	if !json.Valid(b.GetConfigJson()) || !json.Valid(b.GetAgentCardJson()) {
		return errors.New("invalid bootstrap JSON payload")
	}
	if b.GetSha256() != bundleDigest(b) {
		return errors.New("bootstrap bundle digest mismatch")
	}
	return nil
}

func (d bootstrapDescriptor) verify(b *runtimev1.BootstrapBundle) error {
	if err := validateBundle(b); err != nil {
		return err
	}
	if b.GetRevision() != d.Revision || b.GetSha256() != d.SHA256 {
		return errors.New("bootstrap bundle does not match the expected revision and digest")
	}
	return nil
}

// LoadBootstrap returns the bundle the descriptor pins: the one saved in
// directory when it is intact and of the same revision, otherwise the one
// fetched from the controller, which is verified and saved before it is
// returned.
//
// A saved bundle of another revision is replaced: that is how a Session that
// was upgraded to a newer revision of its Agent adopts the new configuration.
// A corrupt saved bundle is an error, never a reason to fetch.
func LoadBootstrap(ctx context.Context, rawDescriptor, directory string, dialOptions ...grpc.DialOption) (*runtimev1.BootstrapBundle, error) {
	var d bootstrapDescriptor
	if err := json.Unmarshal([]byte(rawDescriptor), &d); err != nil {
		return nil, fmt.Errorf("decode bootstrap descriptor: %w", err)
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(directory); err == nil {
		if !info.IsDir() {
			return nil, errors.New("invalid bootstrap directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	path := filepath.Join(directory, "bundle.pb")
	saved, err := readBundle(path)
	switch {
	case err == nil:
		if err := validateBundle(saved); err != nil {
			return nil, fmt.Errorf("saved bootstrap bundle: %w", err)
		}
		if saved.GetRevision() == d.Revision {
			if err := d.verify(saved); err != nil {
				return nil, err
			}
			return saved, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read saved bootstrap bundle: %w", err)
	}

	bundle, err := fetchBundle(ctx, d, dialOptions)
	if err != nil {
		return nil, err
	}
	if err := d.verify(bundle); err != nil {
		return nil, err
	}
	if err := saveBundle(path, bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}

func fetchBundle(ctx context.Context, d bootstrapDescriptor, dialOptions []grpc.DialOption) (*runtimev1.BootstrapBundle, error) {
	if strings.HasPrefix(d.ControlPlaneURL, "https://") {
		// The controller is plaintext inside the cluster, which is the only
		// place a harness runs. Refusing is better than a plaintext call to an
		// address that asked for TLS.
		return nil, errors.New("bootstrap over https is not supported by this runtime")
	}
	opts := append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(bootstrapMaxBundle)),
	}, dialOptions...)
	conn, err := grpc.NewClient(NormalizeAddress(d.ControlPlaneURL), opts...)
	if err != nil {
		return nil, fmt.Errorf("dial bootstrap service: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stub := runtimev1.NewBootstrapServiceClient(conn)

	ctx, cancel := context.WithTimeout(ctx, bootstrapDeadline)
	defer cancel()
	// Substrate's egress gateway replaces an existing Authorization header with
	// the actor's JWT. Without a header to replace, the call goes out
	// unauthenticated and the controller refuses it.
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+RuntimeActorTokenPlaceholder)
	for {
		attempt, stop := context.WithTimeout(ctx, bootstrapAttempt)
		response, err := stub.GetBootstrapConfig(attempt, &runtimev1.BootstrapServiceGetBootstrapConfigRequest{})
		stop()
		if err == nil {
			return response.GetBundle(), nil
		}
		// The template's binding to its bundle can lag the actor by a moment.
		if code := status.Code(err); code != codes.Unavailable && code != codes.DeadlineExceeded {
			return nil, fmt.Errorf("fetch bootstrap configuration: %w", err)
		}
		timer := time.NewTimer(time.Duration(100+rand.IntN(200)) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("bootstrap deadline: %w (last error: %w)", ctx.Err(), err)
		case <-timer.C:
		}
	}
}

func readBundle(path string) (*runtimev1.BootstrapBundle, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > bootstrapMaxBundle {
		return nil, errors.New("invalid saved bootstrap file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, bootstrapMaxBundle+1))
	if err != nil {
		return nil, err
	}
	b := &runtimev1.BootstrapBundle{}
	if err := proto.Unmarshal(raw, b); err != nil {
		return nil, err
	}
	return b, nil
}

// saveBundle writes the bundle through a temporary file and a rename, so a
// snapshot taken at any moment holds either the whole bundle or none.
func saveBundle(path string, bundle *runtimev1.BootstrapBundle) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create bootstrap directory: %w", err)
	}
	raw, err := proto.Marshal(bundle)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(directory, ".bundle-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// expandConfigEnv replaces every string that is exactly __KAGENT_ENV[NAME]__
// with the value of NAME. The compiler writes such a placeholder where a value
// is delivered beside the configuration, as an MCP server's credential is. A
// name that is not set is an error: a header sent as the literal placeholder
// would fail far from here.
func expandConfigEnv(v any, getenv func(string) string) (any, error) {
	switch t := v.(type) {
	case string:
		if strings.HasPrefix(t, envPlaceholderPrefix) && strings.HasSuffix(t, envPlaceholderSuffix) {
			name := t[len(envPlaceholderPrefix) : len(t)-len(envPlaceholderSuffix)]
			value := getenv(name)
			if value == "" {
				return nil, fmt.Errorf("bootstrap configuration needs environment variable %s, which is not set", name)
			}
			return value, nil
		}
		return t, nil
	case []any:
		for i := range t {
			x, err := expandConfigEnv(t[i], getenv)
			if err != nil {
				return nil, err
			}
			t[i] = x
		}
		return t, nil
	case map[string]any:
		for k := range t {
			x, err := expandConfigEnv(t[k], getenv)
			if err != nil {
				return nil, err
			}
			t[k] = x
		}
		return t, nil
	default:
		return v, nil
	}
}

// BootstrapResult says what MaterializeBootstrap did, for the startup log.
type BootstrapResult struct {
	// Source is "" when there was nothing to do, "env" when ConfigEnv was
	// already set (kagent < v1.1), and "bootstrap" when the bundle was loaded.
	Source   string
	Revision string
}

// MaterializeBootstrap makes the compiled configuration available where the
// rest of pi-go reads it: in ConfigEnv and AgentCardEnv.
//
// It does nothing when ConfigEnv is already set, or when there is no
// descriptor: outside kagent there is no configuration to load. With a
// descriptor it loads the bundle and sets both variables through setenv. A
// descriptor that cannot be honored is an error, and the caller should fail
// startup on it: a harness that serves without its configuration runs the
// wrong prompt with no tools and reports success.
func MaterializeBootstrap(ctx context.Context, getenv func(string) string, setenv func(string, string) error, directory string, dialOptions ...grpc.DialOption) (BootstrapResult, error) {
	if strings.TrimSpace(getenv(ConfigEnv)) != "" {
		return BootstrapResult{Source: "env"}, nil
	}
	raw := strings.TrimSpace(getenv(BootstrapEnv))
	if raw == "" {
		return BootstrapResult{}, nil
	}
	bundle, err := LoadBootstrap(ctx, raw, directory, dialOptions...)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("kagent bootstrap: %w", err)
	}
	var config any
	if err := json.Unmarshal(bundle.GetConfigJson(), &config); err != nil {
		return BootstrapResult{}, fmt.Errorf("kagent bootstrap: decode configuration: %w", err)
	}
	if config, err = expandConfigEnv(config, getenv); err != nil {
		return BootstrapResult{}, fmt.Errorf("kagent bootstrap: %w", err)
	}
	expanded, err := json.Marshal(config)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("kagent bootstrap: encode configuration: %w", err)
	}
	if err := setenv(ConfigEnv, string(expanded)); err != nil {
		return BootstrapResult{}, fmt.Errorf("kagent bootstrap: %w", err)
	}
	if card := bundle.GetAgentCardJson(); len(card) > 0 && strings.TrimSpace(getenv(AgentCardEnv)) == "" {
		if err := setenv(AgentCardEnv, string(card)); err != nil {
			return BootstrapResult{}, fmt.Errorf("kagent bootstrap: %w", err)
		}
	}
	return BootstrapResult{Source: "bootstrap", Revision: bundle.GetRevision()}, nil
}
