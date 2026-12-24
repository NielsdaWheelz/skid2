package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/server"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/NielsdaWheelz/skid2/internal/worker"
	"github.com/google/uuid"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "skid-e2e-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(dir)) })
	return dir
}

type stack struct {
	rpc.SkidServiceClient
	url, cache string
}

// Probe publishes model availability and usage together in v8. A real
// reconnect requests the second reading without waiting for the five-minute sweep.
func signoutProxy(t *testing.T, next http.Handler, home string) http.Handler {
	first, drop := context.WithCancel(t.Context())
	t.Cleanup(drop)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sign-out" && r.Method == http.MethodPost {
			if err := os.WriteFile(filepath.Join(home, "signout"), nil, 0600); err != nil {
				t.Error(err)
			}
			drop()
			return
		}
		if r.URL.Path == rpc.WorkerServiceOpenProcedure && first.Err() == nil {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(first, cancel)()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

func newStack(t *testing.T, profiles []driver.Profile, hook func(http.Handler) http.Handler) *stack {
	s := serveStack(t, profiles, hook, server.Config{})
	s.waitProfiles(t, "host", len(profiles))
	return s
}

func openHub(t *testing.T) *hub.Hub {
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.sqlite"))
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	return hub.New(db)
}

func serveStack(t *testing.T, profiles []driver.Profile, hook func(http.Handler) http.Handler, cfg server.Config, extra ...net.Listener) *stack {
	t.Helper()
	h := openHub(t)
	sock := filepath.Join(tempDir(t), "hub.sock")
	ln, err := net.Listen("unix", sock)
	check(t, err)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, h, cfg, nil, append(extra, ln)...) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})

	upstream := server.UnixTransport(sock)
	t.Cleanup(upstream.CloseIdleConnections)
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "unix"})
	proxy.Transport = upstream
	var handler http.Handler = proxy
	if hook != nil {
		handler = hook(handler)
	}
	s := frontStack(t, handler)
	s.addWorker(t, "host", profiles)
	return s
}

func frontStack(t *testing.T, handler http.Handler) *stack {
	front := httptest.NewUnstartedServer(handler)
	front.Config.Protocols = new(http.Protocols)
	front.Config.Protocols.SetHTTP1(true)
	front.Config.Protocols.SetUnencryptedHTTP2(true)
	front.Start()
	t.Cleanup(front.Close)
	return &stack{rpc.NewSkidServiceClient(front.Client(), front.URL), front.URL, t.TempDir()}
}

