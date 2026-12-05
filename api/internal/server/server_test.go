package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/hurdad/flow-pipe/api/internal/config"
	"github.com/hurdad/flow-pipe/api/internal/model"
	"github.com/hurdad/flow-pipe/api/internal/store"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

// ------------------------------------------------------------------
// In-memory store
// ------------------------------------------------------------------

type memStore struct {
	mu      sync.Mutex
	flows   map[string]*flowpipev1.Flow
	schemas map[string][]*model.SchemaDefinition
	pingErr error
}

func (m *memStore) Ping(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pingErr
}

func (m *memStore) setPingErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pingErr = err
}

func newMemStore() *memStore {
	return &memStore{flows: map[string]*flowpipev1.Flow{}, schemas: map[string][]*model.SchemaDefinition{}}
}

func (m *memStore) CreateFlow(_ context.Context, s *flowpipev1.FlowSpec) (*flowpipev1.Flow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "flow name is required")
	}
	f := &flowpipev1.Flow{Name: s.GetName(), Version: 1, Spec: s}
	m.flows[f.Name] = f
	return f, nil
}

func (m *memStore) UpdateFlow(_ context.Context, name string, s *flowpipev1.FlowSpec, _ *uint64) (*flowpipev1.Flow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := &flowpipev1.Flow{Name: name, Version: 2, Spec: s}
	m.flows[name] = f
	return f, nil
}

func (m *memStore) GetFlow(_ context.Context, name string) (*flowpipev1.Flow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.flows[name]
	if !ok {
		// A plain error: the gateway maps it to 500, exercising the error paths.
		return nil, fmt.Errorf("flow %q not found", name)
	}
	return f, nil
}

func (m *memStore) ListFlows(context.Context, int, string) ([]*flowpipev1.Flow, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*flowpipev1.Flow, 0, len(m.flows))
	for _, f := range m.flows {
		out = append(out, f)
	}
	return out, "", nil
}

func (m *memStore) ListFlowVersions(_ context.Context, name string) ([]*flowpipev1.FlowVersionSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.flows[name]
	if !ok {
		return nil, fmt.Errorf("flow %q not found", name)
	}
	return []*flowpipev1.FlowVersionSummary{{Version: f.Version, Active: true}}, nil
}

func (m *memStore) DeleteFlow(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.flows, name)
	return nil
}

func (m *memStore) GetFlowStatus(context.Context, string) (*flowpipev1.FlowStatus, error) {
	return &flowpipev1.FlowStatus{State: flowpipev1.FlowState_FLOW_STATE_RUNNING}, nil
}

func (m *memStore) RollbackFlow(ctx context.Context, name string, _ uint64) (*flowpipev1.Flow, error) {
	return m.GetFlow(ctx, name)
}

func (m *memStore) CreateSchema(_ context.Context, s *model.SchemaDefinition) (*model.SchemaDefinition, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.Version = uint32(len(m.schemas[s.SchemaID]) + 1)
	m.schemas[s.SchemaID] = append(m.schemas[s.SchemaID], s)
	return s, nil
}

func (m *memStore) GetSchema(_ context.Context, id string, v uint32) (*model.SchemaDefinition, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.schemas[id] {
		if s.Version == v {
			return s, nil
		}
	}
	return nil, fmt.Errorf("schema %q %w", id, store.ErrNotFound)
}

func (m *memStore) ListSchemaVersions(_ context.Context, id string, _ int, _ string) ([]*model.SchemaDefinition, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.schemas[id], "", nil
}

func (m *memStore) DeleteSchema(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.schemas, id)
	return nil
}

// ------------------------------------------------------------------
// Helpers
// ------------------------------------------------------------------

func freeAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	return addr
}

