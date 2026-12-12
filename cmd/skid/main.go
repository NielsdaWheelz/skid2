package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

type profileConfig struct{ Key, Label, Provider, Home, Binary string }
type settings struct {
	server.Config
	DB, Unix, Listen, Hub string
	Host                  string `json:"host_id"`
	CacheDir              string `json:"cache_dir"`
	Profiles              []profileConfig
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func endpoint(socket, url, token string) (*http.Client, string) {
	h1 := new(http.Transport)
	if path, ok := strings.CutPrefix(url, "unix://"); ok || socket != "" {
		h1, url = server.UnixTransport(cmp.Or(socket, path)), "http://unix"
	}
	h2 := h1.Clone()
	h2.Protocols = new(http.Protocols)
	h2.Protocols.SetUnencryptedHTTP2(true)
	h2.Protocols.SetHTTP2(true)
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if token != "" {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if r.Header.Get("Upgrade") != "" || r.URL.Path == "/mcp" {
			return h1.RoundTrip(r)
		}
		return h2.RoundTrip(r)
	})}, strings.TrimRight(url, "/")
}

func serve(ctx context.Context, c settings) (err error) {
	syscall.Umask(0077)
	parent := filepath.Dir(c.Unix)
	need(os.MkdirAll(parent, 0700))
	dir := needVal(os.Open(parent))
	defer func() { _ = dir.Close() }()
	need(syscall.Flock(int(dir.Fd()), syscall.LOCK_EX))
	if info, se := os.Lstat(c.Unix); se == nil && info.Mode().Type() == os.ModeSocket {
		if conn, de := net.DialTimeout("unix", c.Unix, time.Second); de == nil {
			_ = conn.Close()
		} else if errors.Is(de, syscall.ECONNREFUSED) {
			need(os.Remove(c.Unix))
		}
	}
	listeners := []net.Listener{needVal(net.Listen("unix", c.Unix))}
	started := false
	defer func() {
		if !started {
			for _, ln := range listeners {
				_ = ln.Close()
			}
		}
	}()
	need(os.Chmod(c.Unix, 0600))
	_ = dir.Close()
	if c.Listen != "" {
		listeners = append(listeners, needVal(net.Listen("tcp", c.Listen)))
	}
	st := needVal(store.Open(c.DB))
	defer func() { _ = st.Close() }()
	h := needVal(hub.New(st))
	started = true
	return server.Serve(ctx, h, c.Config, listeners...)
}

