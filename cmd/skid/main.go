package main

import (
	"bytes"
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
	"syscall"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/memexport"
	"github.com/NielsdaWheelz/skid2/internal/server"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/NielsdaWheelz/skid2/internal/strictjson"
	"github.com/NielsdaWheelz/skid2/internal/worker"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type profileConfig struct{ Key, Label, Provider, Home, Binary string }
type settings struct {
	server.Config
	DB, Unix, Listen, MemoryIngestSocket string
	Hub, Host, CacheDir                  string
	Profiles                             json.RawMessage
}

func (cfg *settings) load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return strictjson.Object(bytes.NewReader(data), map[string]any{
		"db": &cfg.DB, "unix": &cfg.Unix, "listen": &cfg.Listen, "memory_ingest_socket": &cfg.MemoryIngestSocket,
		"allowed_logins": &cfg.AllowedLogins, "tailscale_socket": &cfg.TailscaleSocket, "tls_domain": &cfg.TLSDomain,
		"hub": &cfg.Hub, "host_id": &cfg.Host, "cache_dir": &cfg.CacheDir, "profiles": &cfg.Profiles,
	})
}

func hubURL(socket, target string) (string, error) {
	if path, unix := strings.CutPrefix(target, "unix://"); unix || socket != "" {
		absolute, err := filepath.Abs(cmp.Or(socket, path))
		return "unix://" + absolute, err
	}
	return strings.TrimRight(target, "/"), nil
}

func endpoint(url string) (*http.Client, string) {
	transport := new(http.Transport)
	if path, ok := strings.CutPrefix(url, "unix://"); ok {
		transport, url = server.UnixTransport(path), "http://unix"
	}
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetUnencryptedHTTP2(true)
	transport.Protocols.SetHTTP2(true)
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 10 * time.Second, WriteByteTimeout: 15 * time.Second}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: transport}, url
}

const jarvisSocket = "/run/skid/jarvis/sock"

