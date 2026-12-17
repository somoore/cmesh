package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"cmesh/internal/audit"
	"cmesh/internal/config"
	tsid "cmesh/internal/identity/tailscale"
	"cmesh/internal/mesh/schema"
	"cmesh/internal/policy"
	profiledefs "cmesh/internal/profile"
	"cmesh/internal/runner"
	"cmesh/internal/runner/probe"
	"cmesh/internal/store"
	"cmesh/internal/task"
	"cmesh/internal/testutil"
	"cmesh/internal/version"
)

func TestHelloIncludesCmeshBuildIdentity(t *testing.T) {
	oldVersion, oldCommit, oldDate := version.Version, version.Commit, version.Date
	version.Version = "test-version"
	version.Commit = "test-commit"
	version.Date = "2026-06-16T00:00:00Z"
	t.Cleanup(func() {
		version.Version, version.Commit, version.Date = oldVersion, oldCommit, oldDate
	})

	server := newTestServer(t, t.TempDir(), &blockingRunner{})
	req := httptest.NewRequest(http.MethodGet, "/v1/hello", nil)
	req.RemoteAddr = "100.64.0.1:12345"
	res := httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("hello status = %d, body = %s", res.Code, res.Body.String())
	}
	var hello schema.HelloResponse
	if err := json.Unmarshal(res.Body.Bytes(), &hello); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if hello.CmeshVersion != "test-version" || hello.CmeshCommit != "test-commit" || hello.CmeshDate != "2026-06-16T00:00:00Z" {
		t.Fatalf("hello build identity = version %q commit %q date %q", hello.CmeshVersion, hello.CmeshCommit, hello.CmeshDate)
	}
}

func TestCancelSignalsRunningTask(t *testing.T) {
	root := t.TempDir()
	run := &blockingRunner{started: make(chan time.Duration, 1), cancelled: make(chan struct{})}
	server := newTestServer(t, root, run)

	createBody := `{
		"task_id":"tsk_taskone",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"wait until cancelled",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"timeout_s":60,
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}

	select {
	case timeout := <-run.started:
		if timeout != 10*time.Millisecond {
			t.Fatalf("timeout = %v, want profile max_runtime ceiling", timeout)
		}
	case <-time.After(time.Second):
		t.Fatal("runner did not start")
	}

	cancelReq := httptest.NewRequest(http.MethodPost, "/v1/tasks/tsk_taskone/cancel", nil)
	cancelReq.RemoteAddr = "100.64.0.1:12345"
	cancelRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(cancelRes, cancelReq)
	if cancelRes.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, body = %s", cancelRes.Code, cancelRes.Body.String())
	}

	select {
	case <-run.cancelled:
	case <-time.After(time.Second):
		t.Fatal("runner context was not cancelled")
	}

	rec, err := server.Store.GetTask(context.Background(), "tsk_taskone")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.State != task.StateCancelled {
		t.Fatalf("state = %q, want cancelled", rec.State)
	}
	waitForTaskSecretsRemoved(t, server.Config.Node.DataDir, "tsk_taskone")
}

func TestRunnerConcurrencyLeavesWaitingTaskQueued(t *testing.T) {
	root := t.TempDir()
	release := make(chan struct{})
	run := &gateRunner{started: make(chan string, 2), release: release}
	server := newTestServer(t, root, run)
	server.Config.Profiles["dev"] = config.ProfileConfig{Runner: "fake", Claims: []string{"read_files", "edit_repo"}, MaxRuntime: config.Duration{Duration: time.Minute}}
	server.Config.Runners["fake"] = config.RunnerConfig{Command: []string{"fake"}, DefaultProfile: "dev", Concurrency: 1}

	createTask := func(id string) {
		t.Helper()
		createBody := `{
			"task_id":` + strconv.Quote(id) + `,
			"origin_node_id":"mac-studio",
			"origin_session_id":"session-1",
			"prompt":"wait",
			"cwd":` + strconv.Quote(root) + `,
			"runner":"fake",
			"profile":"dev",
			"timeout_s":60,
			"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
		}`
		createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
		createReq.RemoteAddr = "100.64.0.1:12345"
		createRes := httptest.NewRecorder()
		server.Handler().ServeHTTP(createRes, createReq)
		if createRes.Code != http.StatusAccepted {
			t.Fatalf("create %s status = %d, body = %s", id, createRes.Code, createRes.Body.String())
		}
	}

	createTask("tsk_taskone")
	select {
	case got := <-run.started:
		if got != "tsk_taskone" {
			t.Fatalf("first started task = %q, want tsk_taskone", got)
		}
	case <-time.After(time.Second):
		t.Fatal("first task did not start")
	}

	createTask("tsk_tasktwo")
	time.Sleep(50 * time.Millisecond)
	rec, err := server.Store.GetTask(context.Background(), "tsk_tasktwo")
	if err != nil {
		t.Fatalf("GetTask tsk_tasktwo: %v", err)
	}
	if rec.State != task.StateQueued {
		t.Fatalf("tsk_tasktwo state = %q, want queued while runner concurrency is full", rec.State)
	}
	select {
	case got := <-run.started:
		t.Fatalf("task %s started before runner slot was available", got)
	default:
	}

	close(release)

	select {
	case got := <-run.started:
		if got != "tsk_tasktwo" {
			t.Fatalf("second started task = %q, want tsk_tasktwo", got)
		}
	case <-time.After(time.Second):
		t.Fatal("second task did not start after slot was released")
	}
	waitForTerminalTask(t, server, "tsk_taskone")
	waitForTerminalTask(t, server, "tsk_tasktwo")
}

func TestQueryProfilePromptDoesNotExecuteOrWriteTargetFile(t *testing.T) {
	root := t.TempDir()
	run := probe.New(map[string]probe.ProfileConfig{
		profiledefs.Query: {
			Capabilities:          []string{profiledefs.CapDiskInfo, profiledefs.CapSystemInfo},
			MaxOutputBytes:        65536,
			EnforcementConfidence: "high",
		},
	})
	server := newTestServer(t, root, run)
	server.Config.Profiles = map[string]config.ProfileConfig{
		profiledefs.Query: {
			Runner:                profiledefs.RunnerProbe,
			Capabilities:          []string{profiledefs.CapDiskInfo, profiledefs.CapSystemInfo},
			Claims:                []string{profiledefs.CapDiskInfo, profiledefs.CapSystemInfo},
			Writes:                profiledefs.WritesDeny,
			Shell:                 profiledefs.ShellDeny,
			EnforcementConfidence: "high",
			MaxRuntime:            config.Duration{Duration: time.Minute},
		},
	}
	server.Config.Runners = map[string]config.RunnerConfig{
		profiledefs.RunnerProbe: {Command: []string{"builtin"}, DefaultProfile: profiledefs.Query},
	}
	server.Policy = policy.New(server.Config)

	target := filepath.Join(root, "query-should-not-write.txt")
	createBody := `{
		"task_id":"tsk_querypromptnoexec",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":` + strconv.Quote("create "+target) + `,
		"cwd":` + strconv.Quote(root) + `,
		"profile":"query",
		"wait":true,
		"timeout_s":5,
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("query profile prompt created target file or unexpected stat error: %v", err)
	}
	rec, err := server.Store.GetTask(context.Background(), "tsk_querypromptnoexec")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.State != task.StateFailed {
		t.Fatalf("state = %q, want failed because probe requires typed QueryKind", rec.State)
	}
}