func (s *stack) addWorker(t *testing.T, host string, profiles []driver.Profile) {
	t.Helper()
	cache := s.cache
	if host != "host" {
		cache = t.TempDir()
	}
	// Commands use h2c, while the client exercises HTTP/1.1.
	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(tr.CloseIdleConnections)
	client := rpc.NewWorkerServiceClient(&http.Client{Transport: tr}, s.url)
	done := make(chan error, 1)
	binary, err := os.Executable()
	check(t, err)
	control := driver.ControlEndpoint{Binary: binary, HubURL: s.url}
	go func() { done <- worker.Run(t.Context(), client, host, cache, profiles, control) }()
	t.Cleanup(func() {
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
}

func (s *stack) waitProfiles(t *testing.T, host string, count int) {
	t.Helper()
	eventually(t, func() bool {
		for _, h := range snapshot(t, s).Hosts {
			if h.HostId == host && h.Online && len(h.Profiles) == count {
				return !slices.ContainsFunc(h.Profiles, func(p *pb.ProfileInfo) bool { return len(p.Models) == 0 && p.UnavailableReason == "" })
			}
		}
		return false
	})
}

type state struct {
	Hosts    []*pb.HostInfo
	Sessions []*pb.Session
	Accounts []*pb.UsageAccount
}

func snapshot(t *testing.T, c rpc.SkidServiceClient) state {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, err := c.Watch(ctx, connect.NewRequest(&pb.WatchRequest{EndedLimit: 200}))
	check(t, err)
	defer func() { _ = w.Close() }()
	var x state
	for w.Receive() {
		m := w.Msg()
		switch {
		case m.GetHostUpdated() != nil:
			x.Hosts = append(x.Hosts, m.GetHostUpdated())
		case m.GetUsageUpdated() != nil:
			x.Accounts = append(x.Accounts, m.GetUsageUpdated())
		case m.GetSessionUpsert() != nil:
			x.Sessions = append(x.Sessions, m.GetSessionUpsert())
		case m.GetSnapshotReady() != nil:
			cancel()
			slices.SortFunc(x.Accounts, func(a, b *pb.UsageAccount) int { return strings.Compare(a.ProfileKey, b.ProfileKey) })
			return x
		}
	}
	t.Fatal("incomplete snapshot", w.Err())
	return state{}
}

func session(t *testing.T, c rpc.SkidServiceClient, id string) *pb.Session {
	t.Helper()
	r, err := c.Lookup(t.Context(), connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_SessionId{SessionId: id}}))
	check(t, err)
	return r.Msg.Session
}
func events(t *testing.T, c rpc.SkidServiceClient, id string) []*pb.SessionEvent {
	t.Helper()
	r, err := c.History(t.Context(), connect.NewRequest(&pb.HistoryRequest{SessionId: id, Limit: 500}))
	check(t, err)
	return r.Msg.Events
}
func pendingQuestions(t *testing.T, s *stack, id string) []*pb.Interaction {
	t.Helper()
	var pending []*pb.Interaction
	for _, e := range events(t, s, id) {
		if i := e.GetInteractionOpened(); i != nil {
			pending = append(pending, i)
		}
		if x := e.GetInteractionResolved(); x != nil {
			pending = slices.DeleteFunc(pending, func(i *pb.Interaction) bool { return x.ProviderRequestId == i.ProviderRequestId })
		}
	}
	return pending
}
func outcome(t *testing.T, c rpc.SkidServiceClient, sub string) *pb.Outcome {
	t.Helper()
	r, err := c.Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{SubmissionIds: []string{sub}}))
	check(t, err)
	return r.Msg.Outcomes[0]
}
func takenTurn(t *testing.T, c rpc.SkidServiceClient, id, sub string) string {
	t.Helper()
	var turn string
	eventually(t, func() bool {
		for _, e := range events(t, c, id) {
			if e.GetMessage().GetInputId() == sub {
				turn = e.TurnId
				return true
			}
		}
		if o := outcome(t, c, sub); o.SubmissionState == pb.SubmissionState_SUBMISSION_STATE_REFUSED {
			t.Fatal(o)
		}
		return false
	})
	if o := outcome(t, c, sub); o.SubmissionState != pb.SubmissionState_SUBMISSION_STATE_TAKEN || o.SessionId != id || turn == "" {
		t.Fatal(o, turn)
	}
	return turn
}
func birth(profile, cwd, prompt, model, effort string) *pb.SubmitRequest {
	return &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: prompt, Model: model, Effort: &effort, Target: &pb.SubmitRequest_New{New: &pb.NewSession{HostId: "host", ProfileKey: profile, Cwd: cwd}}}
}
func followup(id, text string) *pb.SubmitRequest {
	return &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: text, Target: &pb.SubmitRequest_Session{Session: id}}
}
func submit(t *testing.T, c rpc.SkidServiceClient, q *pb.SubmitRequest) string {
	t.Helper()
	r, err := c.Submit(t.Context(), connect.NewRequest(q))
	check(t, err)
	if r.Msg.SubmissionId != q.SubmissionId || r.Msg.SubmissionState != pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED || r.Msg.Session.UnconfirmedSubmissionId != q.SubmissionId || r.Msg.Session.Lifecycle != pb.Lifecycle_LIFECYCLE_ACTIVE {
		t.Fatal(r.Msg)
	}
	return r.Msg.Session.SessionId
}
func closeSession(t *testing.T, c rpc.SkidServiceClient, id string) {
	t.Helper()
	_, err := c.Close(t.Context(), connect.NewRequest(&pb.CloseRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, c, id).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED })
}
func sendTurn(t *testing.T, s *stack, id, text, model string, effort *string) string {
	t.Helper()
	q := followup(id, text)
	q.Model, q.Effort = model, effort
	submit(t, s, q)
	return takenTurn(t, s, id, q.SubmissionId)
}