// writeSelfSignedCert writes a cert/key pair valid for localhost and 127.0.0.1.
func writeSelfSignedCert(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	dir := t.TempDir()
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

// startServer builds the combined server and runs it until the test ends.
func startServer(t *testing.T, cfg config.Config, st *memStore) {
	t.Helper()
	srv, err := New(cfg, st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v after cancel", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	waitForListener(t, cfg.HTTPAddr)
	waitForListener(t, cfg.GRPCAddr)
}

func waitForListener(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("nothing listening on %s", addr)
}

func doHTTP(t *testing.T, client *http.Client, method, url, token, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// flowJSON is a minimal FlowSpec that passes server-side validation.
func flowJSON(name string) string {
	return `{"name":"` + name + `","stages":[{"name":"s","type":"noop","threads":1}]}`
}

// ------------------------------------------------------------------
// End-to-end: gateway + gRPC + auth
// ------------------------------------------------------------------

func TestServerEndToEndWithAuth(t *testing.T) {
	cfg := config.Config{
		GRPCAddr:    freeAddr(t),
		HTTPAddr:    freeAddr(t),
		AuthEnabled: true,
		// Two keys, as during a rotation: either one is accepted.
		APIKeys: []string{"old-secret", "secret"},
	}
	st := newMemStore()
	startServer(t, cfg, st)

	base := "http://" + cfg.HTTPAddr
	client := &http.Client{Timeout: 10 * time.Second}

	// HTTP auth.
	if code, _ := doHTTP(t, client, http.MethodGet, base+"/v1/flows", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: got %d, want 401", code)
	}
	if code, _ := doHTTP(t, client, http.MethodGet, base+"/v1/flows", "wrong", ""); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d, want 401", code)
	}

	// Gateway -> gRPC -> service -> store.
	code, body := doHTTP(t, client, http.MethodPost, base+"/v1/flows", "secret", flowJSON("orders"))
	if code != http.StatusOK {
		t.Fatalf("create: got %d %s", code, body)
	}
	var created struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Name != "orders" || created.Version != "1" {
		t.Fatalf("create body %q (%v)", body, err)
	}

	if code, body := doHTTP(t, client, http.MethodGet, base+"/v1/flows/orders/status", "secret", ""); code != http.StatusOK || !strings.Contains(body, "FLOW_STATE_RUNNING") {
		t.Fatalf("status: %d %s", code, body)
	}
	if code, body := doHTTP(t, client, http.MethodGet, base+"/v1/flows", "secret", ""); code != http.StatusOK || !strings.Contains(body, "orders") {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := doHTTP(t, client, http.MethodPost, base+"/v1/schemas", "secret",
		`{"schema_id":"s","format":"IN_MEMORY_SCHEMA_FORMAT_JSON","raw_schema":"e30="}`); code != http.StatusOK || !strings.Contains(body, `"version":1`) {
		t.Fatalf("create schema: %d %s", code, body)
	}

	// A plain store error surfaces as a 5xx through the gateway.
	if code, body := doHTTP(t, client, http.MethodGet, base+"/v1/flows/missing", "secret", ""); code < 500 || strings.Contains(body, "missing") {
		t.Fatalf("missing flow: got %d %s, want a generic 5xx", code, body)
	}
	if code, body := doHTTP(t, client, http.MethodGet, base+"/v1/flows/orders/versions", "old-secret", ""); code != http.StatusOK || !strings.Contains(body, `"active":true`) {
		t.Fatalf("versions with the second key: %d %s", code, body)
	}
	// Request validation surfaces as 400, before reaching the store.
	if code, body := doHTTP(t, client, http.MethodPost, base+"/v1/flows", "secret", `{"name":"orders"}`); code != http.StatusBadRequest {
		t.Fatalf("spec without stages: got %d %s, want 400", code, body)
	}
	if code, body := doHTTP(t, client, http.MethodDelete, base+"/v1/flows/..", "secret", ""); code < 400 || code >= 500 {
		// The gateway may resolve ".." itself and miss the route (404/405)
		// rather than reach the service (400); either way it is a 4xx.
		t.Fatalf("delete ..: got %d %s, want 4xx", code, body)
	}
	if code, body := doHTTP(t, client, http.MethodDelete, base+"/v1/flows/Bad_Name", "secret", ""); code != http.StatusBadRequest {
		t.Fatalf("delete invalid name: got %d %s, want 400", code, body)
	}
	if code, body := doHTTP(t, client, http.MethodGet, base+"/v1/schemas/missing/versions/1", "secret", ""); code != http.StatusNotFound {
		t.Fatalf("missing schema: got %d %s, want 404", code, body)
	}
	st.mu.Lock()
	nflows := len(st.flows)
	st.mu.Unlock()
	if nflows != 1 {
		t.Fatalf("invalid requests changed the store: %d flows", nflows)
	}

	// gRPC auth directly.
	conn, err := grpc.NewClient(cfg.GRPCAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	cli := flowpipev1.NewFlowServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := cli.ListFlows(ctx, &flowpipev1.ListFlowsRequest{}); status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "missing api key") {
		t.Fatalf("no key: %v", err)
	}
	badCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer nope")
	if _, err := cli.ListFlows(badCtx, &flowpipev1.ListFlowsRequest{}); status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("bad key: %v", err)
	}
	okCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "bearer secret")
	resp, err := cli.ListFlows(okCtx, &flowpipev1.ListFlowsRequest{})
	if err != nil || len(resp.GetFlows()) != 1 {
		t.Fatalf("authorized list: %v %v", resp, err)
	}
	if _, err := cli.GetFlow(okCtx, &flowpipev1.GetFlowRequest{Name: "missing"}); err == nil {
		t.Fatal("expected error for missing flow")
	}
}

func TestServerEndToEndWithTLS(t *testing.T) {
	certFile, keyFile, pool := writeSelfSignedCert(t)
	cfg := config.Config{
		GRPCAddr:          freeAddr(t),
		HTTPAddr:          freeAddr(t),
		HTTPTLSEnabled:    true,
		HTTPTLSCertFile:   certFile,
		HTTPTLSKeyFile:    keyFile,
		GRPCTLSEnabled:    true,
		GRPCTLSCertFile:   certFile,
		GRPCTLSKeyFile:    keyFile,
		GRPCTLSServerName: "localhost",
	}
	startServer(t, cfg, newMemStore())

	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
	code, body := doHTTP(t, client, http.MethodPost, "https://"+cfg.HTTPAddr+"/v1/flows", "", flowJSON("tls-flow"))
	if code != http.StatusOK || !strings.Contains(body, "tls-flow") {
		t.Fatalf("create over TLS: %d %s", code, body)
	}

	creds := credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12})
	conn, err := grpc.NewClient(cfg.GRPCAddr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := flowpipev1.NewFlowServiceClient(conn).GetFlow(ctx, &flowpipev1.GetFlowRequest{Name: "tls-flow"}); err != nil {
		t.Fatalf("gRPC over TLS: %v", err)
	}
}