func bindSocket(path string, shared bool) (net.Listener, error) {
	parent := filepath.Dir(path)
	if !shared {
		if err := os.MkdirAll(parent, 0700); err != nil {
			return nil, err
		}
	}
	dir, err := os.Open(parent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	mask := 0177
	var dirSt syscall.Stat_t
	if shared {
		if err := syscall.Fstat(int(dir.Fd()), &dirSt); err != nil {
			return nil, err
		}
		if dirSt.Mode&syscall.S_ISGID == 0 || dirSt.Gid == uint32(os.Getegid()) {
			return nil, fmt.Errorf("%s must be setgid with a distinct client group", parent)
		}
		mask = 0117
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
	old := syscall.Umask(mask)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil || !shared {
		return ln, err
	}
	var st syscall.Stat_t
	if err = syscall.Stat(path, &st); err == nil && st.Gid != dirSt.Gid {
		err = fmt.Errorf("%s did not inherit the client group", path)
	}
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

func serve(ctx context.Context, c settings) error {
	syscall.Umask(0077)
	st, err := store.Open(c.DB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	h, err := hub.New(st)
	if err != nil {
		return err
	}
	var listeners []net.Listener
	if c.Unix != "" {
		ln, err := bindSocket(c.Unix, false)
		if err != nil {
			return err
		}
		defer func() { _ = ln.Close() }()
		listeners = append(listeners, ln)
	}
	var jarvis net.Listener
	if c.Listen != "" {
		jarvis, err = bindSocket(jarvisSocket, true)
		if err != nil {
			return err
		}
		defer func() { _ = jarvis.Close() }()
		tcp, err := net.Listen("tcp", c.Listen)
		if err != nil {
			return err
		}
		defer func() { _ = tcp.Close() }()
		listeners = append(listeners, tcp)
	}
	if c.MemoryIngestSocket != "" {
		exportCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if err := memexport.Start(exportCtx, st, server.UnixTransport(c.MemoryIngestSocket)); err != nil {
			return err
		}
	}
	return server.Serve(ctx, h, c.Config, jarvis, listeners...)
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
	seen := map[string]bool{}
	for _, p := range in {
		pv := pb.Provider(pb.Provider_value["PROVIDER_"+strings.TrimPrefix(strings.ToUpper(p.Provider), "PROVIDER_")])
		if pv == 0 || p.Key == "" || seen[p.Key] {
			return nil, fmt.Errorf("invalid or duplicate profile %q (%s)", p.Key, p.Provider)
		}
		seen[p.Key] = true
		home, err := driver.ResolveHome(pv, p.Home)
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

// readRegular rejects non-regular files and files larger than maxBytes.
func readRegular(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New("attachments exceed 12 MiB")
	}
	return data, err
}

func attachFile(path string, files *[]*pb.AttachmentUpload, total *int64) error {
	if len(*files) >= 8 {
		return errors.New("at most 8 attachments allowed")
	}
	data, err := readRegular(path, (12<<20)-*total)
	if err != nil {
		return err
	}
	*total += int64(len(data))
	*files = append(*files, &pb.AttachmentUpload{Filename: filepath.Base(path), MimeType: http.DetectContentType(data), Data: data})
	return nil
}

type uncertainInputError struct {
	id  string
	err error
}

func (e *uncertainInputError) Error() string { return "input_id=" + e.id + ": " + e.err.Error() }
func (e *uncertainInputError) Unwrap() error { return e.err }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:])
	if _, uncertain := errors.AsType[*uncertainInputError](err); uncertain || err != nil && ctx.Err() == nil && !errors.Is(err, flag.ErrHelp) {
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
		"hub": "db listen tls-domain", "worker": "host", "mcp": "parent", "answer": "option", "events": "before",
		"start": "host profile cwd model effort title parent input-id", "send": "model effort turn input-id", "input": "input-id",
	}
	boolFlags := map[string]string{"ls": "all", "start": "worktree", "send": "queue", "events": "follow", "answer": "approve-plan reject-plan cancel", "close": "children"}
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
	var config string
	var after int64
	var limit uint
	var timeout time.Duration
	var children []string
	switch command {
	case "wait":
		f.DurationVar(&timeout, "timeout", server.DefaultWait, "maximum wait")
	case "send", "start":
		var total int64
		f.Func("attach", "upload file", func(path string) error { return attachFile(path, &files, &total) })
	case "hub", "worker":
		f.Func("config", "JSON configuration", cfg.load)
	case "memexport":
		f.StringVar(&config, "config", "/etc/skid/hub.json", "hub JSON configuration")
	case "events":
		f.Int64Var(&after, "after", 0, "after sequence")
		f.UintVar(&limit, "limit", 0, "page size")
	case "answer":
		f.Func("answers", "question answers json", func(v string) error { return json.Unmarshal([]byte(v), &answer.QuestionAnswers) })
	}
	idCount := map[string]int{"memexport": 2, "send": 1, "withdraw": 1, "drain": 1, "input": 1, "events": 1, "answer": 2, "rename": 1, "cancel": 1, "close": 1, "diff": 1}[command]
	var ids [2]string
	for i := 0; ; {
		if err := f.Parse(args); err != nil {
			return err
		}
		if command == "wait" && f.NArg() > 0 {
			children = append(children, f.Arg(0))
			args = f.Args()[1:]
			continue
		}
		if i == idCount || command == "input" && f.NArg() == 0 && s["input-id"] != "" {
			break
		}
		if f.Arg(0) == "" {
			return fmt.Errorf("%s requires %d id(s)", command, idCount)
		}
		ids[i] = f.Arg(0)
		i++
		args = f.Args()[1:]
	}
	id, tail := ids[0], strings.Join(f.Args(), " ")
	if f.NArg() > 0 && command != "start" && command != "send" && command != "rename" && !(command == "cancel" && f.NArg() == 1) {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}
	var replaySeq int64
	if command == "memexport" {
		var err error
		replaySeq, err = strconv.ParseInt(ids[1], 10, 64)
		if id != "replay" || err != nil {
			return errors.New("usage: skid memexport replay <seq> [--config path]")
		}
		if err := cfg.load(config); err != nil {
			return err
		}
		if cfg.MemoryIngestSocket == "" {
			return errors.New("replay requires memory_ingest_socket")
		}
	}
	localDB := command == "hub" || command == "memexport"
	target := cmp.Or(*url, cfg.Hub)
	cfg.Unix, cfg.DB, cfg.Listen, cfg.TLSDomain = cmp.Or(*socket, cfg.Unix), cmp.Or(s["db"], cfg.DB), cmp.Or(s["listen"], cfg.Listen), cmp.Or(s["tls-domain"], cfg.TLSDomain)
	if !localDB && cfg.Unix == "" && target == "" {
		target = strings.TrimSpace(os.Getenv("SKID_HUB_URL"))
	}
	if localDB && cfg.Listen != "" && cfg.DB == "" {
		return errors.New("hub with listen requires db")
	}
	localHub := localDB && cfg.Listen == "" && (cfg.Unix == "" || cfg.DB == "")
	localClient := !localDB && cfg.Unix == "" && target == ""
	if localHub || localClient || (command == "worker" && cfg.CacheDir == "") {
		cache, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		cfg.CacheDir = cmp.Or(cfg.CacheDir, cache)
		cfg.Unix, cfg.DB = cmp.Or(cfg.Unix, filepath.Join(cache, "skid", "hub.sock")), cmp.Or(cfg.DB, filepath.Join(cache, "skid", "hub.sqlite"))
	}
	if command == "memexport" {
		st, err := store.Open(cfg.DB)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		transport := server.UnixTransport(cfg.MemoryIngestSocket)
		defer transport.CloseIdleConnections()
		return memexport.Replay(ctx, st, transport, replaySeq)
	}
	if command == "hub" {
		return serve(ctx, cfg)
	}
	target, err := hubURL(*socket, cmp.Or(target, "unix://"+cfg.Unix))
	if err != nil {
		return err
	}
	client, base := endpoint(target)
	c := rpc.NewSkidServiceClient(client, base)
	var inputID string
	if command == "send" || command == "start" && (tail != "" || len(files) > 0) {
		if raw := s["input-id"]; raw != "" {
			u, err := uuid.Parse(raw)
			if err != nil {
				return err
			}
			inputID = u.String()
		} else {
			inputID = uuid.NewString()
		}
	} else if command == "start" && s["input-id"] != "" {
		return errors.New("--input-id requires a prompt or attachment")
	}
	var r connect.AnyResponse
	switch command {
	case "mcp":
		return server.NewAgent(c, s["parent"]).MCPServer().Run(ctx, &stdioTransport{})
	case "wait":
		agent := server.NewAgent(c, os.Getenv("SKID_SESSION_ID"))
		result, err := agent.WaitChildren(ctx, children, nil, true, timeout)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "worker":
		var in []profileConfig
		if cfg.Profiles != nil {
			if err := json.Unmarshal(cfg.Profiles, &in); err != nil {
				return err
			}
		}
		profiles, err := parseProfiles(in)
		if err != nil {
			return err
		}
		peer := rpc.NewWorkerServiceClient(client, base, connect.WithReadMaxBytes(36<<20))
		if !strings.HasPrefix(target, "unix:///") && !strings.HasPrefix(target, "https://") {
			return errors.New("worker hub must use https:// or unix:///")
		}
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		return worker.Run(ctx, peer, cmp.Or(s["host"], cfg.Host), cfg.CacheDir, profiles, driver.ControlEndpoint{Binary: binary, HubURL: target})
	case "ls":
		q := &pb.GetSnapshotRequest{IncludeEnded: *b["all"]}
		if q.IncludeEnded {
			q.EndedLimit = 200
		}
		r, err = c.GetSnapshot(ctx, connect.NewRequest(q))
	case "start":
		q := &pb.StartSessionRequest{HostId: s["host"], ProfileKey: s["profile"], Cwd: s["cwd"], CreateWorktree: *b["worktree"],
			Model: s["model"], Effort: s["effort"], ManualTitle: s["title"], ParentId: cmp.Or(s["parent"], os.Getenv("SKID_SESSION_ID")), InitialPrompt: tail, Attachments: files, InputId: inputID}
		r, err = c.StartSession(ctx, connect.NewRequest(q))
	case "send":
		if *b["queue"] && s["turn"] != "" {
			return errors.New("queue cannot target a turn")
		}
		q := &pb.SendMessageRequest{SessionId: id, InputId: inputID, Model: s["model"], Text: tail, Attachments: files}
		if *b["queue"] {
			q.Dispatch = &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}
		} else {
			q.Dispatch = &pb.SendMessageRequest_SteerTurnId{SteerTurnId: s["turn"]}
		}
		if effort, ok := s["effort"]; ok {
			q.Effort = &effort
		}
		r, err = c.SendMessage(ctx, connect.NewRequest(q))
	case "withdraw":
		r, err = c.WithdrawInput(ctx, connect.NewRequest(&pb.WithdrawInputRequest{InputId: id}))
	case "drain":
		r, err = c.DrainQueue(ctx, connect.NewRequest(&pb.DrainQueueRequest{SessionId: id}))
	case "input":
		r, err = c.GetInput(ctx, connect.NewRequest(&pb.GetInputRequest{SessionId: id, InputId: s["input-id"]}))
	case "events":
		var before int64
		if raw, ok := s["before"]; ok {
			if *b["follow"] {
				return errors.New("--before cannot be used with --follow")
			}
			before, err = strconv.ParseInt(raw, 0, 64)
			if err != nil {
				return err
			}
		}
		if !*b["follow"] {
			if limit > 1<<32-1 {
				return errors.New("limit exceeds uint32")
			}
			r, err = c.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: id, AfterSeq: after, BeforeSeq: before, Limit: uint32(limit)}))
			break
		}
		stream, err := c.SubscribeEvents(ctx, connect.NewRequest(&pb.SubscribeEventsRequest{SessionId: id, AfterSeq: after}))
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
		if inputID != "" && !hub.IsProvenRefusal(err) {
			return &uncertainInputError{inputID, err}
		}
		return err
	}
	if inputID != "" {
		if *asJSON {
			out := map[string]any{"input_id": inputID}
			switch msg := r.Any().(type) {
			case *pb.StartSessionResponse:
				data, err := protojson.Marshal(msg.Session)
				if err != nil {
					return err
				}
				out["session"], out["state"] = json.RawMessage(data), msg.InputState.String()
			case *pb.SendMessageResponse:
				out["state"] = msg.State.String()
			}
			return json.NewEncoder(os.Stdout).Encode(out)
		}
		fmt.Println("input_id:", inputID)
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