type replayConfig struct {
	Models    string   `json:"models"`
	Quota     string   `json:"quota"`
	Sessions  []string `json:"sessions"`
	FaultMode string   `json:"fault_mode"`
}

type spawn struct {
	Argv []string          `json:"argv"`
	CWD  string            `json:"cwd"`
	Env  map[string]string `json:"env"`
}

const scrubbed = "SKID_SESSION_TOKEN OPENAI_API_KEY OPENAI_BASE_URL OPENAI_ORG_ID OPENAI_PROJECT_ID CODEX_ACCESS_TOKEN CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY " +
	"AGY_ADC_AUTH GOOGLE_APPLICATION_CREDENTIALS GOOGLE_GENAI_USE_VERTEXAI GOOGLE_GENAI_USE_ENTERPRISE GOOGLE_GEMINI_BASE_URL " +
	"ANTHROPIC_PROFILE ANTHROPIC_FEDERATION_RULE_ID CLAUDE_CODE_OAUTH_TOKEN CLAUDE_CODE_USE_BEDROCK CLAUDE_CODE_USE_VERTEX " +
	"CLAUDE_CODE_USE_FOUNDRY CLAUDE_CODE_USE_MANTLE CLAUDE_CODE_USE_GOOGLE_CLOUD ANTHROPIC_BASE_URL ANTHROPIC_CUSTOM_HEADERS"

func replayEnv(t *testing.T) {
	t.Helper()
	for _, key := range strings.Fields(scrubbed + " CLAUDECODE SKID_SESSION_ID SKID_HUB_URL") {
		t.Setenv(key, "inherited")
	}
	t.Setenv("STRIPE_API_KEY", "retained")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
}

func profile(t *testing.T, provider string, sessions ...string) driver.Profile {
	return configuredProfile(t, provider, "", "", "", sessions...)
}

