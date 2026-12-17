package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHubURL(t *testing.T) {
	path, err := filepath.Abs("hub.sock")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][3]string{
		{"hub.sock", "https://other", "unix://" + path},
		{"", "unix://hub.sock", "unix://" + path},
		{"", "https://remote/", "https://remote"},
	} {
		if got, err := hubURL(tc[0], tc[1]); err != nil || got != tc[2] {
			t.Fatal(tc, got, err)
		}
	}
}

func TestReadRegularRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := readRegular(path, 1024); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked opening FIFO")
	}
}

type failAfterWriter struct {
	allow int32
	n     atomic.Int32
	buf   bytes.Buffer
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.n.Add(1) > w.allow {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}
func (w *failAfterWriter) Close() error { return nil }

func TestStdioEOFEdgeCases(t *testing.T) {
	const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	runWith := func(ctx context.Context, s *mcp.Server, input string, w io.WriteCloser) error {
		done := make(chan error, 1)
		go func() {
			done <- s.Run(ctx, &stdioTransport{&mcp.IOTransport{Reader: io.NopCloser(strings.NewReader(input)), Writer: w}})
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("stdio transport deadlocked after EOF")
			return nil
		}
	}

	t.Run("cancel_during_drain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		entered, release := make(chan struct{}), make(chan struct{})
		s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "hold"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			close(entered)
			<-release
			return &mcp.CallToolResult{}, nil, nil
		})
		done := make(chan error, 1)
		go func() {
			done <- s.Run(ctx, &stdioTransport{&mcp.IOTransport{
				Reader: io.NopCloser(strings.NewReader(handshake + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hold","arguments":{}}}` + "\n")),
				Writer: &failAfterWriter{allow: 10},
			}})
		}()
		<-entered
		cancel()
		close(release)
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected canceled, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stdio transport ignored cancel during EOF drain")
		}
	})

	t.Run("write_error_multiple_calls", func(t *testing.T) {
		s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		var pings strings.Builder
		pings.WriteString(handshake)
		for i := 2; i <= 5; i++ {
			pings.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('0'+i)) + `,"method":"ping","params":{}}` + "\n")
		}
		if err := runWith(t.Context(), s, pings.String(), &failAfterWriter{allow: 1}); err == nil {
			t.Fatal("expected write error")
		}
	})

	t.Run("duplicate_in_flight_id", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "hold"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			close(entered)
			<-release
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
		w := &failAfterWriter{allow: 10}
		call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hold","arguments":{}}}` + "\n"
		go func() {
			<-entered
			time.Sleep(25 * time.Millisecond)
			close(release)
		}()
		if err := runWith(t.Context(), s, handshake+call+call, w); err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(w.buf.Bytes(), []byte(`"ok"`)) {
			t.Fatalf("missing response: %s", w.buf.String())
		}
	})
}
