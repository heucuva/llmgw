package cmd

import (
	"context"
	"net"
)

type memoryListener struct {
	ctx     context.Context
	close   context.CancelFunc
	clients chan net.Conn
}

func newMemoryListener(ctx context.Context) *memoryListener {
	ctx, cancel := context.WithCancel(ctx)
	return &memoryListener{ctx: ctx, close: cancel, clients: make(chan net.Conn)}
}

func (listener *memoryListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "llmgw", Net: "pipe"}
}

func (listener *memoryListener) Close() error {
	listener.close()
	return nil
}

func (listener *memoryListener) Accept() (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case listener.clients <- client:
		return server, nil

	case <-listener.ctx.Done():
		client.Close()
		server.Close()
		return nil, net.ErrClosed
	}
}

func (listener *memoryListener) dial(ctx context.Context, network, address string) (net.Conn, error) {
	select {
	case client := <-listener.clients:
		return client, nil

	case <-ctx.Done():
		return nil, ctx.Err()

	case <-listener.ctx.Done():
		return nil, net.ErrClosed
	}
}