func configuredProfile(t *testing.T, provider, models, quota, faultMode string, sessions ...string) driver.Profile {
	t.Helper()
	home := t.TempDir()
	exe, err := os.Executable()
	check(t, err)
	p := driver.Profile{Key: provider, Label: provider, Provider: pb.Provider(pb.Provider_value["PROVIDER_"+strings.ToUpper(provider)]), Home: home, Binary: filepath.Join(home, "skid-replay")}
	check(t, os.Symlink(exe, p.Binary))
	root, err := filepath.Abs(filepath.Join("..", "testdata", "transcripts", provider))
	check(t, err)
	file := func(name string) string { return filepath.Join(root, name+".jsonl") }
	cfg := replayConfig{FaultMode: faultMode}
	if provider == "claude" {
		cfg.Models = file(cmp.Or(models, "probe"))
	} else {
		cfg.Models, cfg.Quota = file(cmp.Or(models, "models")), file(cmp.Or(quota, "quota"))
	}
	for _, name := range sessions {
		cfg.Sessions = append(cfg.Sessions, file(name))
	}
	data, err := json.Marshal(cfg)
	check(t, err)
	check(t, os.WriteFile(filepath.Join(home, "replay.json"), data, 0600))
	t.Cleanup(func() {
		if data, err := os.ReadFile(filepath.Join(home, "replay.err")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("replay %s: %s (%v)", provider, data, err)
		}
		requireDone := func(marker, path string) {
			if _, err := os.Stat(filepath.Join(home, marker)); err != nil && transcript(path)[0]["expect_kill"] != true {
				t.Errorf("incomplete %s replay: %v", path, err)
			}
		}
		probes, err := filepath.Glob(filepath.Join(home, "probe-claim-*"))
		check(t, err)
		if len(probes) == 0 {
			t.Errorf("no probe executed for %s", provider)
		}
		for i := range probes {
			raw, err := os.ReadFile(filepath.Join(home, fmt.Sprintf("probe-claim-%d", i)))
			check(t, err)
			requireDone(fmt.Sprintf("probe-done-%d", i), cmp.Or(string(raw), cfg.Models))
		}
		claims, err := filepath.Glob(filepath.Join(home, "claim-*"))
		check(t, err)
		for i := range claims {
			requireDone(fmt.Sprintf("done-%d", i), cfg.Sessions[min(i, len(cfg.Sessions)-1)])
		}
		for _, run := range spawns(t, p) {
			for _, key := range strings.Fields(scrubbed) {
				if _, ok := run.Env[key]; ok {
					t.Errorf("leaked %s", key)
				}
			}
			key := map[string]string{"codex": "CODEX_HOME", "claude": "CLAUDE_CONFIG_DIR", "agy": "HOME"}[provider]
			id, hub := run.Env["SKID_SESSION_ID"], run.Env["SKID_HUB_URL"]
			if (id == "") != (hub == "") || hub == "inherited" {
				t.Errorf("bad control environment: %v", run.Env)
			}
			_, claudeCode := run.Env["CLAUDECODE"]
			if run.Env[key] != home || run.Env["STRIPE_API_KEY"] != "retained" || provider == "claude" && claudeCode ||
				provider == "agy" && (run.Env["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" || run.Env["BROWSER"] != "/usr/bin/false") {
				t.Errorf("bad %s environment: %v", provider, run.Env)
			}
			if id == "" {
				cwd, err := filepath.EvalSymlinks(os.TempDir())
				check(t, err)
				if run.CWD != cwd {
					t.Errorf("probe cwd %q want %q", run.CWD, cwd)
				}
			} else if uid, err := uuid.Parse(id); err != nil || uid.Version() != 7 || !filepath.IsAbs(run.CWD) {
				t.Errorf("bad session launch: %+v", run)
			}
			verifyArgs(t, provider, home, run.Argv, id, hub, exe)
		}
	})
	return p
}

func verifyArgs(t *testing.T, provider, home string, args []string, session, hub, binary string) {
	t.Helper()
	live := session != ""
	var want []string
	switch provider {
	case "codex":
		want = strings.Fields("app-server --listen stdio://")
	case "agy":
		switch {
		case live:
			want = append(strings.Fields("acp --stdio --dangerously-skip-permissions --include-default-customizations=false --gemini-dir"), filepath.Join(home, ".gemini"), "--app-data-dir", "antigravity-cli")
		case args[0] == "models":
			want = []string{"models"}
		default:
			want = []string{"usage", "--json"}
		}
	case "claude":
		want = strings.Fields("--print --input-format stream-json --output-format stream-json --verbose")
		if live {
			want = append(want, strings.Fields("--include-partial-messages --replay-user-messages --permission-mode bypassPermissions --allow-dangerously-skip-permissions --permission-prompt-tool stdio")...)
			flag, id, _ := strings.Cut(args[len(want)], "=")
			native, err := uuid.Parse(id)
			if (flag != "--resume" && flag != "--session-id") || err != nil || native.Version() != 4 {
				t.Errorf("bad claude identity: %v", args)
			}
			if socket, ok := strings.CutPrefix(hub, "unix://"); ok {
				binary = filepath.Join(filepath.Dir(socket), "skid")
			}
			skid := object{"command": binary, "args": []string{"mcp", "-hub", hub, "-parent", session}}
			config, err := json.Marshal(object{"mcpServers": object{"skid": skid}})
			check(t, err)
			want = append(want, args[len(want)], "--mcp-config", string(config))
			for _, key := range []string{"--model", "--effort"} {
				if len(args) > len(want) && args[len(want)] == key {
					want = append(want, key, args[len(want)+1])
				}
			}
		} else {
			want = append(want, "--no-session-persistence")
		}
	}
	if !slices.Equal(args, want) {
		t.Errorf("argv %q want %q", args, want)
	}
}

func spawns(t *testing.T, p driver.Profile) []spawn {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(p.Home, "spawns.jsonl"))
	check(t, err)
	var all []spawn
	for line := range strings.Lines(string(data)) {
		var run spawn
		check(t, json.Unmarshal([]byte(line), &run))
		all = append(all, run)
	}
	return all
}
