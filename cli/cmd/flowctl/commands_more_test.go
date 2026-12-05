package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const validFlow = `name: test-flow
queues:
  - name: q1
    capacity: 8
stages:
  - name: src
    type: noop_source
    threads: 1
    output_queue: q1
  - name: sink
    type: stdout_sink
    threads: 1
    input_queue: q1
`

// invalidFlow parses but fails validation (no name).
const invalidFlow = `queues:
  - name: q1
    capacity: 8
`

func writeFlow(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flow.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// resetGlobals restores the package-level flag variables after a test.
func resetGlobals(t *testing.T) {
	t.Helper()
	saved := struct {
		apiKey, cert, server string
		tls, verbose         bool
	}{apiKey, grpcTLSCertFile, grpcTLSServerName, grpcTLSEnabled, verbose}
	t.Cleanup(func() {
		apiKey, grpcTLSCertFile, grpcTLSServerName = saved.apiKey, saved.cert, saved.server
		grpcTLSEnabled, verbose = saved.tls, saved.verbose
	})
	apiKey, grpcTLSCertFile, grpcTLSServerName, grpcTLSEnabled, verbose = "", "", "", false, false
}

// ------------------------------------------------------------
// fake API
// ------------------------------------------------------------

type fakeAPI struct {
	flowpipev1.UnimplementedFlowServiceServer
	flowpipev1.UnimplementedSchemaRegistryServiceServer

	fail      bool
	createReq *flowpipev1.CreateFlowRequest
	updateReq *flowpipev1.UpdateFlowRequest
	deleteReq *flowpipev1.DeleteFlowRequest
	schemaReq any
	authz     []string
}

func (f *fakeAPI) record(ctx context.Context) error {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		f.authz = append(f.authz, md.Get("authorization")...)
	}
	if f.fail {
		return status.Error(codes.FailedPrecondition, "rejected by fake")
	}
	return nil
}

func (f *fakeAPI) CreateFlow(ctx context.Context, r *flowpipev1.CreateFlowRequest) (*flowpipev1.Flow, error) {
	f.createReq = r
	return &flowpipev1.Flow{Name: r.GetSpec().GetName()}, f.record(ctx)
}

func (f *fakeAPI) UpdateFlow(ctx context.Context, r *flowpipev1.UpdateFlowRequest) (*flowpipev1.Flow, error) {
	f.updateReq = r
	return &flowpipev1.Flow{Name: r.GetName()}, f.record(ctx)
}

func (f *fakeAPI) DeleteFlow(ctx context.Context, r *flowpipev1.DeleteFlowRequest) (*emptypb.Empty, error) {
	f.deleteReq = r
	return &emptypb.Empty{}, f.record(ctx)
}

func (f *fakeAPI) CreateSchema(ctx context.Context, r *flowpipev1.CreateSchemaRequest) (*flowpipev1.SchemaDefinition, error) {
	f.schemaReq = r
	return &flowpipev1.SchemaDefinition{SchemaId: r.GetSchema().GetSchemaId(), Version: 1}, f.record(ctx)
}

func (f *fakeAPI) GetSchema(ctx context.Context, r *flowpipev1.GetSchemaRequest) (*flowpipev1.SchemaDefinition, error) {
	f.schemaReq = r
	return &flowpipev1.SchemaDefinition{SchemaId: r.GetSchemaId(), Version: r.GetVersion()}, f.record(ctx)
}

func (f *fakeAPI) ListSchemaVersions(ctx context.Context, r *flowpipev1.ListSchemaVersionsRequest) (*flowpipev1.ListSchemaVersionsResponse, error) {
	f.schemaReq = r
	return &flowpipev1.ListSchemaVersionsResponse{Schemas: []*flowpipev1.SchemaDefinition{{SchemaId: r.GetSchemaId(), Version: 1}, {SchemaId: r.GetSchemaId(), Version: 2}}}, f.record(ctx)
}

func (f *fakeAPI) DeleteSchema(ctx context.Context, r *flowpipev1.DeleteSchemaRequest) (*emptypb.Empty, error) {
	f.schemaReq = r
	return &emptypb.Empty{}, f.record(ctx)
}

