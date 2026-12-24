// Package server binds the hub's operations to their authenticated transports.
package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
)

type Config struct {
	AllowedLogins   []string
	TailscaleSocket string
	TLSDomain       string
}

func UnixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", path)
	}}
}

func DefaultWhoIs(socketPath string) func(context.Context, string) (string, error) {
	socketPath = cmp.Or(socketPath, os.Getenv("TAILSCALE_SOCKET"), "/var/run/tailscale/tailscaled.sock")
	client := &http.Client{Transport: UnixTransport(socketPath), Timeout: 5 * time.Second}
	return func(ctx context.Context, addr string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(addr), nil)
		if err != nil {
			return "", err
		}
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode == http.StatusNotFound {
			return "", nil
		}
		if res.StatusCode != http.StatusOK {
			return "", errors.New(res.Status)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if err != nil {
			return "", err
		}
		var who struct{ UserProfile struct{ LoginName string } }
		err = json.Unmarshal(data, &who)
		return who.UserProfile.LoginName, err
	}
}

func tailscaleTLS(domain, path string) (*tls.Config, func() error) {
	var cached atomic.Pointer[tls.Certificate]
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}
	cfg.GetCertificate = func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if chi.ServerName != "" && !strings.EqualFold(strings.TrimSuffix(chi.ServerName, "."), domain) {
			return nil, errors.New("unexpected TLS server name")
		}
		return cached.Load(), nil
	}
	return cfg, func() error {
		// Read key and chain from the same atomic publication.
		pair, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		cert, err := tls.X509KeyPair(pair, pair)
		if err == nil {
			cached.Store(&cert)
		}
		return err
	}
}

// Serve shares a hub across listeners, binding local authorization to Unix sockets.
func Serve(ctx context.Context, h *hub.Hub, cfg Config, jarvis net.Listener, listeners ...net.Listener) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var tlsConfig *tls.Config
	var reload func() error
	var ticks <-chan time.Time
	if domain := strings.TrimSuffix(strings.TrimSpace(cfg.TLSDomain), "."); domain != "" {
		tlsConfig, reload = tailscaleTLS(domain, filepath.Join("/etc/tailscale-certs", domain+".pem"))
		if err := reload(); err != nil {
			return err
		}
		ticks = time.Tick(time.Minute)
	}
	go h.RunQuota(ctx)
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	newServer := func(handler http.Handler) *http.Server {
		return &http.Server{
			Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, Protocols: p,
			HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 10 * time.Second, WriteByteTimeout: 15 * time.Second},
		}
	}
	admin := newServer(newHandler(h, cfg.AllowedLogins, DefaultWhoIs(cfg.TailscaleSocket)))
	servers := []*http.Server{admin}
	for _, ln := range listeners {
		if tlsConfig != nil && ln.Addr().Network() != "unix" {
			ln = tls.NewListener(ln, tlsConfig)
		}
		go func() { stop(admin.Serve(ln)) }()
	}
	if jarvis != nil {
		_, handler := rpc.NewSkidServiceHandler(hub.Client{Hub: h, Jarvis: true}, connect.WithReadMaxBytes(16<<20))
		restricted := newServer(noBrowser(handler))
		servers = append(servers, restricted)
		go func() { stop(restricted.Serve(jarvis)) }()
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticks:
			if err := reload(); err != nil {
				log.Printf("keeping previous tailscale certificate: %v", err)
			}
		}
	}
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		if s.Shutdown(grace) != nil {
			_ = s.Close()
		}
	}
	return context.Cause(ctx)
}

func newHandler(h *hub.Hub, allowed []string, whoIs func(context.Context, string) (string, error)) http.Handler {
	mux, errs := http.NewServeMux(), connect.NewErrorWriter()
	admin := hub.Client{Hub: h}
	mux.Handle(rpc.NewSkidServiceHandler(admin, connect.WithReadMaxBytes(16<<20)))
	mux.Handle(rpc.NewWorkerServiceHandler(h, connect.WithReadMaxBytes(36<<20)))
	return noBrowser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if local, _ := ctx.Value(http.LocalAddrContextKey).(net.Addr); local == nil || local.Network() != "unix" {
			login, err := whoIs(ctx, r.RemoteAddr)
			if err != nil {
				_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERNAL, "tailnet identity unavailable"))
				return
			}
			if login == "" || !slices.Contains(allowed, login) {
				_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "unknown tailnet peer"))
				return
			}
		}
		mux.ServeHTTP(w, r)
	}))
}

func noBrowser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