func TestRunReturnsListenerError(t *testing.T) {
	// Occupy the HTTP port so the HTTP server fails to start.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer busy.Close()

	cfg := config.Config{GRPCAddr: freeAddr(t), HTTPAddr: busy.Addr().String()}
	srv, err := New(cfg, newMemStore())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Run(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected Run to return the HTTP listen error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
}

// ------------------------------------------------------------------
// Construction errors
// ------------------------------------------------------------------

func TestNewErrors(t *testing.T) {
	st := newMemStore()

	if _, err := New(config.Config{GRPCAddr: freeAddr(t), HTTPAddr: freeAddr(t), AuthEnabled: true}, st); err == nil || !strings.Contains(err.Error(), "grpc server") {
		t.Errorf("auth without key: %v", err)
	}

	// gRPC constructs fine but HTTP rejects its TLS config: New must fail and
	// must release the gRPC listener it already opened.
	grpcAddr := freeAddr(t)
	if _, err := New(config.Config{GRPCAddr: grpcAddr, HTTPAddr: freeAddr(t), HTTPTLSEnabled: true}, st); err == nil || !strings.Contains(err.Error(), "http server") {
		t.Errorf("http tls without cert: %v", err)
	}
	lis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		t.Errorf("gRPC listener leaked after New failed: %v", err)
	} else {
		_ = lis.Close()
	}

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer busy.Close()
	if _, err := NewGRPCServer(config.Config{GRPCAddr: busy.Addr().String()}, st); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Errorf("busy gRPC addr: %v", err)
	}

	missing := filepath.Join(t.TempDir(), "missing.pem")
	tlsAddr := freeAddr(t)
	if _, err := NewGRPCServer(config.Config{
		GRPCAddr: tlsAddr, GRPCTLSEnabled: true,
		GRPCTLSCertFile: missing, GRPCTLSKeyFile: missing, GRPCTLSServerName: "x",
	}, st); err == nil || !strings.Contains(err.Error(), "grpc tls config") {
		t.Errorf("unreadable gRPC cert: %v", err)
	}
	if lis, err := net.Listen("tcp", tlsAddr); err != nil {
		t.Errorf("gRPC listener leaked after TLS config failed: %v", err)
	} else {
		_ = lis.Close()
	}

	if _, err := NewHTTPServer(config.Config{
		GRPCAddr: freeAddr(t), GRPCTLSEnabled: true,
		GRPCTLSCertFile: missing, GRPCTLSServerName: "x",
	}, st); err == nil || !strings.Contains(err.Error(), "grpc tls config") {
		t.Errorf("unreadable gateway client cert: %v", err)
	}
	if _, err := NewHTTPServer(config.Config{AuthEnabled: true}, st); err == nil {
		t.Error("NewHTTPServer: expected auth error")
	}
	if _, err := NewHTTPServer(config.Config{AuthEnabled: true, APIKeyFile: missing}, st); err == nil || !strings.Contains(err.Error(), "api key file") {
		t.Errorf("unreadable api key file: %v", err)
	}
}