func startFakeAPI(t *testing.T, api *fakeAPI, opts ...grpc.ServerOption) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(opts...)
	flowpipev1.RegisterFlowServiceServer(srv, api)
	flowpipev1.RegisterSchemaRegistryServiceServer(srv, api)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// closedAddr returns an address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	return addr
}

// ------------------------------------------------------------
// submit / update / stop
// ------------------------------------------------------------

func TestSubmitCommand(t *testing.T) {
	resetGlobals(t)
	api := &fakeAPI{}
	submitAPIAddr, submitTimeout = startFakeAPI(t, api), 5*time.Second
	apiKey = "secret"

	if err := submitCmd.RunE(submitCmd, []string{writeFlow(t, validFlow)}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if api.createReq.GetSpec().GetName() != "test-flow" {
		t.Fatalf("create request: %v", api.createReq)
	}
	if len(api.authz) != 1 || api.authz[0] != "Bearer secret" {
		t.Fatalf("authorization metadata: %v", api.authz)
	}
}

// Sending an API key without TLS works but warns on stderr; no key, no warning.
func TestPlaintextAPIKeyWarning(t *testing.T) {
	resetGlobals(t)
	var buf bytes.Buffer
	oldWarn := warnOut
	warnOut = &buf
	t.Cleanup(func() { warnOut = oldWarn })

	addr := startFakeAPI(t, &fakeAPI{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := dialAPI(ctx, addr)
	if err != nil {
		t.Fatalf("dial without key: %v", err)
	}
	_ = conn.Close()
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning without a key: %q", buf.String())
	}

	apiKey = "secret"
	conn, err = dialAPI(ctx, addr)
	if err != nil {
		t.Fatalf("dial with key: %v", err)
	}
	_ = conn.Close()
	if !strings.Contains(buf.String(), "unencrypted") {
		t.Fatalf("expected plaintext warning, got %q", buf.String())
	}
}

func TestSubmitCommandErrors(t *testing.T) {
	resetGlobals(t)
	submitTimeout = 2 * time.Second

	submitAPIAddr = startFakeAPI(t, &fakeAPI{})
	if err := submitCmd.RunE(submitCmd, []string{filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Fatal("missing file: expected error")
	}
	if err := submitCmd.RunE(submitCmd, []string{writeFlow(t, invalidFlow)}); err == nil {
		t.Fatal("invalid flow: expected error")
	}

	submitAPIAddr = ""
	if err := submitCmd.RunE(submitCmd, []string{writeFlow(t, validFlow)}); err == nil {
		t.Fatal("no address: expected error")
	}

	submitAPIAddr = startFakeAPI(t, &fakeAPI{fail: true})
	err := submitCmd.RunE(submitCmd, []string{writeFlow(t, validFlow)})
	if err == nil || !strings.Contains(err.Error(), "submit flow") {
		t.Fatalf("server error: %v", err)
	}
}

func TestUpdateCommand(t *testing.T) {
	resetGlobals(t)
	api := &fakeAPI{}
	updateAPIAddr, updateTimeout = startFakeAPI(t, api), 5*time.Second
	t.Cleanup(func() { updateName = "" })

	updateName = ""
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if api.updateReq.GetName() != "test-flow" {
		t.Fatalf("name should default to spec name: %v", api.updateReq)
	}

	updateName = "renamed"
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)}); err != nil {
		t.Fatalf("update --name: %v", err)
	}
	if api.updateReq.GetName() != "renamed" {
		t.Fatalf("--name not used: %v", api.updateReq)
	}
}

func TestUpdateCommandErrors(t *testing.T) {
	resetGlobals(t)
	updateTimeout = 2 * time.Second
	updateName = ""
	updateAPIAddr = startFakeAPI(t, &fakeAPI{})

	if err := updateCmd.RunE(updateCmd, []string{filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Fatal("missing file: expected error")
	}
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, invalidFlow)}); err == nil {
		t.Fatal("invalid flow: expected error")
	}

	updateAPIAddr = ""
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)}); err == nil {
		t.Fatal("no address: expected error")
	}

	updateAPIAddr = startFakeAPI(t, &fakeAPI{fail: true})
	err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)})
	if err == nil || !strings.Contains(err.Error(), "update flow") {
		t.Fatalf("server error: %v", err)
	}
}

