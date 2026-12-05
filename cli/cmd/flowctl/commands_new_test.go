package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pagedAPI serves ListFlows / ListSchemaVersions in pages of pageSize and
// ListFlowVersions / CreateFlow / UpdateFlow with canned answers.
type pagedAPI struct {
	flowpipev1.UnimplementedFlowServiceServer
	flowpipev1.UnimplementedSchemaRegistryServiceServer

	total       int
	pageSize    int
	listCalls   int
	badToken    bool // return the same token forever
	exists      bool // CreateFlow answers AlreadyExists
	updateReq   *flowpipev1.UpdateFlowRequest
	versionsReq *flowpipev1.ListFlowVersionsRequest
}

// page returns the [start, end) slice for token and the next token.
func (p *pagedAPI) page(token string) (int, int, string, error) {
	start := 0
	if token != "" {
		if _, err := fmt.Sscanf(token, "p%d", &start); err != nil {
			return 0, 0, "", status.Error(codes.InvalidArgument, "bad token")
		}
	}
	end := min(start+p.pageSize, p.total)
	next := ""
	if end < p.total {
		next = fmt.Sprintf("p%d", end)
	}
	if p.badToken {
		next = token
		if next == "" {
			next = "p0"
		}
	}
	return start, end, next, nil
}

func (p *pagedAPI) ListFlows(_ context.Context, r *flowpipev1.ListFlowsRequest) (*flowpipev1.ListFlowsResponse, error) {
	p.listCalls++
	start, end, next, err := p.page(r.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &flowpipev1.ListFlowsResponse{NextPageToken: next}
	for i := start; i < end; i++ {
		resp.Flows = append(resp.Flows, &flowpipev1.FlowSummary{Name: fmt.Sprintf("flow-%03d", i)})
	}
	return resp, nil
}

func (p *pagedAPI) ListSchemaVersions(_ context.Context, r *flowpipev1.ListSchemaVersionsRequest) (*flowpipev1.ListSchemaVersionsResponse, error) {
	p.listCalls++
	start, end, next, err := p.page(r.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &flowpipev1.ListSchemaVersionsResponse{NextPageToken: next}
	for i := start; i < end; i++ {
		resp.Schemas = append(resp.Schemas, &flowpipev1.SchemaDefinition{SchemaId: r.GetSchemaId(), Version: uint32(i + 1)})
	}
	return resp, nil
}

func (p *pagedAPI) ListFlowVersions(_ context.Context, r *flowpipev1.ListFlowVersionsRequest) (*flowpipev1.ListFlowVersionsResponse, error) {
	p.versionsReq = r
	return &flowpipev1.ListFlowVersionsResponse{Versions: []*flowpipev1.FlowVersionSummary{
		{Version: 3}, {Version: 2, Active: true}, {Version: 1},
	}}, nil
}

func (p *pagedAPI) CreateFlow(_ context.Context, r *flowpipev1.CreateFlowRequest) (*flowpipev1.Flow, error) {
	if p.exists {
		return nil, status.Errorf(codes.AlreadyExists, "flow %q already exists", r.GetSpec().GetName())
	}
	return &flowpipev1.Flow{Name: r.GetSpec().GetName(), Version: 1}, nil
}

func (p *pagedAPI) UpdateFlow(_ context.Context, r *flowpipev1.UpdateFlowRequest) (*flowpipev1.Flow, error) {
	p.updateReq = r
	if r.ExpectedVersion != nil && r.GetExpectedVersion() != 7 {
		return nil, status.Error(codes.Aborted, "active version is 7")
	}
	return &flowpipev1.Flow{Name: r.GetName(), Version: 8}, nil
}

func startPagedAPI(t *testing.T, api *pagedAPI) string {
	t.Helper()
	srv := grpc.NewServer()
	flowpipev1.RegisterFlowServiceServer(srv, api)
	flowpipev1.RegisterSchemaRegistryServiceServer(srv, api)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func TestListCommandFetchesAllPages(t *testing.T) {
	resetGlobals(t)
	api := &pagedAPI{total: 250, pageSize: 100}
	apiAddr = startPagedAPI(t, api)

	var out bytes.Buffer
	listCmd.SetOut(&out)
	t.Cleanup(func() { listCmd.SetOut(nil) })

	if err := listCmd.RunE(listCmd, nil); err != nil {
		t.Fatalf("list: %v", err)
	}
	if api.listCalls != 3 {
		t.Fatalf("expected 3 page requests, got %d", api.listCalls)
	}
	for _, want := range []string{"flow-000", "flow-099", "flow-100", "flow-249"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %s", want)
		}
	}
	if strings.Contains(out.String(), "next_page_token\":\"p") {
		t.Fatalf("combined output should not carry a page token:\n%s", out.String())
	}

	// A server that repeats its token must not loop the CLI.
	apiAddr = startPagedAPI(t, &pagedAPI{total: 10, pageSize: 1, badToken: true})
	if err := listCmd.RunE(listCmd, nil); err == nil || !strings.Contains(err.Error(), "repeated page token") {
		t.Fatalf("repeated token: %v", err)
	}
}

func TestSchemaListFetchesAllPages(t *testing.T) {
	resetGlobals(t)
	api := &pagedAPI{total: 5, pageSize: 2}
	apiAddr = startPagedAPI(t, api)

	var out bytes.Buffer
	schemaListCmd.SetOut(&out)
	t.Cleanup(func() { schemaListCmd.SetOut(nil) })

	if err := schemaListCmd.RunE(schemaListCmd, []string{"orders"}); err != nil {
		t.Fatalf("schema list: %v", err)
	}
	if api.listCalls != 3 || strings.Count(out.String(), `"schema_id":"orders"`) != 5 {
		t.Fatalf("calls=%d output:\n%s", api.listCalls, out.String())
	}

	apiAddr = startPagedAPI(t, &pagedAPI{total: 10, pageSize: 1, badToken: true})
	if err := schemaListCmd.RunE(schemaListCmd, []string{"orders"}); err == nil || !strings.Contains(err.Error(), "repeated page token") {
		t.Fatalf("repeated token: %v", err)
	}
}

func TestVersionsCommand(t *testing.T) {
	resetGlobals(t)
	api := &pagedAPI{}
	apiAddr = startPagedAPI(t, api)

	var out bytes.Buffer
	versionsCmd.SetOut(&out)
	t.Cleanup(func() { versionsCmd.SetOut(nil) })

	if err := versionsCmd.RunE(versionsCmd, []string{"orders"}); err != nil {
		t.Fatalf("versions: %v", err)
	}
	if api.versionsReq.GetName() != "orders" || !strings.Contains(out.String(), `"active":true`) {
		t.Fatalf("request %v output %s", api.versionsReq, out.String())
	}

	// fakeAPI does not implement ListFlowVersions.
	apiAddr = startFakeAPI(t, &fakeAPI{})
	if err := versionsCmd.RunE(versionsCmd, []string{"orders"}); err == nil || !strings.Contains(err.Error(), "list flow versions") {
		t.Fatalf("server error: %v", err)
	}
}

func TestUpdateExpectedVersion(t *testing.T) {
	resetGlobals(t)
	api := &pagedAPI{}
	apiAddr = startPagedAPI(t, api)
	t.Cleanup(func() {
		updateName, updateExpectedVersion = "", 0
		_ = updateCmd.Flags().Set("expected-version", "0")
		updateCmd.Flags().Lookup("expected-version").Changed = false
	})

	// Not set: no precondition sent.
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if api.updateReq.ExpectedVersion != nil {
		t.Fatalf("expected_version sent without the flag: %v", api.updateReq)
	}

	if err := updateCmd.Flags().Set("expected-version", "7"); err != nil {
		t.Fatal(err)
	}
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)}); err != nil {
		t.Fatalf("update --expected-version 7: %v", err)
	}
	if api.updateReq.GetExpectedVersion() != 7 {
		t.Fatalf("expected_version not sent: %v", api.updateReq)
	}

	// Even 0 is sent once given explicitly.
	if err := updateCmd.Flags().Set("expected-version", "0"); err != nil {
		t.Fatal(err)
	}
	if err := updateCmd.RunE(updateCmd, []string{writeFlow(t, validFlow)}); status.Code(unwrapStatus(err)) != codes.Aborted {
		t.Fatalf("stale expected version: %v", err)
	}
	if api.updateReq.ExpectedVersion == nil || api.updateReq.GetExpectedVersion() != 0 {
		t.Fatalf("explicit 0 not sent: %v", api.updateReq)
	}
}