func TestReadonlyInspectSelfSelectsAllowedCWD(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	server.Config.Profiles[profiledefs.ReadonlyAgent] = config.ProfileConfig{
		Runner:       "fake",
		Capabilities: []string{profiledefs.CapReadFiles},
		Claims:       []string{profiledefs.CapReadFiles},
		Writes:       profiledefs.WritesDeny,
		Shell:        profiledefs.ShellAllow,
		MaxRuntime:   config.Duration{Duration: time.Minute},
	}
	server.Policy = policy.New(server.Config)

	createBody := `{
		"task_id":"tsk_inspectnocwd",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"task_kind":"inspect",
		"prompt":"tell me how much battery is left",
		"runner":"fake",
		"profile":"readonly-agent",
		"wait":true,
		"timeout_s":5,
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	rec, err := server.Store.GetTask(context.Background(), "tsk_inspectnocwd")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.CWD == "" {
		t.Fatal("readonly inspect task did not self-select a cwd")
	}
	normalizedRoot, err := policy.NormalizeCWD(root)
	if err != nil {
		t.Fatalf("NormalizeCWD root: %v", err)
	}
	normalizedCWD, err := policy.NormalizeCWD(rec.CWD)
	if err != nil {
		t.Fatalf("NormalizeCWD rec.CWD: %v", err)
	}
	if normalizedCWD != normalizedRoot {
		t.Fatalf("cwd = %q, want %q", normalizedCWD, normalizedRoot)
	}
}

func TestCreateTaskRejectsMismatchedOriginClaim(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	server.Audit = audit.NewWriter(auditPath, server.Config.Node.ID)

	createBody := `{
		"task_id":"tsk_taskone",
		"origin_node_id":"evil-peer",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"evil-peer","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusForbidden {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	if _, err := server.Store.GetTask(context.Background(), "tsk_taskone"); err == nil {
		t.Fatal("forged task should not be stored")
	}
	body, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit: %v", err)
	}
	text := string(body)
	for _, want := range []string{`"type":"task.dispatch.denied"`, `"policy_decision":"provenance_mismatch"`, `"error_code":"peer_unauthorized"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("audit log missing %s:\n%s", want, text)
		}
	}
}

func TestCreateTaskDerivesHopCountFromVerifiedChain(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})

	createBody := `{
		"task_id":"tsk_hop",
		"origin_node_id":"origin",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{
			"origin_node_id":"origin",
			"origin_session_id":"session-1",
			"delegation_chain":["origin","mac-studio"],
			"hop_count":0
		}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.2:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_hop")
	rec, err := server.Store.GetTask(context.Background(), "tsk_hop")
	if err != nil {
		t.Fatalf("stored task: %v", err)
	}
	if rec.HopCount != 1 {
		t.Fatalf("hop count = %d, want derived chain length 1", rec.HopCount)
	}
}

func TestPeerSmokeTestsBackToAuthenticatedCaller(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	var sawSmokePrompt bool
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/hello":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"node_id":"node-mac","node_name":"mac-studio","schema_versions":["v1"],"runners":[{"name":"fake","profiles":["dev"]}],"capabilities":["tasks"]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks":
			var raw schema.CreateTaskRequest
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				t.Fatalf("decode task request: %v", err)
			}
			sawSmokePrompt = strings.Contains(raw.Prompt, rpcSmokeExpectedResponse)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"task_id":"tsk_remotesmoke","state":"done"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/tsk_remotesmoke/result":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"task_id":"tsk_remotesmoke","result":{"status":"done","command_output":{"command":"fake","exit_code":0,"stdout":"cmesh smoke ok\n","stderr":"","duration_s":1},"worker_summary_untrusted":"cmesh smoke ok","usage":{},"verification_required":true}}`))
		default:
			t.Fatalf("unexpected worker request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer worker.Close()
	host, port := splitHostPort(t, worker.URL)
	server.Config.Peers = map[string]config.PeerConfig{
		"mac-studio": {Name: "mac-studio", NodeID: "node-mac", Address: host, Port: port},
	}
	server.Policy = policy.New(server.Config)

	req := httptest.NewRequest(http.MethodPost, "/v1/peer-smoke", strings.NewReader(`{"cwd":`+strconv.Quote(root)+`,"profile":"dev","timeout_s":5}`))
	req.RemoteAddr = "100.64.0.1:12345"
	res := httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	var resp schema.PeerSmokeResponse
	if err := json.Unmarshal(res.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal response: %v", err)
	}
	if !sawSmokePrompt {
		t.Fatal("caller peer did not receive smoke prompt")
	}
	for _, name := range []string{"peer_reachable", "policy_allowed", "task_created", "result_envelope_parsed", "runner_invoked", "prompt_received", "smoke_response_verified"} {
		if !resp.Checks[name] {
			t.Fatalf("check %s = false in %+v", name, resp.Checks)
		}
	}
}

func TestCreateTaskRejectsCyclicDelegationChain(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})

	createBody := `{
		"task_id":"tsk_cycle",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{
			"origin_node_id":"mac-studio",
			"origin_session_id":"session-1",
			"delegation_chain":["mac-studio","mac-studio"],
			"hop_count":1
		}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusForbidden {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
}

func TestCreateTaskDeniesDisallowedCWDWithoutRunner(t *testing.T) {
	root := t.TempDir()
	run := &countingRunner{}
	server := newTestServer(t, root, run)
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	server.Audit = audit.NewWriter(auditPath, server.Config.Node.ID)
	disallowed := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(disallowed, 0o755); err != nil {
		t.Fatalf("MkdirAll disallowed: %v", err)
	}

	createBody := `{
		"task_id":"tsk_deniedcwd",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(disallowed) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusForbidden {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	var denied schema.CreateTaskResponse
	if err := json.Unmarshal(createRes.Body.Bytes(), &denied); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if denied.State != task.StateDenied || denied.Error == nil || denied.Error.Code != task.ErrorCWDDenied {
		t.Fatalf("denied response = %+v", denied)
	}
	if run.calls != 0 {
		t.Fatalf("runner calls = %d, want 0", run.calls)
	}
	rec, err := server.Store.GetTask(context.Background(), "tsk_deniedcwd")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.State != task.StateDenied || rec.TerminalErrorCode != task.ErrorCWDDenied {
		t.Fatalf("stored state/code = %s/%s", rec.State, rec.TerminalErrorCode)
	}
	assertAuditContains(t, auditPath, `"policy_decision":"cwd_denied"`, `"error_code":"cwd_denied"`)
}

// TestCreateTaskSmokeSelfSelectsCWD proves a smoke task (origin session ending in
// "-smoke") with an empty cwd is auto-filled by the worker with a cwd its own
// allowed_cwds accepts, so the smoke is not cwd_denied. This is what lets the
// onboarding "ready" gate pass under a conservatively-scoped allowlist, where a
// hardcoded "~" would always be rejected.
func TestCreateTaskSmokeSelfSelectsCWD(t *testing.T) {
	root := t.TempDir()
	run := &countingRunner{}
	server := newTestServer(t, root, run) // allowed_cwds = [root/**]

	createBody := `{
		"task_id":"tsk_smokeemptycwd",
		"origin_node_id":"mac-studio",
		"origin_session_id":"cmesh-wizard-smoke",
		"prompt":"Reply with exactly: cmesh smoke ok",
		"cwd":"",
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"cmesh-wizard-smoke"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)

	if createRes.Code == http.StatusForbidden {
		t.Fatalf("smoke task with empty cwd was denied (expected self-selected cwd): %s", createRes.Body.String())
	}
	rec, err := server.Store.GetTask(context.Background(), "tsk_smokeemptycwd")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.State == task.StateDenied {
		t.Fatalf("smoke task denied; cwd should have been self-selected. record=%+v", rec)
	}
	if strings.TrimSpace(rec.CWD) == "" {
		t.Fatalf("expected a self-selected cwd on the smoke record, got empty")
	}
	waitForTerminalTask(t, server, "tsk_smokeemptycwd")
	waitForTaskSecretsRemoved(t, server.Config.Node.DataDir, "tsk_smokeemptycwd")
}

// TestCreateTaskNonSmokeEmptyCWDNotSelfSelected proves the self-select is gated to
// smoke tasks: an ordinary task with an empty cwd is NOT auto-filled (its cwd stays
// empty and is handled by the normal path), so the smoke convenience can't silently
// redirect real delegated work.
func TestCreateTaskNonSmokeEmptyCWDNotSelfSelected(t *testing.T) {
	root := t.TempDir()
	run := &countingRunner{}
	server := newTestServer(t, root, run)

	createBody := `{
		"task_id":"tsk_nonsmokeemptycwd",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-real",
		"prompt":"hello",
		"cwd":"",
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-real"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)

	// An ordinary task with an empty cwd is NOT self-selected, so it fails the empty
	// cwd just as before — proving the smoke convenience is gated and can't silently
	// redirect real delegated work. (A self-selected cwd would instead let it
	// through, like the smoke case above, returning 2xx.)
	if createRes.Code >= 200 && createRes.Code < 300 {
		t.Fatalf("non-smoke empty cwd should fail, not be self-selected; status=%d body=%s", createRes.Code, createRes.Body.String())
	}
	if !strings.Contains(createRes.Body.String(), "cwd") {
		t.Fatalf("expected a cwd-related failure for non-smoke empty cwd, got %s", createRes.Body.String())
	}
}

func TestWorkerIssuedLeaseRequiredForLeasedProfile(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	server.Config.Profiles["repo-dev"] = config.ProfileConfig{
		Runner:          "fake",
		Capabilities:    []string{profiledefs.CapReadFiles, profiledefs.CapEditRepo, profiledefs.CapExecuteInRepo},
		Claims:          []string{profiledefs.CapReadFiles, profiledefs.CapEditRepo, profiledefs.CapExecuteInRepo},
		Writes:          profiledefs.WritesRepoOnly,
		Shell:           profiledefs.ShellAllow,
		RequireExplicit: true,
		RequireLease:    true,
		MaxRuntime:      config.Duration{Duration: time.Minute},
	}
	server.Policy = policy.NewWithLeaseValidator(server.Config, server.Leases)

	leaseBody := `{"profile":"repo-dev","cwd":` + strconv.Quote(root) + `,"ttl_s":1800}`
	leaseReq := httptest.NewRequest(http.MethodPost, "/v1/profile-leases", strings.NewReader(leaseBody))
	leaseReq.RemoteAddr = "100.64.0.1:12345"
	leaseRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(leaseRes, leaseReq)
	if leaseRes.Code != http.StatusCreated {
		t.Fatalf("lease status = %d, body = %s", leaseRes.Code, leaseRes.Body.String())
	}
	var lease schema.ProfileLease
	if err := json.Unmarshal(leaseRes.Body.Bytes(), &lease); err != nil {
		t.Fatalf("decode lease: %v", err)
	}
	if lease.LeaseID == "" || lease.Profile != "repo-dev" || lease.CWD == "" {
		t.Fatalf("lease = %+v", lease)
	}

	create := func(id, leaseID string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{
			"task_id":` + strconv.Quote(id) + `,
			"origin_node_id":"mac-studio",
			"origin_session_id":"session-lease",
			"prompt":"run tests",
			"cwd":` + strconv.Quote(root) + `,
			"runner":"fake",
			"profile":"repo-dev",
			"profile_context_id":` + strconv.Quote(leaseID) + `,
			"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-lease"}
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(body))
		req.RemoteAddr = "100.64.0.1:12345"
		res := httptest.NewRecorder()
		server.Handler().ServeHTTP(res, req)
		return res
	}

	fake := create("tsk_fakelease", "lease_fake")
	if fake.Code != http.StatusForbidden {
		t.Fatalf("fake lease status = %d, body = %s", fake.Code, fake.Body.String())
	}
	var fakeResp schema.CreateTaskResponse
	if err := json.Unmarshal(fake.Body.Bytes(), &fakeResp); err != nil {
		t.Fatalf("decode fake response: %v", err)
	}
	if fakeResp.Error == nil || !strings.Contains(fakeResp.Error.Detail, "was not issued by this worker") {
		t.Fatalf("fake lease error = %+v", fakeResp.Error)
	}

	ok := create("tsk_reallease", lease.LeaseID)
	if ok.Code != http.StatusAccepted {
		t.Fatalf("real lease status = %d, body = %s", ok.Code, ok.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_reallease")
}

func TestCreateTaskPassesNormalizedLeasedCWDToRunner(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "allowed-link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	run := &captureRequestRunner{requests: make(chan runner.RunRequest, 1)}
	server := newTestServer(t, root, run)
	server.Config.Profiles[profiledefs.RepoDev] = config.ProfileConfig{
		Runner:          "fake",
		Capabilities:    []string{profiledefs.CapReadFiles, profiledefs.CapEditRepo, profiledefs.CapExecuteInRepo},
		Claims:          []string{profiledefs.CapReadFiles, profiledefs.CapEditRepo, profiledefs.CapExecuteInRepo},
		Writes:          profiledefs.WritesRepoOnly,
		Shell:           profiledefs.ShellAllow,
		RequireExplicit: true,
		RequireLease:    true,
		MaxRuntime:      config.Duration{Duration: time.Minute},
	}
	server.Policy = policy.NewWithLeaseValidator(server.Config, server.Leases)

	leaseBody := `{"profile":"repo-dev","cwd":` + strconv.Quote(link) + `,"ttl_s":1800}`
	leaseReq := httptest.NewRequest(http.MethodPost, "/v1/profile-leases", strings.NewReader(leaseBody))
	leaseReq.RemoteAddr = "100.64.0.1:12345"
	leaseRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(leaseRes, leaseReq)
	if leaseRes.Code != http.StatusCreated {
		t.Fatalf("lease status = %d, body = %s", leaseRes.Code, leaseRes.Body.String())
	}
	var lease schema.ProfileLease
	if err := json.Unmarshal(leaseRes.Body.Bytes(), &lease); err != nil {
		t.Fatalf("decode lease: %v", err)
	}

	createBody := `{
		"task_id":"tsk_normalizedcwd",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-normalized",
		"prompt":"write inside the approved cwd",
		"cwd":` + strconv.Quote(link) + `,
		"runner":"fake",
		"profile":"repo-dev",
		"profile_context_id":` + strconv.Quote(lease.LeaseID) + `,
		"allow_dirty":true,
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-normalized"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}

	normalizedRoot, err := policy.NormalizeCWD(root)
	if err != nil {
		t.Fatalf("NormalizeCWD root: %v", err)
	}
	select {
	case req := <-run.requests:
		// Windows paths are case-insensitive; the runner may echo the on-disk
		// spelling rather than the normalizer's.
		sameCWD := req.CWD == normalizedRoot
		if runtime.GOOS == "windows" {
			sameCWD = strings.EqualFold(req.CWD, normalizedRoot)
		}
		if !sameCWD {
			t.Fatalf("runner cwd = %q, want normalized approved cwd %q", req.CWD, normalizedRoot)
		}
	case <-time.After(time.Second):
		t.Fatal("runner was not invoked")
	}
	waitForTerminalTask(t, server, "tsk_normalizedcwd")
}

func TestCreateTaskDeniesUnavailableProfileWithoutRunner(t *testing.T) {
	root := t.TempDir()
	run := &countingRunner{}
	server := newTestServer(t, root, run)
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	server.Audit = audit.NewWriter(auditPath, server.Config.Node.ID)

	createBody := `{
		"task_id":"tsk_deniedprofile",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"restart-test",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusForbidden {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	var denied schema.CreateTaskResponse
	if err := json.Unmarshal(createRes.Body.Bytes(), &denied); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if denied.State != task.StateDenied || denied.Error == nil || denied.Error.Code != task.ErrorProfileUnavailable {
		t.Fatalf("denied response = %+v", denied)
	}
	if run.calls != 0 {
		t.Fatalf("runner calls = %d, want 0", run.calls)
	}
	rec, err := server.Store.GetTask(context.Background(), "tsk_deniedprofile")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.State != task.StateDenied || rec.TerminalErrorCode != task.ErrorProfileUnavailable {
		t.Fatalf("stored state/code = %s/%s", rec.State, rec.TerminalErrorCode)
	}
	assertAuditContains(t, auditPath, `"policy_decision":"profile_unavailable"`, `"error_code":"profile_unavailable"`)
}

func TestTaskAccessRequiresOriginOrDirectRequester(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})

	createBody := `{
		"task_id":"tsk_taskone",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_taskone")

	server.Identity = fakeIdentity{nodeID: "node-other", nodeName: "windows-vm"}

	statusReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_taskone", nil)
	statusReq.RemoteAddr = "100.64.0.3:12345"
	statusRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(statusRes, statusReq)
	if statusRes.Code != http.StatusForbidden {
		t.Fatalf("status code = %d, body = %s", statusRes.Code, statusRes.Body.String())
	}

	resultReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_taskone/result", nil)
	resultReq.RemoteAddr = "100.64.0.3:12345"
	resultRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(resultRes, resultReq)
	if resultRes.Code != http.StatusForbidden {
		t.Fatalf("result code = %d, body = %s", resultRes.Code, resultRes.Body.String())
	}

	transcriptReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_taskone/transcript", nil)
	transcriptReq.RemoteAddr = "100.64.0.3:12345"
	transcriptRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(transcriptRes, transcriptReq)
	if transcriptRes.Code != http.StatusForbidden {
		t.Fatalf("transcript code = %d, body = %s", transcriptRes.Code, transcriptRes.Body.String())
	}

	artifactReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_taskone/artifacts/git-bundle", nil)
	artifactReq.RemoteAddr = "100.64.0.3:12345"
	artifactRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(artifactRes, artifactReq)
	if artifactRes.Code != http.StatusForbidden {
		t.Fatalf("artifact code = %d, body = %s", artifactRes.Code, artifactRes.Body.String())
	}

	messagesReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_taskone/messages", nil)
	messagesReq.RemoteAddr = "100.64.0.3:12345"
	messagesRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(messagesRes, messagesReq)
	if messagesRes.Code != http.StatusForbidden {
		t.Fatalf("messages code = %d, body = %s", messagesRes.Code, messagesRes.Body.String())
	}

	postReq := httptest.NewRequest(http.MethodPost, "/v1/tasks/tsk_taskone/messages", strings.NewReader(`{"body":"do this"}`))
	postReq.RemoteAddr = "100.64.0.3:12345"
	postRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(postRes, postReq)
	if postRes.Code != http.StatusForbidden {
		t.Fatalf("post message code = %d, body = %s", postRes.Code, postRes.Body.String())
	}

	eventsReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_taskone/events", nil)
	eventsReq.RemoteAddr = "100.64.0.3:12345"
	eventsRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(eventsRes, eventsReq)
	if eventsRes.Code != http.StatusForbidden {
		t.Fatalf("events code = %d, body = %s", eventsRes.Code, eventsRes.Body.String())
	}

	cancelReq := httptest.NewRequest(http.MethodPost, "/v1/tasks/tsk_taskone/cancel", nil)
	cancelReq.RemoteAddr = "100.64.0.3:12345"
	cancelRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(cancelRes, cancelReq)
	if cancelRes.Code != http.StatusForbidden {
		t.Fatalf("cancel code = %d, body = %s", cancelRes.Code, cancelRes.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/v1/tasks", nil)
	listReq.RemoteAddr = "100.64.0.3:12345"
	listRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(listRes, listReq)
	if listRes.Code != http.StatusOK {
		t.Fatalf("list code = %d, body = %s", listRes.Code, listRes.Body.String())
	}
	var listed struct {
		Tasks []task.Record `json:"tasks"`
	}
	if err := json.Unmarshal(listRes.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed.Tasks) != 0 {
		t.Fatalf("unauthorized peer saw tasks: %+v", listed.Tasks)
	}
}

// As soon as a task reads as terminal its final event must already be there:
// waitForTaskEvents tells pollers nothing further is coming.
func TestTerminalStateIsNeverVisibleBeforeFinalEvent(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	for i := 0; i < 20; i++ {
		id := "tsk_finalevent" + string(rune('a'+i))
		body := `{"task_id":` + strconv.Quote(id) + `,"origin_node_id":"mac-studio","origin_session_id":"session-1","prompt":"hello","cwd":` + strconv.Quote(root) + `,"runner":"fake","profile":"dev","provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}}`
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(body))
		req.RemoteAddr = "100.64.0.1:12345"
		res := httptest.NewRecorder()
		server.Handler().ServeHTTP(res, req)
		if res.Code != http.StatusAccepted {
			t.Fatalf("create status = %d, body = %s", res.Code, res.Body.String())
		}
		// Poll without sleeping so a gap between the two writes is observable.
		for deadline := time.Now().Add(15 * time.Second); ; {
			rec, err := server.Store.GetTask(context.Background(), id)
			if err == nil && rec.State.Terminal() {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("task %s did not reach terminal state", id)
			}
		}
		events, err := server.Store.ListTaskEvents(context.Background(), id, 0, 0)
		if err != nil {
			t.Fatalf("ListTaskEvents: %v", err)
		}
		if len(events) == 0 || events[len(events)-1].Event.Type != "task.completed" {
			t.Fatalf("task %s is terminal but its last event is not task.completed: %+v", id, events)
		}
	}
}

func waitForTerminalTask(t *testing.T, server *Server, taskID string) {
	t.Helper()
	// Windows CI runners routinely need more than a second to schedule the
	// dispatch goroutine; the assertion is that the task *reaches* terminal,
	// not that it does so within an arbitrary second.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := server.Store.GetTask(context.Background(), taskID)
		if err == nil && rec.State.Terminal() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec, err := server.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	t.Fatalf("task %s did not reach terminal state, got %s", taskID, rec.State)
}

func waitForTaskSecretsRemoved(t *testing.T, dataDir, taskID string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		contextPath := filepath.Join(dataDir, taskContextDirName, taskID+".json")
		mcpPath := filepath.Join(dataDir, taskMCPConfigDir, taskID+".json")
		contextGone := pathMissing(contextPath)
		mcpGone := pathMissing(mcpPath)
		tokenMatches, _ := filepath.Glob(filepath.Join(dataDir, taskTokenDirName, "*.json"))
		if contextGone && mcpGone && len(tokenMatches) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task secrets for %s were not removed from %s", taskID, dataDir)
}

func pathMissing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func splitHostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(rawURL, "http://"))
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("Atoi: %v", err)
	}
	return host, port
}