func TestStopCommand(t *testing.T) {
	resetGlobals(t)
	api := &fakeAPI{}
	stopAPIAddr, stopTimeout = startFakeAPI(t, api), 5*time.Second

	if err := stopCmd.RunE(stopCmd, []string{"flow-x"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if api.deleteReq.GetName() != "flow-x" {
		t.Fatalf("delete request: %v", api.deleteReq)
	}

	stopAPIAddr = startFakeAPI(t, &fakeAPI{fail: true})
	if err := stopCmd.RunE(stopCmd, []string{"flow-x"}); err == nil || !strings.Contains(err.Error(), "delete flow") {
		t.Fatalf("server error: %v", err)
	}

	stopAPIAddr = ""
	if err := stopCmd.RunE(stopCmd, []string{"flow-x"}); err == nil {
		t.Fatal("no address: expected error")
	}
}

// ------------------------------------------------------------
// get / list / status / rollback error paths
// ------------------------------------------------------------

func TestReadCommandsPropagateErrors(t *testing.T) {
	resetGlobals(t)
	failing := startFakeAPI(t, &fakeAPI{fail: true})
	getAPIAddr, listAPIAddr, statusAPIAddr, rollbackAPIAddr = "", "", "", ""
	getTimeout, listTimeout, statusTimeout, rollbackTimeout = time.Second, time.Second, time.Second, time.Second
	rollbackVersion = 1

	cases := []struct {
		name string
		run  func() error
		addr *string
	}{
		{"get", func() error { return getCmd.RunE(getCmd, []string{"f"}) }, &getAPIAddr},
		{"list", func() error { return listCmd.RunE(listCmd, nil) }, &listAPIAddr},
		{"status", func() error { return statusCmd.RunE(statusCmd, []string{"f"}) }, &statusAPIAddr},
		{"rollback", func() error { return rollbackCmd.RunE(rollbackCmd, []string{"f"}) }, &rollbackAPIAddr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*tc.addr = ""
			if err := tc.run(); err == nil {
				t.Fatal("no address: expected error")
			}
			// fakeAPI does not implement these methods, so the embedded
			// Unimplemented server returns an error.
			*tc.addr = failing
			if err := tc.run(); err == nil {
				t.Fatal("server error: expected error")
			}
		})
	}

	rollbackAPIAddr = failing
	rollbackVersion = 0
	if err := rollbackCmd.RunE(rollbackCmd, []string{"f"}); err == nil {
		t.Fatal("rollback without version: expected error")
	}
}

// ------------------------------------------------------------
// schema
// ------------------------------------------------------------

func TestSchemaCommands(t *testing.T) {
	resetGlobals(t)
	api := &fakeAPI{}
	addr := startFakeAPI(t, api)
	schemaCreateAPIAddr, schemaGetAPIAddr, schemaListAPIAddr, schemaDeleteAPIAddr = addr, addr, addr, addr
	schemaCreateTimeout, schemaGetTimeout, schemaListTimeout, schemaDeleteTimeout = 5*time.Second, 5*time.Second, 5*time.Second, 5*time.Second

	schemaFile := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(schemaFile, []byte(`{"type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	schemaCreateFormat, schemaCreateFilePath = "json", schemaFile

	var out bytes.Buffer
	schemaCreateCmd.SetOut(&out)
	schemaGetCmd.SetOut(&out)
	schemaListCmd.SetOut(&out)
	schemaDeleteCmd.SetOut(&out)
	t.Cleanup(func() {
		for _, c := range schemaCmd.Commands() {
			c.SetOut(nil)
		}
	})

	if err := schemaCreateCmd.RunE(schemaCreateCmd, []string{"orders"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	cr := api.schemaReq.(*flowpipev1.CreateSchemaRequest)
	if cr.GetSchema().GetFormat() != flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON ||
		string(cr.GetSchema().GetRawSchema()) != `{"type":"object"}` {
		t.Fatalf("create request: %v", cr)
	}

	if err := schemaGetCmd.RunE(schemaGetCmd, []string{"orders", "2"}); err != nil {
		t.Fatalf("get: %v", err)
	}
	if gr := api.schemaReq.(*flowpipev1.GetSchemaRequest); gr.GetVersion() != 2 {
		t.Fatalf("get request: %v", gr)
	}

	if err := schemaListCmd.RunE(schemaListCmd, []string{"orders"}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if err := schemaDeleteCmd.RunE(schemaDeleteCmd, []string{"orders"}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := api.schemaReq.(*flowpipev1.DeleteSchemaRequest); !ok {
		t.Fatalf("delete request: %T", api.schemaReq)
	}

	for _, want := range []string{`"schema_id":"orders"`, `"version":2`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %s:\n%s", want, out.String())
		}
	}
}

func TestSchemaCommandErrors(t *testing.T) {
	resetGlobals(t)
	failing := startFakeAPI(t, &fakeAPI{fail: true})
	schemaCreateTimeout, schemaGetTimeout, schemaListTimeout, schemaDeleteTimeout = time.Second, time.Second, time.Second, time.Second

	schemaFile := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(schemaFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// create: bad format, missing file, no address, server error
	schemaCreateAPIAddr = failing
	schemaCreateFormat, schemaCreateFilePath = "xml", schemaFile
	if err := schemaCreateCmd.RunE(schemaCreateCmd, []string{"s"}); err == nil {
		t.Fatal("bad format: expected error")
	}
	schemaCreateFormat, schemaCreateFilePath = "json", ""
	if err := schemaCreateCmd.RunE(schemaCreateCmd, []string{"s"}); err == nil {
		t.Fatal("no file: expected error")
	}
	schemaCreateFilePath = schemaFile
	schemaCreateAPIAddr = ""
	if err := schemaCreateCmd.RunE(schemaCreateCmd, []string{"s"}); err == nil {
		t.Fatal("no address: expected error")
	}
	schemaCreateAPIAddr = failing
	if err := schemaCreateCmd.RunE(schemaCreateCmd, []string{"s"}); err == nil || !strings.Contains(err.Error(), "create schema") {
		t.Fatalf("server error: %v", err)
	}

	// get: bad version, no address, server error
	schemaGetAPIAddr = failing
	if err := schemaGetCmd.RunE(schemaGetCmd, []string{"s", "zero"}); err == nil {
		t.Fatal("bad version: expected error")
	}
	schemaGetAPIAddr = ""
	if err := schemaGetCmd.RunE(schemaGetCmd, []string{"s", "1"}); err == nil {
		t.Fatal("no address: expected error")
	}
	schemaGetAPIAddr = failing
	if err := schemaGetCmd.RunE(schemaGetCmd, []string{"s", "1"}); err == nil || !strings.Contains(err.Error(), "get schema") {
		t.Fatalf("server error: %v", err)
	}

	// list / delete: no address, server error
	for _, tc := range []struct {
		run  func() error
		addr *string
		want string
	}{
		{func() error { return schemaListCmd.RunE(schemaListCmd, []string{"s"}) }, &schemaListAPIAddr, "list schema versions"},
		{func() error { return schemaDeleteCmd.RunE(schemaDeleteCmd, []string{"s"}) }, &schemaDeleteAPIAddr, "delete schema"},
	} {
		*tc.addr = ""
		if err := tc.run(); err == nil {
			t.Fatalf("%s no address: expected error", tc.want)
		}
		*tc.addr = failing
		if err := tc.run(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s server error: %v", tc.want, err)
		}
	}
}

func TestParseQueueSchemaFormat(t *testing.T) {
	cases := map[string]flowpipev1.InMemorySchemaFormat{
		"arrow": flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_ARROW, " Apache-Arrow ": flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_ARROW,
		"JSON":  flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON,
		"proto": flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_PROTOBUF, "protobuf": flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_PROTOBUF,
		"flatbuffer": flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_FLATBUFFERS, "flatbuffers": flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_FLATBUFFERS,
	}
	for in, want := range cases {
		got, err := parseQueueSchemaFormat(in)
		if err != nil || got != want {
			t.Fatalf("%q: got %v %v", in, got, err)
		}
	}
	if _, err := parseQueueSchemaFormat("avro"); err == nil {
		t.Fatal("avro: expected error")
	}
}

func TestParseSchemaVersion(t *testing.T) {
	if v, err := parseSchemaVersion("7"); err != nil || v != 7 {
		t.Fatalf("7: %v %v", v, err)
	}
	for _, bad := range []string{"0", "-1", "abc", "4294967296"} {
		if _, err := parseSchemaVersion(bad); err == nil {
			t.Fatalf("%q: expected error", bad)
		}
	}
}

func TestReadSchemaPayload(t *testing.T) {
	if _, err := readSchemaPayload(""); err == nil {
		t.Fatal("empty path: expected error")
	}
	if _, err := readSchemaPayload(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file: expected error")
	}

	// "-" reads stdin.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })
	if _, err := w.WriteString("from-stdin"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	data, err := readSchemaPayload("-")
	if err != nil || string(data) != "from-stdin" {
		t.Fatalf("stdin: %q %v", data, err)
	}

	// A closed stdin makes the read fail.
	_ = r.Close()
	if _, err := readSchemaPayload("-"); err == nil {
		t.Fatal("closed stdin: expected error")
	}
}

// ------------------------------------------------------------
// validate / run
// ------------------------------------------------------------

func TestValidateCommand(t *testing.T) {
	if err := validateCmd.RunE(validateCmd, []string{writeFlow(t, validFlow)}); err != nil {
		t.Fatalf("valid flow: %v", err)
	}
	if err := validateCmd.RunE(validateCmd, []string{writeFlow(t, invalidFlow)}); err == nil {
		t.Fatal("invalid flow: expected error")
	}
	if err := validateCmd.RunE(validateCmd, []string{filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Fatal("missing file: expected error")
	}
}

// fakeRuntimeOnPath installs an executable flow_runtime that exits with code.
func fakeRuntimeOnPath(t *testing.T, code string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nexit " + code + "\n"
	if err := os.WriteFile(filepath.Join(dir, "flow_runtime"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestRunCommand(t *testing.T) {
	flow := writeFlow(t, validFlow)

	fakeRuntimeOnPath(t, "0")
	if err := runCmd.RunE(runCmd, []string{flow}); err != nil {
		t.Fatalf("run: %v", err)
	}

	fakeRuntimeOnPath(t, "3")
	if err := runCmd.RunE(runCmd, []string{flow}); err == nil || !strings.Contains(err.Error(), "run flow runtime") {
		t.Fatalf("runtime failure: %v", err)
	}

	t.Setenv("PATH", t.TempDir()) // no flow_runtime at all
	if err := runCmd.RunE(runCmd, []string{flow}); err == nil {
		t.Fatal("missing runtime: expected error")
	}

	if err := runCmd.RunE(runCmd, []string{writeFlow(t, invalidFlow)}); err == nil {
		t.Fatal("invalid flow: expected error")
	}
	if err := runCmd.RunE(runCmd, []string{filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Fatal("missing file: expected error")
	}
}

// ------------------------------------------------------------
// dialAPI / credentials / root helpers
// ------------------------------------------------------------

// selfSignedCert writes a certificate for "flow-api.test" and returns the
// PEM path plus a matching server TLS config.
func selfSignedCert(t *testing.T) (string, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "flow-api.test"},
		DNSNames:     []string{"flow-api.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	return path, &tls.Config{Certificates: []tls.Certificate{pair}}
}

func TestDialAPIWithTLSAndAPIKey(t *testing.T) {
	resetGlobals(t)
	certPath, serverTLS := selfSignedCert(t)
	api := &fakeAPI{}
	addr := startFakeAPI(t, api, grpc.Creds(credentials.NewTLS(serverTLS)))

	grpcTLSEnabled, grpcTLSCertFile, grpcTLSServerName = true, certPath, "flow-api.test"
	apiKey = "Bearer already-prefixed"
	stopAPIAddr, stopTimeout = addr, 5*time.Second

	if err := stopCmd.RunE(stopCmd, []string{"secure"}); err != nil {
		t.Fatalf("stop over TLS: %v", err)
	}
	if len(api.authz) != 1 || api.authz[0] != "Bearer already-prefixed" {
		t.Fatalf("authorization: %v", api.authz)
	}
}

func TestDialAPIValidation(t *testing.T) {
	resetGlobals(t)
	ctx := context.Background()

	if _, err := dialAPI(ctx, ""); err == nil {
		t.Fatal("empty address: expected error")
	}

	grpcTLSEnabled = true
	if _, err := dialAPI(ctx, "x:1"); err == nil || !strings.Contains(err.Error(), "cert file") {
		t.Fatalf("missing cert: %v", err)
	}
	grpcTLSCertFile = "/does/not/exist.pem"
	if _, err := dialAPI(ctx, "x:1"); err == nil || !strings.Contains(err.Error(), "server name") {
		t.Fatalf("missing server name: %v", err)
	}
	grpcTLSServerName = "flow-api.test"
	if _, err := dialAPI(ctx, "x:1"); err == nil || !strings.Contains(err.Error(), "grpc tls config") {
		t.Fatalf("unreadable cert: %v", err)
	}

	grpcTLSEnabled = false
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := dialAPI(short, closedAddr(t)); err == nil || !strings.Contains(err.Error(), "connect to api") {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestAPIKeyCredentials(t *testing.T) {
	md, err := apiKeyCredentials{}.GetRequestMetadata(context.Background())
	if err != nil || md != nil {
		t.Fatalf("empty token: %v %v", md, err)
	}
	c := apiKeyCredentials{token: "Bearer t", requireTransportSecurity: true}
	md, _ = c.GetRequestMetadata(context.Background())
	if md["authorization"] != "Bearer t" || !c.RequireTransportSecurity() {
		t.Fatalf("metadata %v secure %v", md, c.RequireTransportSecurity())
	}
}

func TestFormatBearerToken(t *testing.T) {
	cases := map[string]string{"": "", "  ": "", "abc": "Bearer abc", " bearer xyz ": "bearer xyz", "Bearer q": "Bearer q"}
	for in, want := range cases {
		if got := formatBearerToken(in); got != want {
			t.Fatalf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestEnvBoolDefault(t *testing.T) {
	t.Setenv("FLOWCTL_TEST_BOOL", "true")
	if !envBoolDefault("FLOWCTL_TEST_BOOL", false) {
		t.Fatal("true")
	}
	t.Setenv("FLOWCTL_TEST_BOOL", "garbage")
	if !envBoolDefault("FLOWCTL_TEST_BOOL", true) {
		t.Fatal("unparseable should return fallback")
	}
	os.Unsetenv("FLOWCTL_TEST_BOOL")
	if envBoolDefault("FLOWCTL_TEST_BOOL", false) {
		t.Fatal("unset should return fallback")
	}
}

func TestDebugf(t *testing.T) {
	resetGlobals(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = oldStderr })

	debugf("hidden %d", 1)
	verbose = true
	debugf("shown %d", 2)
	_ = w.Close()
	os.Stderr = oldStderr

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	if strings.Contains(buf.String(), "hidden") || !strings.Contains(buf.String(), "shown 2") {
		t.Fatalf("stderr: %q", buf.String())
	}
}

func TestExecuteHelp(t *testing.T) {
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"--help"})
	t.Cleanup(func() {
		rootCmd.SetOut(os.Stdout)
		rootCmd.SetArgs(nil)
	})
	if err := Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, sub := range []string{"submit", "schema", "validate", "rollback"} {
		if !strings.Contains(out.String(), sub) {
			t.Fatalf("help missing %q:\n%s", sub, out.String())
		}
	}
}