// unwrapStatus finds the gRPC status error inside a wrapped CLI error.
func unwrapStatus(err error) error {
	for e := err; e != nil; {
		if _, ok := status.FromError(e); ok {
			return e
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			break
		}
		e = u.Unwrap()
	}
	return err
}

func TestSubmitExistingFlowHintsUpdate(t *testing.T) {
	resetGlobals(t)
	apiAddr = startPagedAPI(t, &pagedAPI{exists: true})
	err := submitCmd.RunE(submitCmd, []string{writeFlow(t, validFlow)})
	if err == nil || !strings.Contains(err.Error(), "flowctl update") || status.Code(unwrapStatus(err)) != codes.AlreadyExists {
		t.Fatalf("submit of an existing flow: %v", err)
	}
}

func TestAPIKeyFile(t *testing.T) {
	resetGlobals(t)
	api := &fakeAPI{}
	apiAddr = startFakeAPI(t, api)
	var buf bytes.Buffer
	oldWarn := warnOut
	warnOut = &buf
	t.Cleanup(func() { warnOut = oldWarn })

	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	if err := os.WriteFile(keyFile, []byte("# flow-pipe key\n\n  from-file  \nignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	apiKeyFile = keyFile
	if err := stopCmd.RunE(stopCmd, []string{"f"}); err != nil {
		t.Fatalf("stop with key file: %v", err)
	}
	if len(api.authz) != 1 || api.authz[0] != "Bearer from-file" {
		t.Fatalf("authorization from file: %v", api.authz)
	}

	// --api-key wins over the file.
	apiKey = "inline"
	if err := stopCmd.RunE(stopCmd, []string{"f"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if api.authz[1] != "Bearer inline" {
		t.Fatalf("inline key should win: %v", api.authz)
	}
	apiKey = ""

	apiKeyFile = filepath.Join(dir, "missing")
	if err := stopCmd.RunE(stopCmd, []string{"f"}); err == nil || !strings.Contains(err.Error(), "read api key file") {
		t.Fatalf("missing key file: %v", err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("# nothing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	apiKeyFile = empty
	if err := stopCmd.RunE(stopCmd, []string{"f"}); err == nil || !strings.Contains(err.Error(), "contains no key") {
		t.Fatalf("empty key file: %v", err)
	}
}

// The root persistent flags reach subcommands whether given before or
// after the subcommand name.
func TestPersistentAPIFlags(t *testing.T) {
	resetGlobals(t)
	api := &fakeAPI{}
	addr := startFakeAPI(t, api)
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("k1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	oldWarn := warnOut
	warnOut = &buf
	t.Cleanup(func() {
		warnOut = oldWarn
		rootCmd.SetArgs(nil)
	})

	for _, args := range [][]string{
		{"--api", addr, "--api-key-file", keyFile, "--timeout", "5s", "stop", "a"},
		{"stop", "b", "--api", addr, "--api-key-file", keyFile},
	} {
		rootCmd.SetArgs(args)
		if err := Execute(); err != nil {
			t.Fatalf("Execute(%v): %v", args, err)
		}
	}
	if len(api.authz) != 2 || api.authz[0] != "Bearer k1" || api.deleteReq.GetName() != "b" {
		t.Fatalf("authz %v last delete %v", api.authz, api.deleteReq)
	}

	// --namespace is accepted (deprecated, no effect).
	rootCmd.SetArgs([]string{"--namespace", "x", "--api", addr, "stop", "c"})
	if err := Execute(); err != nil {
		t.Fatalf("--namespace: %v", err)
	}

	// Help documents the gRPC host:port form.
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"--help"})
	t.Cleanup(func() { rootCmd.SetOut(os.Stdout) })
	if err := Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "host:port") || strings.Contains(out.String(), "https://") || strings.Contains(out.String(), "--namespace") {
		t.Fatalf("help text:\n%s", out.String())
	}
}

func TestEnvOrDefault(t *testing.T) {
	t.Setenv("FLOWCTL_TEST_STR", "")
	if envOrDefault("FLOWCTL_TEST_STR", "d") != "d" {
		t.Fatal("empty should return fallback")
	}
	t.Setenv("FLOWCTL_TEST_STR", "v")
	if envOrDefault("FLOWCTL_TEST_STR", "d") != "v" {
		t.Fatal("set value ignored")
	}
}
