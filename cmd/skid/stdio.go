package main

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK cancels outstanding calls when Read returns EOF. Give piped
// commands one second to drain their replies first.
type stdioTransport struct{ mcp.Transport }

func (t *stdioTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	base := t.Transport
	if base == nil {
		base = &mcp.StdioTransport{}
	}
	conn, err := base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &stdioConn{
		Connection: conn,
		ctx:        ctx,
		pending:    map[jsonrpc.ID]struct{}{},
		wake:       make(chan struct{}, 1),
	}, nil
}

type stdioConn struct {
	mcp.Connection
	ctx     context.Context
	mu      sync.Mutex
	pending map[jsonrpc.ID]struct{}
	aborted bool
	wake    chan struct{}
}

func (c *stdioConn) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *stdioConn) Read(context.Context) (jsonrpc.Message, error) {
	// The SDK detaches its reader context. Use Run's context for SIGTERM.
	msg, err := c.Connection.Read(c.ctx)
	if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
		c.mu.Lock()
		c.pending[req.ID] = struct{}{}
		c.mu.Unlock()
	}
	if errors.Is(err, io.EOF) {
		grace := time.After(time.Second)
		for {
			c.mu.Lock()
			done := len(c.pending) == 0 || c.aborted
			c.mu.Unlock()
			if done {
				break
			}
			select {
			case <-grace:
				return msg, err
			case <-c.wake:
			case <-c.ctx.Done():
				return msg, err
			}
		}
	}
	return msg, err
}

func (c *stdioConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	err := c.Connection.Write(ctx, msg)
	c.mu.Lock()
	if resp, ok := msg.(*jsonrpc.Response); ok {
		delete(c.pending, resp.ID)
	}
	if err != nil {
		c.aborted = true
	}
	done := len(c.pending) == 0 || c.aborted
	c.mu.Unlock()
	if done {
		c.signal()
	}
	return err
}

func (c *stdioConn) Close() error {
	c.mu.Lock()
	c.aborted = true
	c.mu.Unlock()
	c.signal()
	return c.Connection.Close()
}
