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
	"strings"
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

func endpoint(socket, url, command string) (*http.Client, string) {
	transport := new(http.Transport)
	if path, ok := strings.CutPrefix(url, "unix://"); ok || socket != "" {
		transport, url = server.UnixTransport(cmp.Or(socket, path)), "http://unix"
	}
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(command == "mcp")
	transport.Protocols.SetUnencryptedHTTP2(command != "mcp")
	transport.Protocols.SetHTTP2(command != "mcp")
	sessionID := os.Getenv("SKID_SESSION_ID")
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if command != "worker" && sessionID != "" {
			r = r.Clone(r.Context())
			r.Header.Set("X-Skid-Session-Id", sessionID)
		}
		return transport.RoundTrip(r)
	})}, strings.TrimRight(url, "/")
}

func bindSocket(path string) (net.Listener, error) {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().Type() == os.ModeSocket {
		if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = conn.Close()
		} else if errors.Is(err, syscall.ECONNREFUSED) {
			if err = os.Remove(path); err != nil {
				return nil, err
			}
		}
	}
	mask := syscall.Umask(0177)
	defer syscall.Umask(mask)
	return net.Listen("unix", path)
}

func serve(ctx context.Context, c settings, profiles []driver.Profile) error {
	syscall.Umask(0077)
	st, err := store.Open(c.DB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	h, err := hub.New(st, func(ctx context.Context) []*pb.ProfileQuota {
		var quotas []*pb.ProfileQuota
		for _, p := range profiles {
			q, _ := driver.ReadQuota(ctx, p)
			quotas = append(quotas, q)
		}
		return quotas
	})
	if err != nil {
		return err
	}
	ln, err := bindSocket(c.Unix)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	listeners := []net.Listener{ln}
	if c.Listen != "" {
		tcp, err := net.Listen("tcp", c.Listen)
		if err != nil {
			return err
		}
		listeners = append(listeners, tcp)
	}
	return server.Serve(ctx, h, c.Config, listeners...)
}

func bridge(ctx context.Context, client *http.Client, url string) error {
	stdio, err := (&mcp.StdioTransport{}).Connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = stdio.Close() }()
	remote, err := (&mcp.StreamableClientTransport{HTTPClient: client, Endpoint: url + "/mcp", DisableStandaloneSSE: true}).Connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = remote.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	var pending atomic.Int32
	pending.Store(1) // stdin owns one reference until EOF
	complete := func() {
		if pending.Add(-1) == 0 {
			cancel()
		}
	}
	forward := func(from, to mcp.Connection) error {
		for {
			msg, err := from.Read(ctx)
			if err != nil {
				return err
			}
			req, _ := msg.(*jsonrpc.Request)
			call := from == stdio && req != nil && req.IsCall()
			if call {
				pending.Add(1)
			}
			err = to.Write(ctx, msg)
			if call && err != nil {
				err = stdio.Write(ctx, &jsonrpc.Response{ID: req.ID, Error: err})
				complete()
			} else if _, response := msg.(*jsonrpc.Response); response && from == remote {
				complete()
			}
			if err != nil {
				return err
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = forward(remote, stdio)
		cancel()
	}()
	err = forward(stdio, remote)
	if errors.Is(err, io.EOF) {
		complete()
		<-ctx.Done()
		err = nil
	}
	cancel()
	<-done
	return err
}

func parseProfiles(in []profileConfig) ([]driver.Profile, error) {
	if len(in) == 0 {
		for _, name := range []string{"codex", "claude", "agy"} {
			if bin, err := exec.LookPath(name); err == nil {
				in = append(in, profileConfig{Key: name, Label: name, Provider: name, Binary: bin})
			}
		}
	}
	var out []driver.Profile
	base, homeErr := os.UserHomeDir()
	seen := map[string]bool{}
	for _, p := range in {
		pv := pb.Provider(pb.Provider_value["PROVIDER_"+strings.TrimPrefix(strings.ToUpper(p.Provider), "PROVIDER_")])
		if pv == 0 || p.Key == "" || seen[p.Key] {
			return nil, fmt.Errorf("invalid or duplicate profile %q (%s)", p.Key, p.Provider)
		}
		seen[p.Key] = true
		home := cmp.Or(p.Home, os.Getenv([...]string{"", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "HOME"}[pv]))
		if home == "" && homeErr != nil {
			return nil, homeErr
		}
		home, err := filepath.Abs(cmp.Or(home, filepath.Join(base, [...]string{"", ".codex", ".claude", ""}[pv])))
		if err == nil && strings.ContainsRune(p.Binary, filepath.Separator) {
			p.Binary, err = filepath.Abs(p.Binary)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, driver.Profile{Key: p.Key, Label: p.Label, Provider: pv, Home: home, Binary: p.Binary})
	}
	return out, nil
}

func attachFile(path string, files *[]*pb.AttachmentUpload, total *int64) error {
	if len(*files) >= 8 {
		return errors.New("at most 8 attachments allowed")
	}
	data, err := driver.ReadRegular(path, (12<<20)-*total, "attachments exceed 12 MiB")
	if err != nil {
		return err
	}
	*total += int64(len(data))
	*files = append(*files, &pb.AttachmentUpload{Filename: filepath.Base(path), MimeType: http.DetectContentType(data), Data: data})
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && ctx.Err() == nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("skid", flag.ContinueOnError)
	socket, url := f.String("unix", "", "hub socket"), f.String("hub", "", "hub URL")
	asJSON := f.Bool("json", false, "compact JSON")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() == 0 {
		return errors.New("usage: skid <command> [flags]")
	}
	command, args := f.Arg(0), f.Args()[1:]
	textFlags := map[string]string{
		"hub": "db listen tls-domain", "worker": "host", "start": "host profile cwd model effort title parent", "send": "model effort", "answer": "option",
	}
	boolFlags := map[string]string{"ls": "all", "start": "worktree", "events": "follow", "answer": "approve-plan reject-plan cancel", "close": "children"}
	s, b := map[string]string{}, map[string]*bool{}
	for _, name := range strings.Fields(textFlags[command]) {
		f.Func(name, name, func(v string) error { s[name] = v; return nil })
	}
	for _, name := range strings.Fields(boolFlags[command]) {
		b[name] = f.Bool(name, false, name)
	}
	var files []*pb.AttachmentUpload
	var answer server.AnswerInput
	var cfg settings
	var after, before int64
	var limit uint
	switch command {
	case "send", "start":
		var total int64
		f.Func("attach", "upload file", func(path string) error { return attachFile(path, &files, &total) })
	case "hub", "worker":
		f.Func("config", "JSON configuration", func(path string) error {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return json.Unmarshal(data, &cfg)
		})
	case "events":
		f.Int64Var(&after, "after", 0, "after sequence")
		f.Int64Var(&before, "before", 0, "before sequence")
		f.UintVar(&limit, "limit", 0, "page size")
	case "answer":
		f.Func("answers", "question answers json", func(v string) error { return json.Unmarshal([]byte(v), &answer.QuestionAnswers) })
	}
	idCount := map[string]int{"send": 1, "events": 1, "answer": 2, "rename": 1, "cancel": 1, "close": 1, "diff": 1}[command]
	var ids [2]string
	for i := 0; ; i++ {
		if err := f.Parse(args); err != nil {
			return err
		}
		if i == idCount {
			break
		}
		if f.Arg(0) == "" {
			return fmt.Errorf("%s requires %d id(s)", command, idCount)
		}
		ids[i] = f.Arg(0)
		args = f.Args()[1:]
	}
	id, tail := ids[0], strings.Join(f.Args(), " ")
	if f.NArg() > 0 && command != "start" && command != "send" && command != "rename" && !(command == "cancel" && f.NArg() == 1) {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}
	target := cmp.Or(*url, cfg.Hub)
	cfg.Unix, cfg.DB, cfg.Listen, cfg.TLSDomain = cmp.Or(*socket, cfg.Unix), cmp.Or(s["db"], cfg.DB), cmp.Or(s["listen"], cfg.Listen), cmp.Or(s["tls-domain"], cfg.TLSDomain)
	needsSocket := cfg.Unix == "" && (target == "" || command == "hub")
	if needsSocket || (command == "hub" && cfg.DB == "") || (command == "worker" && cfg.CacheDir == "") {
		cache, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		cfg.CacheDir = cmp.Or(cfg.CacheDir, cache)
		cfg.Unix, cfg.DB = cmp.Or(cfg.Unix, filepath.Join(cache, "skid", "hub.sock")), cmp.Or(cfg.DB, filepath.Join(cache, "skid", "hub.sqlite"))
	}
	client, base := endpoint(*socket, cmp.Or(target, "unix://"+cfg.Unix), command)
	c := rpc.NewSkidServiceClient(client, base)
	var r connect.AnyResponse
	var err error
	switch command {
	case "mcp":
		return bridge(ctx, client, base)
	case "hub", "worker":
		profiles, err := parseProfiles(cfg.Profiles)
		if err != nil {
			return err
		}
		if command == "hub" {
			return serve(ctx, cfg, profiles)
		}
		peer := rpc.NewWorkerServiceClient(client, base, connect.WithReadMaxBytes(16<<20))
		return worker.Run(ctx, peer, cmp.Or(s["host"], cfg.Host), cfg.CacheDir, profiles)
	case "ls":
		q := &pb.GetSnapshotRequest{IncludeEnded: *b["all"]}
		if q.IncludeEnded {
			q.EndedLimit = 200
		}
		r, err = c.GetSnapshot(ctx, connect.NewRequest(q))
	case "start":
		q := &pb.StartSessionRequest{HostId: s["host"], ProfileKey: s["profile"], Cwd: s["cwd"], CreateWorktree: *b["worktree"],
			Model: s["model"], Effort: s["effort"], ManualTitle: s["title"], ParentId: s["parent"], InitialPrompt: tail, Attachments: files}
		r, err = c.StartSession(ctx, connect.NewRequest(q))
	case "send":
		r, err = c.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Model: s["model"], Effort: s["effort"], Text: tail, Attachments: files}))
	case "events":
		if limit > 1<<32-1 {
			return errors.New("limit exceeds uint32")
		}
		if !*b["follow"] {
			r, err = c.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: id, AfterSeq: after, BeforeSeq: before, Limit: uint32(limit)}))
			break
		}
		stream, err := c.SubscribeEvents(ctx, connect.NewRequest(&pb.SubscribeEventsRequest{SessionId: id, AfterSeq: after, BeforeSeq: before, Limit: uint32(limit)}))
		if err != nil {
			return err
		}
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
		answer.SessionID, answer.ProviderRequestID = id, ids[1]
		answer.PermissionOptionID, answer.Cancel = s["option"], *b["cancel"]
		r, err = answer.Send(ctx, c.AnswerInteraction)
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
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	if err != nil {
		return err
	}
	return printMessage(r.Any().(proto.Message), *asJSON)
}

func printMessage(m proto.Message, asJSON bool) error {
	diff, _ := m.(*pb.GetDiffResponse)
	text := diff.GetDiff().GetUnifiedDiff()
	if asJSON {
		data, err := protojson.Marshal(m)
		if err != nil {
			return err
		}
		text = string(data)
	} else if text == "" {
		text = prototext.Format(m)
	}
	_, err := fmt.Println(cmp.Or(strings.TrimSuffix(text, "\n"), "ok"))
	return err
}