func bridge(ctx context.Context, client *http.Client, url string) error {
	stdio := needVal((&mcp.StdioTransport{}).Connect(ctx))
	defer func() { _ = stdio.Close() }()
	remote := needVal((&mcp.StreamableClientTransport{HTTPClient: client, Endpoint: url + "/mcp", DisableStandaloneSSE: true}).Connect(ctx))
	defer func() { _ = remote.Close() }()
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wmu sync.Mutex
	var inFlight atomic.Int32
	drained := make(chan struct{}, 1)
	writeStdio := func(m jsonrpc.Message) error {
		wmu.Lock()
		defer wmu.Unlock()
		err := stdio.Write(bctx, m)
		if _, ok := m.(*jsonrpc.Response); ok && inFlight.Add(-1) == 0 {
			select {
			case drained <- struct{}{}:
			default:
			}
		}
		return err
	}
	done := make(chan struct{})
	go func() {
		defer func() { cancel(); close(done) }()
		for msg, err := remote.Read(bctx); err == nil && writeStdio(msg) == nil; msg, err = remote.Read(bctx) {
		}
	}()
	for {
		msg, err := stdio.Read(bctx)
		if err == nil {
			req, isCall := msg.(*jsonrpc.Request)
			isCall = isCall && req.IsCall()
			if isCall {
				inFlight.Add(1)
			}
			if err = remote.Write(bctx, msg); err != nil && isCall && bctx.Err() == nil {
				_ = writeStdio(&jsonrpc.Response{ID: req.ID, Error: err})
				continue
			}
		}
		if err != nil {
			for errors.Is(err, io.EOF) && bctx.Err() == nil && inFlight.Load() > 0 {
				select {
				case <-drained:
				case <-bctx.Done():
				}
			}
			cancel()
			_ = remote.Close()
			<-done
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

func parseProfiles(in []profileConfig) ([]driver.Profile, error) {
	var out []driver.Profile
	for _, name := range []string{"codex", "claude", "agy"} {
		if bin, err := exec.LookPath(name); len(in) == 0 && err == nil {
			out = append(out, driver.Profile{Key: name, Label: name, Binary: bin, Provider: pb.Provider(pb.Provider_value["PROVIDER_"+strings.ToUpper(name)])})
		}
	}
	for _, p := range in {
		pv := pb.Provider(pb.Provider_value["PROVIDER_"+strings.TrimPrefix(strings.ToUpper(p.Provider), "PROVIDER_")])
		if pv == 0 {
			return nil, fmt.Errorf("unknown provider %q", p.Provider)
		}
		out = append(out, driver.Profile{Key: p.Key, Label: p.Label, Provider: pv, Home: p.Home, Binary: p.Binary})
	}
	return out, nil
}

func attachFile(path string, files *[]*pb.AttachmentUpload, total *int64) error {
	if len(*files) >= 8 {
		return errors.New("at most 8 attachments allowed")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if st, err := file.Stat(); err != nil || !st.Mode().IsRegular() {
		return cmp.Or(err, errors.New("attachment must be a regular file"))
	}
	data, err := io.ReadAll(io.LimitReader(file, (12<<20)-*total+1))
	if err != nil {
		return err
	}
	if *total += int64(len(data)); *total > 12<<20 {
		return errors.New("attachments exceed 12 MiB")
	}
	*files = append(*files, &pb.AttachmentUpload{Filename: filepath.Base(path), MimeType: http.DetectContentType(data), Data: data})
	return nil
}

type cliFail struct{ err error }

func need(err error) {
	if err != nil {
		panic(cliFail{err})
	}
}
func needVal[T any](v T, err error) T {
	need(err)
	return v
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && ctx.Err() == nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (err error) {
	defer func() {
		if v := recover(); v != nil {
			if f, ok := v.(cliFail); ok {
				err = f.err
			} else {
				panic(v)
			}
		}
	}()
	f := flag.NewFlagSet("skid", flag.ContinueOnError)
	socket, url := f.String("unix", "", "hub socket"), f.String("hub", "", "hub URL")
	token, asJSON := f.String("token", os.Getenv("SKID_SESSION_TOKEN"), "caller token"), f.Bool("json", false, "compact JSON")
	need(f.Parse(args))
	if f.NArg() == 0 {
		return errors.New("usage: skid <command> [flags]")
	}
	command, args := f.Arg(0), f.Args()[1:]
	if command == "shell" && len(args) > 0 {
		command, args = "shell "+args[0], args[1:]
	}
	options := map[string]string{
		"hub": "config db listen", "worker": "config host",
		"ls": "all", "start": "host profile cwd worktree model effort title resume parent attach key",
		"send": "attach key", "events": "after before limit follow", "answer": "option approve-plan reject-plan cancel answers key",
		"close": "children", "shell open": "host cwd cols rows",
	}
	idCount := map[string]int{"send": 1, "events": 1, "answer": 2, "rename": 1, "cancel": 1, "close": 1, "diff": 1, "shell close": 1}[command]
	s, b := map[string]string{}, map[string]*bool{}
	var files []*pb.AttachmentUpload
	var total int64
	var answer server.AnswerInput
	var cfg settings
	for _, name := range strings.Fields(options[command]) {
		switch name {
		case "all", "worktree", "follow", "children", "approve-plan", "reject-plan", "cancel":
			b[name] = f.Bool(name, false, name)
		case "attach":
			f.Func(name, "upload file", func(path string) error { return attachFile(path, &files, &total) })
		case "config":
			f.Func(name, "JSON configuration", func(path string) error { return json.Unmarshal(needVal(os.ReadFile(path)), &cfg) })
		case "answers":
			f.Func(name, "question answers json", func(v string) error { return json.Unmarshal([]byte(v), &answer.QuestionAnswers) })
		default:
			f.Func(name, name, func(v string) error { s[name] = v; return nil })
		}
	}
	var ids [2]string
	for i := range idCount {
		need(f.Parse(args))
		if f.Arg(0) == "" {
			return fmt.Errorf("%s requires %d id(s)", command, idCount)
		}
		ids[i], args = f.Arg(0), f.Args()[1:]
	}
	need(f.Parse(args))
	id, tail := ids[0], strings.Join(f.Args(), " ")
	if f.NArg() > 0 && command != "start" && command != "send" && command != "rename" && !(command == "cancel" && f.NArg() == 1) {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}
	key := func() string { return cmp.Or(s["key"], needVal(uuid.NewV7()).String()) }
	seq := func(name string) int64 { return needVal(strconv.ParseInt(cmp.Or(s[name], "0"), 10, 64)) }
	num := func(name, def string) uint32 { return uint32(needVal(strconv.ParseUint(cmp.Or(s[name], def), 10, 32))) }
	cachePath := func(cur, name string) string {
		if cur != "" {
			return cur
		}
		return filepath.Join(needVal(os.UserCacheDir()), "skid", name)
	}
	cfg.Unix = cmp.Or(*socket, cfg.Unix)
	if command == "hub" {
		cfg.Unix, cfg.DB, cfg.Listen = cachePath(cfg.Unix, "hub.sock"), cachePath(cmp.Or(s["db"], cfg.DB), "hub.sqlite"), cmp.Or(s["listen"], cfg.Listen)
		return serve(ctx, cfg)
	}
	target := cmp.Or(*url, cfg.Hub)
	if target == "" {
		cfg.Unix = cachePath(cfg.Unix, "hub.sock")
	}
	tok := *token
	if command == "worker" {
		tok = ""
	}
	client, base := endpoint(*socket, cmp.Or(target, "unix://"+cfg.Unix), tok)
	c := rpc.NewSkidServiceClient(client, base)
	var r connect.AnyResponse
	switch command {
	case "mcp":
		return bridge(ctx, client, base)
	case "worker":
		w := needVal(worker.New(worker.Config{HostID: cmp.Or(s["host"], cfg.Host, needVal(os.Hostname())), CacheDir: cfg.CacheDir, Profiles: needVal(parseProfiles(cfg.Profiles)), HTTPClient: client, HubURL: base}))
		return w.Run(ctx)
	case "ls":
		r, err = c.GetSnapshot(ctx, connect.NewRequest(&pb.GetSnapshotRequest{IncludeEnded: *b["all"]}))
	case "start":
		q := &pb.StartSessionRequest{IdempotencyKey: key(), HostId: s["host"], ProfileKey: s["profile"], Cwd: s["cwd"], CreateWorktree: *b["worktree"],
			Model: s["model"], Effort: s["effort"], ManualTitle: s["title"], ResumeNativeId: s["resume"], ParentId: s["parent"], InitialPrompt: tail, Attachments: files}
		r, err = c.StartSession(ctx, connect.NewRequest(q))
	case "send":
		r, err = c.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, IdempotencyKey: key(), Text: tail, Attachments: files}))
	case "events":
		after := seq("after")
		page := needVal(c.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: id, AfterSeq: after, BeforeSeq: seq("before"), Limit: num("limit", "0")})))
		if !*b["follow"] {
			return printMessage(page.Msg, *asJSON)
		}
		for _, event := range page.Msg.Events {
			need(printMessage(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Event{Event: event}}, *asJSON))
			after = event.Seq
		}
		stream := needVal(c.SubscribeEvents(ctx, connect.NewRequest(&pb.SubscribeEventsRequest{SessionId: id, AfterSeq: after})))
		defer func() { _ = stream.Close() }()
		for err == nil && stream.Receive() {
			err = printMessage(stream.Msg(), *asJSON)
		}
		return cmp.Or(err, stream.Err())
	case "answer":
		if *b["approve-plan"] && *b["reject-plan"] {
			return errors.New("choose one plan decision")
		}
		if *b["approve-plan"] || *b["reject-plan"] {
			answer.ApprovePlan = b["approve-plan"]
		}
		answer.SessionID, answer.ProviderRequestID, answer.IdempotencyKey = id, ids[1], key()
		answer.PermissionOptionID, answer.Cancel = s["option"], *b["cancel"]
		r, err = c.AnswerInteraction(ctx, connect.NewRequest(needVal(answer.Request())))
	case "rename":
		r, err = c.RenameSession(ctx, connect.NewRequest(&pb.RenameSessionRequest{SessionId: id, ManualTitle: tail}))
	case "cancel":
		r, err = c.CancelTurn(ctx, connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: tail}))
	case "close":
		r, err = c.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: id, IncludeChildren: *b["children"]}))
	case "diff":
		r, err = c.GetDiff(ctx, connect.NewRequest(&pb.GetDiffRequest{SessionId: id}))
	case "quota":
		r, err = c.GetQuota(ctx, connect.NewRequest(&pb.GetQuotaRequest{}))
	case "shell open":
		r, err = c.OpenShell(ctx, connect.NewRequest(&pb.OpenShellRequest{ShellId: key(), HostId: s["host"], Cwd: s["cwd"], Cols: num("cols", "80"), Rows: num("rows", "24")}))
	case "shell close":
		r, err = c.CloseShell(ctx, connect.NewRequest(&pb.CloseShellRequest{ShellId: id}))
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	if err != nil {
		return err
	}
	return printMessage(r.Any().(proto.Message), *asJSON)
}

func printMessage(m proto.Message, asJSON bool) error {
	var text string
	if diff, ok := m.(*pb.GetDiffResponse); asJSON {
		text = string(needVal(protojson.Marshal(m)))
	} else if ok && diff.GetDiff().GetUnifiedDiff() != "" {
		text = diff.Diff.UnifiedDiff
	} else {
		text = prototext.Format(m)
	}
	_, err := fmt.Println(cmp.Or(strings.TrimSuffix(text, "\n"), "ok"))
	return err
}
