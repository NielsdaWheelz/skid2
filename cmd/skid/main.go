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
	"math"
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
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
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
	h := hub.New(st)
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

func (e *uncertainInputError) Error() string { return "submission_id=" + e.id + ": " + e.err.Error() }
func (e *uncertainInputError) Unwrap() error { return e.err }

func submissionError(id string, err error) error {
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		for _, d := range ce.Details() {
			v, _ := d.Value()
			if _, ok := v.(*pb.RefusalDetail); ok {
				return err
			}
		}
	}
	return &uncertainInputError{id, err}
}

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
	textFlags := map[string]string{"hub": "db listen tls-domain", "worker": "host", "migrate-v8": "db", "mcp": "parent", "answer": "option", "events": "before", "diff": "path", "wait": "parent", "start": "host profile cwd model effort title parent submission-id", "send": "model effort submission-id"}
	boolFlags := map[string]string{"ls": "all", "wait": "all", "answer": "approve-plan reject-plan cancel", "close": "children ack", "diff": "files-only", "migrate-v8": "discard-queued"}
	s, b := map[string]string{}, map[string]*bool{}
	for _, name := range strings.Fields(textFlags[command]) {
		f.Func(name, name, func(v string) error { s[name] = v; return nil })
	}
	for _, name := range strings.Fields(boolFlags[command]) {
		b[name] = f.Bool(name, false, name)
	}
	var files []*pb.AttachmentUpload
	var answers *pb.QuestionAnswerMap
	var cfg settings
	var after int64
	var limit uint
	var timeout time.Duration
	var children []string
	switch command {
	case "wait":
		f.DurationVar(&timeout, "timeout", 55*time.Second, "maximum wait")
	case "send", "start":
		var total int64
		f.Func("attach", "upload file", func(path string) error { return attachFile(path, &files, &total) })
	case "hub", "worker":
		f.Func("config", "JSON configuration", cfg.load)
	case "events":
		f.Int64Var(&after, "after", 0, "after sequence")
		f.UintVar(&limit, "limit", 0, "page size")
	case "answer":
		f.Func("answers", "question answers json", func(v string) error {
			answers = new(pb.QuestionAnswerMap)
			return protojson.Unmarshal([]byte(v), answers)
		})
	}
	idCount := map[string]int{"send": 1, "events": 1, "answer": 2, "rename": 1, "cancel": 1, "close": 1, "diff": 1}[command]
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
		if i == idCount {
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
	if command == "migrate-v8" {
		return store.MigrateV8(s["db"], *b["discard-queued"])
	}
	target := cmp.Or(*url, cfg.Hub)
	cfg.Unix, cfg.DB, cfg.Listen, cfg.TLSDomain = cmp.Or(*socket, cfg.Unix), cmp.Or(s["db"], cfg.DB), cmp.Or(s["listen"], cfg.Listen), cmp.Or(s["tls-domain"], cfg.TLSDomain)
	if command != "hub" && cfg.Unix == "" && target == "" {
		target = strings.TrimSpace(os.Getenv("SKID_HUB_URL"))
	}
	if command == "hub" && cfg.Listen != "" && cfg.DB == "" {
		return errors.New("hub with listen requires db")
	}
	localHub := command == "hub" && cfg.Listen == "" && (cfg.Unix == "" || cfg.DB == "")
	localClient := command != "hub" && cfg.Unix == "" && target == ""
	if localHub || localClient || (command == "worker" && cfg.CacheDir == "") {
		cache, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		cfg.CacheDir = cmp.Or(cfg.CacheDir, cache)
		cfg.Unix, cfg.DB = cmp.Or(cfg.Unix, filepath.Join(cache, "skid", "hub.sock")), cmp.Or(cfg.DB, filepath.Join(cache, "skid", "hub.sqlite"))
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
	var r connect.AnyResponse
	parent := cmp.Or(s["parent"], os.Getenv("SKID_SESSION_ID"))
	switch command {
	case "mcp":
		return agent(c, parent).Run(ctx, &stdioTransport{})
	case "wait":
		if len(children) == 0 {
			return errors.New("expected submission ids")
		}
		r, err = c.Wait(ctx, connect.NewRequest(&pb.WaitRequest{SubmissionIds: children, ParentId: parent, WaitAll: *b["all"], TimeoutMs: timeout.Milliseconds()}))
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
		peer := rpc.NewWorkerServiceClient(client, base)
		if !strings.HasPrefix(target, "unix:///") && !strings.HasPrefix(target, "https://") {
			return errors.New("worker hub must use https:// or unix:///")
		}
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		return worker.Run(ctx, peer, cmp.Or(s["host"], cfg.Host), cfg.CacheDir, profiles, driver.ControlEndpoint{Binary: binary, HubURL: target})
	case "ls", "quota":
		return snapshot(ctx, c, command == "ls", command == "ls" && *b["all"])
	case "start", "send":
		if tail == "" && len(files) == 0 {
			return errors.New("submission requires a prompt or attachment")
		}
		uid, err := uuid.Parse(cmp.Or(s["submission-id"], uuid.NewString()))
		if err != nil {
			return err
		}
		q := &pb.SubmitRequest{SubmissionId: uid.String(), Prompt: tail, Attachments: files, Model: s["model"], Target: &pb.SubmitRequest_Session{Session: id}}
		if e, ok := s["effort"]; ok {
			q.Effort = &e
		}
		if command == "start" {
			q.Target = &pb.SubmitRequest_New{New: &pb.NewSession{HostId: s["host"], ProfileKey: s["profile"], Cwd: s["cwd"], ManualTitle: s["title"], ParentId: parent}}
		}
		r, err = c.Submit(ctx, connect.NewRequest(q))
		if err != nil {
			return submissionError(q.SubmissionId, err)
		}
	case "events":
		before, parseErr := strconv.ParseInt(cmp.Or(s["before"], "0"), 10, 64)
		if parseErr != nil || limit > math.MaxUint32 {
			return errors.New("invalid history bounds")
		}
		r, err = c.History(ctx, connect.NewRequest(&pb.HistoryRequest{SessionId: id, AfterSeq: after, BeforeSeq: before, Limit: uint32(limit)}))
	case "answer":
		modes := 0
		for _, selected := range []bool{*b["cancel"], s["option"] != "", answers != nil, *b["approve-plan"], *b["reject-plan"]} {
			if selected {
				modes++
			}
		}
		if modes != 1 {
			return errors.New("expected exactly one answer mode")
		}
		a := new(pb.InteractionAnswer)
		switch {
		case *b["cancel"]:
			a.Kind = &pb.InteractionAnswer_Cancel{Cancel: true}
		case s["option"] != "":
			a.Kind = &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: s["option"]}
		case answers != nil:
			a.Kind = &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: answers}
		default:
			a.Kind = &pb.InteractionAnswer_ApprovePlan{ApprovePlan: *b["approve-plan"]}
		}
		r, err = c.Answer(ctx, connect.NewRequest(&pb.AnswerRequest{SessionId: id, RequestId: ids[1], Answer: a}))
	case "rename":
		r, err = c.Rename(ctx, connect.NewRequest(&pb.RenameRequest{SessionId: id, ManualTitle: tail}))
	case "cancel":
		r, err = c.Cancel(ctx, connect.NewRequest(&pb.CancelRequest{SessionId: id, TurnId: tail}))
	case "close":
		q := &pb.CloseRequest{SessionId: id, IncludeChildren: *b["children"]}
		if *b["ack"] {
			q.AckThrough = math.MaxInt64
		}
		r, err = c.Close(ctx, connect.NewRequest(q))
	case "diff":
		r, err = c.Diff(ctx, connect.NewRequest(&pb.DiffRequest{SessionId: id, Path: s["path"], FilesOnly: *b["files-only"]}))
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	if err != nil {
		return err
	}
	return printMessage(r.Any().(proto.Message), *asJSON)
}

