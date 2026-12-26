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
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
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
	TLSCertPath     string `json:"-"`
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
	domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(cfg.TLSDomain), "."))
	if domain != "" {
		tlsConfig, reload = tailscaleTLS(domain, cmp.Or(cfg.TLSCertPath, filepath.Join("/etc/tailscale-certs", domain+".pem")))
		if err := reload(); err != nil {
			return err
		}
		ticks = time.Tick(time.Minute)
	}
	handler, err := newHandler(h, cfg.AllowedLogins, domain, DefaultWhoIs(cfg.TailscaleSocket))
	if err != nil {
		return err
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
	admin := newServer(handler)
	servers := []*http.Server{admin}
	for _, ln := range listeners {
		if tlsConfig != nil && ln.Addr().Network() != "unix" {
			ln = tls.NewListener(ln, tlsConfig)
		}
		go func() { stop(admin.Serve(ln)) }()
	}
	if jarvis != nil {
		_, handler := rpc.NewSkidServiceHandler(hub.Client{Hub: h, Jarvis: true}, connect.WithReadMaxBytes(16<<20))
		restricted := newServer(unixOnly(handler))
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

func newHandler(h *hub.Hub, allowed []string, domain string, whoIs func(context.Context, string) (string, error)) (http.Handler, error) {
	web, err := newWebHandler()
	if err != nil {
		return nil, err
	}
	mux, errs := http.NewServeMux(), connect.NewErrorWriter()
	skidPath, skidHandler := rpc.NewSkidServiceHandler(hub.Client{Hub: h}, connect.WithReadMaxBytes(20<<20))
	mux.Handle(skidPath, skidHandler)
	mux.Handle(rpc.NewWorkerServiceHandler(h, connect.WithReadMaxBytes(36<<20)))
	unix := unixOnly(mux)

	// Resolve the browser target before peer lookup. Never send browser paths through ServeMux redirects.
	browserTarget := func(r *http.Request, local net.Addr) http.Handler {
		if r.TLS == nil || domain == "" || local == nil || path.Clean(r.URL.Path) != r.URL.Path {
			return nil
		}
		_, port, err := net.SplitHostPort(local.String())
		authority := domain
		if port != "443" {
			authority = net.JoinHostPort(domain, port)
		}
		h := r.Header
		if err != nil || port == "" || r.Host != authority || len(h.Values("Access-Control-Request-Method")) != 0 ||
			len(h.Values("Origin")) != 0 && h.Get("Origin") != "https://"+authority {
			return nil
		}
		for k, vals := range h {
			if len(vals) > 1 && (k == "Origin" || isFetchHeader(k)) {
				return nil
			}
		}
		site := h.Get("Sec-Fetch-Site")
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, skidPath):
			mt, ok := parseSingleMediaType(h)
			if len(h.Values("Origin")) == 1 && site == "same-origin" && len(h.Values("Connect-Protocol-Version")) == 1 &&
				h.Get("Connect-Protocol-Version") == "1" && ok && isBrowserConnectMedia(mt) {
				return skidHandler
			}
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && web.has(r.URL.Path):
			if len(h.Values("Sec-Fetch-Site")) == 0 || site == "same-origin" || site == "none" ||
				r.URL.Path == "/" && (site == "cross-site" || site == "same-site") &&
					h.Get("Sec-Fetch-Mode") == "navigate" && h.Get("Sec-Fetch-Dest") == "document" {
				return web
			}
		}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if local != nil && local.Network() == "unix" {
			unix.ServeHTTP(w, r)
			return
		}
		var target http.Handler = mux
		if mt, ok := parseSingleMediaType(r.Header); !ok || !isNativeRPCMedia(mt) || !nativePost(r) {
			target = browserTarget(r, local)
			if target == nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			setBrowserHeaders(w.Header(), web.buildID)
		}
		switch login, err := whoIs(r.Context(), r.RemoteAddr); {
		case err != nil:
			_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERNAL, "tailnet identity unavailable"))
		case login == "" || !slices.Contains(allowed, login):
			_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "unknown tailnet peer"))
		default:
			target.ServeHTTP(w, r)
		}
	}), nil
}

func isFetchHeader(k string) bool { return strings.HasPrefix(strings.ToLower(k), "sec-fetch-") }

func hasBrowserMeta(h http.Header) bool {
	for k := range h {
		if isFetchHeader(k) {
			return true
		}
	}
	return len(h.Values("Origin")) > 0 || len(h.Values("Access-Control-Request-Method")) > 0
}

func parseSingleMediaType(h http.Header) (string, bool) {
	mt, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return mt, err == nil && len(h.Values("Content-Type")) == 1
}

func isBrowserConnectMedia(mt string) bool {
	return mt == "application/json" || mt == "application/connect+json" || mt == "application/proto" || mt == "application/connect+proto"
}

func isNativeRPCMedia(mt string) bool {
	return isBrowserConnectMedia(mt) || slices.Contains([]string{"application/grpc", "application/grpc+proto", "application/grpc+json",
		"application/grpc-web", "application/grpc-web+proto", "application/grpc-web+json"}, mt)
}

func nativePost(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/skid.v1.") && path.Clean(r.URL.Path) == r.URL.Path && !hasBrowserMeta(r.Header)
}

func unixOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nativePost(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setBrowserHeaders(h http.Header, buildID string) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Skid-Build", buildID)
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'self'; worker-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
}