func TestEnsureTLSConfigured(t *testing.T) {
	httpCases := []struct {
		cfg  config.Config
		want string
	}{
		{config.Config{}, ""},
		{config.Config{HTTPTLSEnabled: true}, "cert file is empty"},
		{config.Config{HTTPTLSEnabled: true, HTTPTLSCertFile: "c"}, "key file is empty"},
		{config.Config{HTTPTLSEnabled: true, HTTPTLSCertFile: "c", HTTPTLSKeyFile: "k"}, ""},
	}
	for _, tc := range httpCases {
		checkErr(t, "http", ensureHTTPServerTLSConfigured(tc.cfg), tc.want)
	}

	grpcCases := []struct {
		cfg  config.Config
		want string
	}{
		{config.Config{}, ""},
		{config.Config{GRPCTLSEnabled: true}, "cert file is empty"},
		{config.Config{GRPCTLSEnabled: true, GRPCTLSCertFile: "c"}, "key file is empty"},
		{config.Config{GRPCTLSEnabled: true, GRPCTLSCertFile: "c", GRPCTLSKeyFile: "k"}, "server name is empty"},
		{config.Config{GRPCTLSEnabled: true, GRPCTLSCertFile: "c", GRPCTLSKeyFile: "k", GRPCTLSServerName: "s"}, ""},
	}
	for _, tc := range grpcCases {
		checkErr(t, "grpc", ensureGRPCServerTLSConfigured(tc.cfg), tc.want)
	}

	_, err := newAuthenticator(config.Config{AuthEnabled: true, APIKeys: []string{"  "}})
	checkErr(t, "auth", err, "api key is empty")
	_, err = newAuthenticator(config.Config{AuthEnabled: true, APIKeys: []string{"k"}})
	checkErr(t, "auth", err, "")
}

func checkErr(t *testing.T, label string, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Errorf("%s: unexpected error %v", label, err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: got %v, want error containing %q", label, err, want)
	}
}

func TestParseBearerToken(t *testing.T) {
	cases := map[string]string{
		"":                "",
		"   ":             "",
		"Basic abc":       "",
		"Bearer abc":      "abc",
		"bearer   abc  ":  "abc",
		"BEARER x":        "x",
		"Bearer":          "",
		"Bearertokenonly": "",
	}
	for in, want := range cases {
		if got := parseBearerToken(in); got != want {
			t.Errorf("parseBearerToken(%q) = %q, want %q", in, got, want)
		}
	}
	if got := firstBearerToken([]string{"Basic x", "Bearer second"}); got != "second" {
		t.Errorf("firstBearerToken = %q", got)
	}
	if got := firstBearerToken(nil); got != "" {
		t.Errorf("firstBearerToken(nil) = %q", got)
	}
}

func TestAuthDisabledPassesThrough(t *testing.T) {
	called := false
	off, err := newAuthenticator(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = off.unaryInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{},
		func(context.Context, interface{}) (interface{}, error) { called = true; return nil, nil })
	if err != nil || !called {
		t.Fatalf("interceptor with auth disabled: called=%v err=%v", called, err)
	}

	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if h := off.httpMiddleware(next); fmt.Sprintf("%p", h) != fmt.Sprintf("%p", next) {
		t.Fatal("HTTP middleware with auth disabled should return the next handler unchanged")
	}
}