func snapshot(ctx context.Context, c rpc.SkidServiceClient, list, all bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	q := new(pb.WatchRequest)
	if all {
		q.EndedLimit = 200
	}
	stream, err := c.Watch(ctx, connect.NewRequest(q))
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	out := map[string][]json.RawMessage{"accounts": {}}
	if list {
		out = map[string][]json.RawMessage{"hosts": {}, "sessions": {}}
	}
	for stream.Receive() {
		m := stream.Msg()
		if m.GetSnapshotReady() != nil {
			cancel()
			return json.NewEncoder(os.Stdout).Encode(out)
		}
		for k, v := range map[string]proto.Message{"accounts": m.GetUsageUpdated(), "hosts": m.GetHostUpdated(), "sessions": m.GetSessionUpsert()} {
			if _, ok := out[k]; ok && v.ProtoReflect().IsValid() {
				b, err := protojson.Marshal(v)
				if err != nil {
					return err
				}
				out[k] = append(out[k], b)
			}
		}
	}
	return cmp.Or(stream.Err(), io.ErrUnexpectedEOF)
}

func agent(c rpc.SkidServiceClient, parent string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "skid", Version: "8"}, nil)
	lookup := func(ctx context.Context, id string) (*pb.Session, error) {
		r, err := c.Lookup(ctx, connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_SessionId{SessionId: id}}))
		if err != nil {
			return nil, err
		}
		return r.Msg.Session, nil
	}
	child := func(ctx context.Context, id string) error {
		for parent != "" && id != "" {
			row, err := lookup(ctx, id)
			if err != nil {
				return err
			}
			if row.ParentId == parent {
				return nil
			}
			id = row.ParentId
		}
		if parent != "" {
			return errors.New("expected a descendant")
		}
		return nil
	}
	type delegate struct {
		Prompt  string  `json:"prompt"`
		Profile string  `json:"profile,omitempty"`
		Host    string  `json:"host,omitempty"`
		Cwd     string  `json:"cwd,omitempty"`
		Session string  `json:"session_id,omitempty"`
		Model   string  `json:"model,omitempty"`
		Effort  *string `json:"effort,omitempty"`
		Title   string  `json:"title,omitempty"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "delegate", Description: "start a child or submit to an idle child"}, func(ctx context.Context, _ *mcp.CallToolRequest, in delegate) (*mcp.CallToolResult, any, error) {
		q := &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: in.Prompt, Model: in.Model, Effort: in.Effort}
		if in.Session != "" {
			if err := child(ctx, in.Session); err != nil {
				return nil, nil, err
			}
			q.Target = &pb.SubmitRequest_Session{Session: in.Session}
		} else {
			if parent != "" {
				row, err := lookup(ctx, parent)
				if err != nil {
					return nil, nil, err
				}
				in.Host, in.Cwd = cmp.Or(in.Host, row.HostId), cmp.Or(in.Cwd, row.Cwd)
			}
			q.Target = &pb.SubmitRequest_New{New: &pb.NewSession{ParentId: parent, HostId: in.Host, Cwd: in.Cwd, ProfileKey: in.Profile, ManualTitle: in.Title}}
		}
		r, err := c.Submit(ctx, connect.NewRequest(q))
		if err != nil {
			return nil, nil, submissionError(q.SubmissionId, err)
		}
		return nil, map[string]string{"session_id": r.Msg.Session.SessionId, "submission_id": r.Msg.SubmissionId}, nil
	})
	type wait struct {
		IDs     []string `json:"submission_ids"`
		All     bool     `json:"wait_all,omitempty"`
		Seconds *int64   `json:"wait_s,omitempty"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "wait", Description: "wait for submissions or a blocking question"}, func(ctx context.Context, _ *mcp.CallToolRequest, in wait) (*mcp.CallToolResult, any, error) {
		if in.Seconds == nil {
			in.Seconds = new(int64(55))
		}
		r, err := c.Wait(ctx, connect.NewRequest(&pb.WaitRequest{SubmissionIds: in.IDs, WaitAll: in.All, TimeoutMs: *in.Seconds * 1000, ParentId: parent}))
		if err != nil {
			return nil, nil, err
		}
		data, err := protojson.Marshal(r.Msg)
		return nil, json.RawMessage(data), err
	})
	type closeInput struct {
		ID       string `json:"session_id"`
		Children bool   `json:"include_children,omitempty"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "close", Description: "close a child session"}, func(ctx context.Context, _ *mcp.CallToolRequest, in closeInput) (*mcp.CallToolResult, any, error) {
		if err := child(ctx, in.ID); err != nil {
			return nil, nil, err
		}
		_, err := c.Close(ctx, connect.NewRequest(&pb.CloseRequest{SessionId: in.ID, IncludeChildren: in.Children}))
		return nil, struct{}{}, err
	})
	return s
}

func printMessage(m proto.Message, asJSON bool) error {
	diff, _ := m.(*pb.DiffResponse)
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