func assertAuditContains(t *testing.T, path string, values ...string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	var text string
	for time.Now().Before(deadline) {
		body, err := os.ReadFile(path)
		if err == nil {
			text = string(body)
			allFound := true
			for _, want := range values {
				if !strings.Contains(text, want) {
					allFound = false
					break
				}
			}
			if allFound {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range values {
		if !strings.Contains(text, want) {
			t.Fatalf("audit log missing %s:\n%s", want, text)
		}
	}
}

func TestSubdelegationDirectRequesterCanAccessDownstreamTask(t *testing.T) {
	rec := task.Record{
		ID:              "tsk_taskone",
		OriginNodeID:    "mac-studio",
		DelegationChain: []string{"mac-studio", "windows-vm", "homelab-vm"},
	}
	if !taskAccessibleTo(rec, tsid.Identity{NodeID: "node-win", NodeName: "windows-vm"}) {
		t.Fatal("direct subdelegation requester should access downstream task")
	}
	if taskAccessibleTo(rec, tsid.Identity{NodeID: "node-other", NodeName: "linux-vm"}) {
		t.Fatal("unrelated peer should not access downstream task")
	}
}

func TestCreateTaskRecordsAuditEvents(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	server.Audit = audit.NewWriter(auditPath, server.Config.Node.ID)

	createBody := `{
		"task_id":"tsk_audit",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_audit")
	assertAuditContains(t, auditPath, `"type":"task.dispatch.accepted"`, `"type":"task.completed"`)
}

func TestRunnerFailureStoresResultEnvelopeAndAudit(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, failingRunner{})
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	server.Audit = audit.NewWriter(auditPath, server.Config.Node.ID)

	createBody := `{
		"task_id":"tsk_runnerfail",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"simulate killed runner",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_runnerfail")
	rec, err := server.Store.GetTask(context.Background(), "tsk_runnerfail")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.State != task.StateFailed || rec.TerminalErrorCode != task.ErrorWorkerFailed {
		t.Fatalf("state/code = %s/%s, want failed/%s", rec.State, rec.TerminalErrorCode, task.ErrorWorkerFailed)
	}
	if rec.Result == nil || rec.Result.Status != task.StateFailed || rec.Result.CommandOutput.Command != "fake-runner" {
		t.Fatalf("result envelope = %+v", rec.Result)
	}
	if rec.Result.CommandOutput.ExitCode != 137 || rec.Result.CommandOutput.Stderr != "runner killed\n" {
		t.Fatalf("command output = %+v", rec.Result.CommandOutput)
	}
	resultReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/tsk_runnerfail/result", nil)
	resultReq.RemoteAddr = "100.64.0.1:12345"
	resultRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(resultRes, resultReq)
	if resultRes.Code != http.StatusOK {
		t.Fatalf("result status = %d, body = %s", resultRes.Code, resultRes.Body.String())
	}
	assertAuditContains(t, auditPath, `"type":"task.failed"`, `"error_code":"worker_failed"`)
}

func TestCreateTaskPassesTaskScopedMCPURLToRunner(t *testing.T) {
	root := t.TempDir()
	run := &captureRequestRunner{requests: make(chan runner.RunRequest, 1)}
	server := newTestServer(t, root, run)
	server.Config.Node.MCPPort = 8888

	createBody := `{
		"task_id":"tsk_mcpurl",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}

	select {
	case req := <-run.requests:
		if req.Metadata.MCPURL != "http://127.0.0.1:8888/mcp" {
			t.Fatalf("MCPURL = %q", req.Metadata.MCPURL)
		}
		if req.Metadata.TaskToken == "" || req.Env["CMESH_TASK_TOKEN"] == "" {
			t.Fatalf("task token missing from metadata/env: metadata=%q env=%q", req.Metadata.TaskToken, req.Env["CMESH_TASK_TOKEN"])
		}
	case <-time.After(time.Second):
		t.Fatal("runner was not invoked")
	}
	waitForTerminalTask(t, server, "tsk_mcpurl")
	waitForTaskSecretsRemoved(t, server.Config.Node.DataDir, "tsk_mcpurl")
}

func TestPrepareGitRejectsDirtyWorktree(t *testing.T) {
	ctx := context.Background()
	testutil.EnsureGitOnPath(t)
	root := t.TempDir()
	testutil.RunGit(t, root, "init")
	testutil.RunGit(t, root, "config", "user.name", "Test User")
	testutil.RunGit(t, root, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	testutil.RunGit(t, root, "add", "README.md")
	testutil.RunGit(t, root, "commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("WriteFile dirty: %v", err)
	}
	rec := task.Record{ID: "tsk_dirty", CWD: root, ProfileRequested: "dev"}
	_, err := prepareGit(ctx, rec, "worker", t.TempDir(), []string{"edit_repo"}, gitPreparationOptions{})
	if !errors.Is(err, errDirtyWorktree) {
		t.Fatalf("prepareGit error = %v, want errDirtyWorktree", err)
	}
}

func TestEffectiveRuntimeLimitHasDefaultCeiling(t *testing.T) {
	server := &Server{Config: &config.Config{Profiles: map[string]config.ProfileConfig{
		"dev": {Runner: "fake"},
	}}}
	if got := server.effectiveRuntimeLimit("dev", 0); got != defaultRuntimeLimit {
		t.Fatalf("default timeout = %v, want %v", got, defaultRuntimeLimit)
	}
	if got := server.effectiveRuntimeLimit("dev", int((defaultRuntimeLimit+time.Hour)/time.Second)); got != defaultRuntimeLimit {
		t.Fatalf("oversized requested timeout = %v, want %v", got, defaultRuntimeLimit)
	}
	if got := server.effectiveRuntimeLimit("dev", 30); got != 30*time.Second {
		t.Fatalf("short requested timeout = %v, want 30s", got)
	}
}

func TestTaskMCPConfigCarriesTaskTokenAndSecretsAreRemoved(t *testing.T) {
	dataDir := t.TempDir()
	metadata := runner.TaskMetadata{
		TaskID:          "tsk_taskone",
		OriginNodeID:    "origin",
		OriginSessionID: "session",
		WorkerNodeID:    "worker",
		Runner:          "fake",
		Profile:         "dev",
		DelegationChain: []string{"origin", "worker"},
		HopCount:        1,
		TaskToken:       "tsk_token",
	}
	if _, err := writeTaskContextFile(dataDir, metadata); err != nil {
		t.Fatalf("writeTaskContextFile: %v", err)
	}
	mcpPath, err := writeTaskMCPConfigFile(dataDir, 7777, metadata)
	if err != nil {
		t.Fatalf("writeTaskMCPConfigFile: %v", err)
	}
	body, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var raw struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	cmesh := raw.MCPServers["cmesh"]
	if cmesh.Type != "http" || cmesh.URL != "http://127.0.0.1:7777/mcp" {
		t.Fatalf("cmesh MCP server = %+v", cmesh)
	}
	if got := cmesh.Headers["Authorization"]; got != "Bearer tsk_token" {
		t.Fatalf("Authorization header = %q", got)
	}

	hash := task.SHA256Hex([]byte("tsk_token"))
	tokenPath := filepath.Join(dataDir, taskTokenDirName, hash+".json")
	if _, err := os.Stat(tokenPath); err != nil {
		t.Fatalf("token context missing before removal: %v", err)
	}
	if err := removeTaskSecrets(dataDir, "tsk_taskone"); err != nil {
		t.Fatalf("removeTaskSecrets: %v", err)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("token context still exists or unexpected error: %v", err)
	}
	if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
		t.Fatalf("MCP config still exists or unexpected error: %v", err)
	}
}

func newTestServer(t *testing.T, root string, run runner.Runner) *Server {
	t.Helper()
	cfg := &config.Config{
		Node: config.NodeConfig{ID: "homelab-vm", Name: "homelab-vm", MeshPort: 7778, MCPPort: 7777, DataDir: t.TempDir()},
		Policy: config.PolicyConfig{
			AllowedPeers: []string{"mac-studio"},
			AllowedCWDs:  []string{filepath.Join(root, "**")},
			HopLimit:     2,
		},
		Profiles: map[string]config.ProfileConfig{
			"dev": {Runner: "fake", Claims: []string{"read_files", "edit_repo"}, MaxRuntime: config.Duration{Duration: 10 * time.Millisecond}},
		},
		Runners: map[string]config.RunnerConfig{
			"fake": {Command: []string{"fake"}, DefaultProfile: "dev"},
		},
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "cmesh.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Fatalf("Close store: %v", err)
		}
	})
	reg := runner.NewRegistry()
	if err := reg.Register(run); err != nil {
		t.Fatalf("Register runner: %v", err)
	}
	leases := policy.NewProfileLeaseStore(cfg.Node.DataDir)
	return &Server{
		Config:   cfg,
		Store:    st,
		Audit:    audit.NewWriter(filepath.Join(t.TempDir(), "audit.jsonl"), cfg.Node.ID),
		Policy:   policy.NewWithLeaseValidator(cfg, leases),
		Leases:   leases,
		Identity: fakeIdentity{},
		Runners:  reg,
	}
}

type blockingRunner struct {
	started   chan time.Duration
	cancelled chan struct{}
}

func (r *blockingRunner) Name() string {
	return "fake"
}

func (r *blockingRunner) Manifest() runner.CapabilityManifest {
	return runner.CapabilityManifest{
		SchemaVersion: "runner_manifest.v1",
		Runner:        "fake",
		Profiles: map[string]runner.ProfileManifest{
			"dev": {Claims: []string{"read_files", "edit_repo"}, EnforcementConfidence: "high"},
		},
	}
}

func (r *blockingRunner) Check(profile string) error {
	return nil
}

func (r *blockingRunner) Run(req runner.RunRequest) (runner.Result, error) {
	r.started <- req.Timeout
	<-req.Context.Done()
	close(r.cancelled)
	return runner.Result{WorkerSummaryUntrusted: "cancelled"}, runner.E(runner.ErrCancelled, "fake runner", req.Context.Err())
}

type gateRunner struct {
	started chan string
	release chan struct{}
}

func (r *gateRunner) Name() string {
	return "fake"
}

func (r *gateRunner) Manifest() runner.CapabilityManifest {
	return runner.CapabilityManifest{
		SchemaVersion: "runner_manifest.v1",
		Runner:        "fake",
		Profiles: map[string]runner.ProfileManifest{
			"dev": {Claims: []string{"read_files", "edit_repo"}, EnforcementConfidence: "high"},
		},
	}
}

func (r *gateRunner) Check(profile string) error {
	return nil
}

func (r *gateRunner) Run(req runner.RunRequest) (runner.Result, error) {
	r.started <- req.TaskID
	select {
	case <-r.release:
		return runner.Result{WorkerSummaryUntrusted: "done"}, nil
	case <-req.Context.Done():
		return runner.Result{WorkerSummaryUntrusted: "cancelled"}, runner.E(runner.ErrCancelled, "fake runner", req.Context.Err())
	}
}

type immediateRunner struct{}

func (immediateRunner) Name() string {
	return "fake"
}

func (immediateRunner) Manifest() runner.CapabilityManifest {
	return runner.CapabilityManifest{
		SchemaVersion: "runner_manifest.v1",
		Runner:        "fake",
		Profiles: map[string]runner.ProfileManifest{
			"dev": {Claims: []string{"read_files", "edit_repo"}, EnforcementConfidence: "high"},
		},
	}
}

func (immediateRunner) Check(profile string) error {
	return nil
}

func (immediateRunner) Run(req runner.RunRequest) (runner.Result, error) {
	return runner.Result{WorkerSummaryUntrusted: "done"}, nil
}

type countingRunner struct {
	calls int
}

func (r *countingRunner) Name() string {
	return "fake"
}

func (r *countingRunner) Manifest() runner.CapabilityManifest {
	return runner.CapabilityManifest{
		SchemaVersion: "runner_manifest.v1",
		Runner:        "fake",
		Profiles: map[string]runner.ProfileManifest{
			"dev": {Claims: []string{"read_files", "edit_repo"}, EnforcementConfidence: "high"},
		},
	}
}

func (r *countingRunner) Check(profile string) error {
	return nil
}

func (r *countingRunner) Run(req runner.RunRequest) (runner.Result, error) {
	r.calls++
	return runner.Result{WorkerSummaryUntrusted: "done"}, nil
}

type captureRequestRunner struct {
	requests chan runner.RunRequest
}

func (r *captureRequestRunner) Name() string {
	return "fake"
}

func (r *captureRequestRunner) Manifest() runner.CapabilityManifest {
	return runner.CapabilityManifest{
		SchemaVersion: "runner_manifest.v1",
		Runner:        "fake",
		Profiles: map[string]runner.ProfileManifest{
			"dev": {Claims: []string{"read_files", "edit_repo"}, EnforcementConfidence: "high"},
		},
	}
}

func (r *captureRequestRunner) Check(profile string) error {
	return nil
}

func (r *captureRequestRunner) Run(req runner.RunRequest) (runner.Result, error) {
	r.requests <- req
	return runner.Result{WorkerSummaryUntrusted: "done"}, nil
}

type failingRunner struct{}

func (failingRunner) Name() string {
	return "fake"
}

func (failingRunner) Manifest() runner.CapabilityManifest {
	return runner.CapabilityManifest{
		SchemaVersion: "runner_manifest.v1",
		Runner:        "fake",
		Profiles: map[string]runner.ProfileManifest{
			"dev": {Claims: []string{"read_files", "edit_repo"}, EnforcementConfidence: "high"},
		},
	}
}

func (failingRunner) Check(profile string) error {
	return nil
}

func (failingRunner) Run(req runner.RunRequest) (runner.Result, error) {
	return runner.Result{
		WorkerSummaryUntrusted: "runner failed",
		CommandOutput: runner.CommandOutput{
			Command:   "fake-runner",
			ExitCode:  137,
			Stdout:    "started\n",
			Stderr:    "runner killed\n",
			DurationS: 1,
		},
	}, runner.E(runner.ErrWorkerFailed, "fake runner", errors.New("runner killed"))
}

type fakeIdentity struct {
	nodeID   string
	nodeName string
}

func (fakeIdentity) Status(context.Context) (tsid.Status, error) {
	return tsid.Status{TailscaleIPs: []string{"100.64.0.2"}}, nil
}

func (f fakeIdentity) WhoIs(context.Context, string) (tsid.Identity, error) {
	nodeID := f.nodeID
	if nodeID == "" {
		nodeID = "node-mac"
	}
	nodeName := f.nodeName
	if nodeName == "" {
		nodeName = "mac-studio"
	}
	return tsid.Identity{NodeID: nodeID, NodeName: nodeName}, nil
}

func (fakeIdentity) Self(context.Context) (tsid.Identity, error) {
	return tsid.Identity{NodeID: "node-worker", NodeName: "homelab-vm"}, nil
}

// The profile a task record says was requested must match what policy resolves
// for an unspecified request. If they diverge, the record claims the caller
// asked for one profile while the worker enforced another -- and prepareGit
// builds the branch slug from ProfileRequested, so the divergence reaches the
// git history. This previously recorded the legacy high-risk "dev".
func TestDefaultRequestedProfileMatchesPolicyFallback(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{
		Node: config.NodeConfig{ID: "homelab-vm", Name: "homelab-vm"},
		Policy: config.PolicyConfig{
			AllowedPeers: []string{"mac-studio"},
			AllowedCWDs:  []string{filepath.Join(root, "**")},
			HopLimit:     2,
		},
		Profiles: map[string]config.ProfileConfig{
			profiledefs.Query: {
				Runner:       profiledefs.RunnerProbe,
				Capabilities: []string{profiledefs.CapDiskInfo},
				Writes:       profiledefs.WritesDeny,
				Shell:        profiledefs.ShellDeny,
			},
		},
		Runners: map[string]config.RunnerConfig{
			profiledefs.RunnerProbe: {Command: []string{"builtin"}, DefaultProfile: profiledefs.Query},
		},
	}
	decision := policy.New(cfg).CheckInbound(policy.TaskIntent{PeerName: "mac-studio", CWD: root})
	if !decision.Allowed {
		t.Fatalf("expected allowed decision: %+v", decision)
	}
	if got := defaultRequestedProfile(); got != decision.EffectiveProfile {
		t.Fatalf("defaultRequestedProfile() = %q but policy resolved %q", got, decision.EffectiveProfile)
	}
}

// The events endpoint serves recorded progress incrementally to the task's
// owner, and enforces the schema-version header in its own right rather than
// relying on any caller having checked it.
func TestTaskEventsPagesForOwnerAndEnforcesSchema(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})

	createBody := `{
		"task_id":"tsk_events",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_events")

	get := func(path string, schemaVersion string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "100.64.0.1:12345"
		if schemaVersion != "" {
			req.Header.Set("Cmesh-Schema-Version", schemaVersion)
		}
		res := httptest.NewRecorder()
		server.Handler().ServeHTTP(res, req)
		return res
	}

	res := get("/v1/tasks/tsk_events/events", "")
	if res.Code != http.StatusOK {
		t.Fatalf("events code = %d, body = %s", res.Code, res.Body.String())
	}
	var first schema.TaskEventsResponse
	if err := json.Unmarshal(res.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if len(first.Events) == 0 {
		t.Fatal("expected the dispatch event to be recorded")
	}
	if first.NextSeq != first.Events[len(first.Events)-1].Seq {
		t.Fatalf("next_seq = %d, want the last event's seq %d", first.NextSeq, first.Events[len(first.Events)-1].Seq)
	}
	for _, event := range first.Events {
		if event.TaskID != "tsk_events" {
			t.Fatalf("event from another task leaked: %+v", event)
		}
	}

	// Resuming from the cursor returns nothing further for a terminal task.
	res = get("/v1/tasks/tsk_events/events?after="+strconv.FormatInt(first.NextSeq, 10), "")
	if res.Code != http.StatusOK {
		t.Fatalf("resumed events code = %d, body = %s", res.Code, res.Body.String())
	}
	var resumed schema.TaskEventsResponse
	if err := json.Unmarshal(res.Body.Bytes(), &resumed); err != nil {
		t.Fatalf("decode resumed events: %v", err)
	}
	if len(resumed.Events) != 0 {
		t.Fatalf("resuming from the latest cursor returned %d events, want 0", len(resumed.Events))
	}

	// has_more must mean "the page was truncated", not "the page was full": a
	// page that exactly drains the tail has nothing more behind it.
	// The terminal state and the final audit event are written in separate
	// transactions, so wait for the stream to stop growing before measuring
	// pagination semantics.
	total := len(first.Events)
	for i := 0; i < 200; i++ {
		r := get("/v1/tasks/tsk_events/events?limit=500", "")
		var probe schema.TaskEventsResponse
		if err := json.Unmarshal(r.Body.Bytes(), &probe); err != nil {
			t.Fatalf("decode event probe: %v", err)
		}
		if len(probe.Events) == total {
			break
		}
		total = len(probe.Events)
		time.Sleep(10 * time.Millisecond)
	}
	exact := get("/v1/tasks/tsk_events/events?limit="+strconv.Itoa(total), "")
	if exact.Code != http.StatusOK {
		t.Fatalf("exact-page code = %d, body = %s", exact.Code, exact.Body.String())
	}
	var drained schema.TaskEventsResponse
	if err := json.Unmarshal(exact.Body.Bytes(), &drained); err != nil {
		t.Fatalf("decode exact page: %v", err)
	}
	if drained.HasMore {
		t.Fatalf("page that exactly drained %d events reported has_more", len(drained.Events))
	}
	if len(first.Events) > 1 {
		truncated := get("/v1/tasks/tsk_events/events?limit=1", "")
		var page schema.TaskEventsResponse
		if err := json.Unmarshal(truncated.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode truncated page: %v", err)
		}
		if len(page.Events) != 1 {
			t.Fatalf("limit=1 returned %d events", len(page.Events))
		}
		if !page.HasMore {
			t.Fatal("genuinely truncated page did not report has_more")
		}
	}

	// The response projects the audit record rather than passing it through:
	// error_detail and the free-form extra map stay in this node's own audit
	// log, which is the artifact for investigating this machine.
	if err := server.Store.RecordAuditEvent(context.Background(), audit.Event{
		EventID:     "evt_detail",
		Type:        "task.failed",
		TaskID:      "tsk_events",
		NodeID:      "homelab-vm",
		Timestamp:   time.Now().UTC(),
		Runner:      "fake",
		Profile:     "dev",
		ErrorCode:   "worker_failed",
		ErrorDetail: "/Users/secret/path exploded",
		Extra:       map[string]any{"local_only": "/var/lib/private"},
	}); err != nil {
		t.Fatalf("RecordAuditEvent: %v", err)
	}
	res = get("/v1/tasks/tsk_events/events", "")
	if res.Code != http.StatusOK {
		t.Fatalf("events after detail code = %d", res.Code)
	}
	body := res.Body.String()
	for _, leaked := range []string{"/Users/secret/path exploded", "/var/lib/private", "error_detail", "extra"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("worker-local audit detail %q crossed the mesh:\n%s", leaked, body)
		}
	}
	var withDetail schema.TaskEventsResponse
	if err := json.Unmarshal(res.Body.Bytes(), &withDetail); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	var sawFailure bool
	for _, event := range withDetail.Events {
		if event.EventID == "evt_detail" {
			sawFailure = true
			if event.ErrorCode != "worker_failed" || event.Runner != "fake" || event.Profile != "dev" {
				t.Fatalf("projected event dropped fields the origin needs: %+v", event)
			}
		}
	}
	if !sawFailure {
		t.Fatal("the failure event should still be reported, minus the local detail")
	}

	// A mismatched schema version is rejected here, not merely upstream.
	if res := get("/v1/tasks/tsk_events/events", "v999"); res.Code != http.StatusBadRequest {
		t.Fatalf("mismatched schema code = %d, want 400: %s", res.Code, res.Body.String())
	}

	// A malformed cursor is a clear error rather than a silent reset to zero.
	if res := get("/v1/tasks/tsk_events/events?after=abc", ""); res.Code != http.StatusBadRequest {
		t.Fatalf("bad cursor code = %d, want 400: %s", res.Code, res.Body.String())
	}
}

// A peer repair reloads the policy engine the daemon shares with this server.
// Peer lookups must follow that reload, not the startup Config, or the repair
// reports the new trust as active while peer smoke keeps using the old data.
// Profiles must not follow it: the runner registry is built from the startup
// profiles, so a profile added or changed on disk stays inactive until restart.
func TestServerFollowsReloadForPeersOnly(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	startup := server.Config

	reloaded := *startup
	reloaded.Peers = map[string]config.PeerConfig{
		"mac-studio": {Name: "mac-studio", NodeID: "mac-studio", Address: "100.64.0.1"},
	}
	reloaded.Profiles = map[string]config.ProfileConfig{}
	for name, prof := range startup.Profiles {
		reloaded.Profiles[name] = prof
	}
	reloaded.Profiles["repo-dev"] = config.ProfileConfig{
		Runner:          "fake",
		Capabilities:    []string{profiledefs.CapReadFiles, profiledefs.CapEditRepo, profiledefs.CapExecuteInRepo},
		Writes:          profiledefs.WritesRepoOnly,
		Shell:           profiledefs.ShellAllow,
		RequireExplicit: true,
		RequireLease:    true,
	}
	held := server.Policy.Reload(&reloaded)
	if len(held) != 1 || held[0] != "profiles" {
		t.Fatalf("reload should report the held-back profiles section, got %v", held)
	}

	identity := tsid.Identity{NodeID: "mac-studio", NodeName: "mac-studio"}
	if _, _, ok := peerForIdentity(server.liveConfig(), identity); !ok {
		t.Fatal("peer lookup must see the peer added by the reload")
	}

	leaseBody := `{"profile":"repo-dev","cwd":` + strconv.Quote(root) + `,"ttl_s":1800}`
	req := httptest.NewRequest(http.MethodPost, "/v1/profile-leases", strings.NewReader(leaseBody))
	req.RemoteAddr = "100.64.0.1:12345"
	res := httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code == http.StatusCreated || !strings.Contains(res.Body.String(), "not configured") {
		t.Fatalf("a profile added by reload must stay inactive until restart: status = %d, body = %s", res.Code, res.Body.String())
	}
}

// The runner semaphore carries the count of running and queued tasks. A reload
// that changes a runner's concurrency must not resize it: replacing the channel
// dropped that accounting and let more tasks start than either limit allows.
func TestRunnerConcurrencyIgnoresReload(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	server.Config.Runners["fake"] = config.RunnerConfig{Command: []string{"fake"}, DefaultProfile: "dev", Concurrency: 1}

	release, err := server.acquireRunner(context.Background(), "fake")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer release()

	reloaded := *server.Config
	reloaded.Runners = map[string]config.RunnerConfig{
		"fake": {Command: []string{"fake"}, DefaultProfile: "dev", Concurrency: 2},
	}
	server.Policy.Reload(&reloaded)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if second, err := server.acquireRunner(ctx, "fake"); err == nil {
		second()
		t.Fatal("a second task started while the first held the only slot")
	}
}

// /v1/hello stays unauthenticated for onboarding, but must not answer a
// non-tailnet source: an explicit LAN bind would otherwise advertise node,
// runner, and profile names.
func TestHelloRequiresTailnetSource(t *testing.T) {
	server := newTestServer(t, t.TempDir(), &blockingRunner{})
	for _, tc := range []struct {
		addr string
		code int
	}{
		{"192.0.2.10:5555", http.StatusForbidden},
		{"127.0.0.1:5555", http.StatusForbidden},
		{"100.64.0.7:5555", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/hello", nil)
		req.RemoteAddr = tc.addr
		res := httptest.NewRecorder()
		server.Handler().ServeHTTP(res, req)
		if res.Code != tc.code {
			t.Errorf("hello from %s = %d, want %d (%s)", tc.addr, res.Code, tc.code, res.Body.String())
		}
	}
}

// A follow-up reuses the referenced task's worktree and session. A peer that is
// refused a read of that task must be refused the follow-up too, or it can read
// another peer's uncommitted work through the returned diff/bundle.
func TestFollowupRejectsTaskOwnedByAnotherPeer(t *testing.T) {
	root := t.TempDir()
	run := &countingRunner{}
	server := newTestServer(t, root, run)

	createBody := `{
		"task_id":"tsk_victim",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	createReq.RemoteAddr = "100.64.0.1:12345"
	createRes := httptest.NewRecorder()
	server.Handler().ServeHTTP(createRes, createReq)
	if createRes.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", createRes.Code, createRes.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_victim")
	before := run.calls

	server.Identity = fakeIdentity{nodeID: "node-win", nodeName: "windows-vm"}
	server.Config.Policy.AllowedPeers = append(server.Config.Policy.AllowedPeers, "windows-vm")
	server.Policy = policy.New(server.Config)

	followupBody := `{
		"task_id":"tsk_attacker",
		"origin_node_id":"windows-vm",
		"origin_session_id":"session-attacker",
		"prompt":"continue",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"followup_task_id":"tsk_victim",
		"provenance":{"origin_node_id":"windows-vm","origin_session_id":"session-attacker"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(followupBody))
	req.RemoteAddr = "100.64.0.3:12345"
	res := httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Fatalf("cross-peer followup = %d, want 403 (%s)", res.Code, res.Body.String())
	}
	time.Sleep(50 * time.Millisecond)
	if run.calls != before {
		t.Fatalf("runner ran for a denied follow-up (%d -> %d)", before, run.calls)
	}

	// A resume id that is not bound to an accessible follow-up is refused too.
	resumeBody := `{
		"task_id":"tsk_attacker2",
		"origin_node_id":"windows-vm",
		"origin_session_id":"session-attacker",
		"prompt":"continue",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"resume_session_id":"11111111-2222-3333-4444-555555555555",
		"provenance":{"origin_node_id":"windows-vm","origin_session_id":"session-attacker"}
	}`
	req = httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(resumeBody))
	req.RemoteAddr = "100.64.0.3:12345"
	res = httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Fatalf("unowned resume_session_id = %d, want 403 (%s)", res.Code, res.Body.String())
	}
}

func TestFollowupAllowsOriginOwner(t *testing.T) {
	root := t.TempDir()
	server := newTestServer(t, root, immediateRunner{})
	createBody := `{
		"task_id":"tsk_victim",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"hello",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(createBody))
	req.RemoteAddr = "100.64.0.1:12345"
	res := httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", res.Code, res.Body.String())
	}
	waitForTerminalTask(t, server, "tsk_victim")

	followupBody := `{
		"task_id":"tsk_followup",
		"origin_node_id":"mac-studio",
		"origin_session_id":"session-1",
		"prompt":"continue",
		"cwd":` + strconv.Quote(root) + `,
		"runner":"fake",
		"profile":"dev",
		"followup_task_id":"tsk_victim",
		"provenance":{"origin_node_id":"mac-studio","origin_session_id":"session-1"}
	}`
	req = httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(followupBody))
	req.RemoteAddr = "100.64.0.1:12345"
	res = httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusAccepted {
		t.Fatalf("owner followup = %d, want 202 (%s)", res.Code, res.Body.String())
	}
}
