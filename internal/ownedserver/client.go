// Package ownedserver starts dedicated loopback servers and verifies the
// server end of connected sockets before sending any application bytes.
package ownedserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

func Client(pid int, address string, done <-chan struct{}) *http.Client {
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != address {
			return nil, errors.New("unexpected local runtime address")
		}

		conn, err := new(net.Dialer).DialContext(ctx, "tcp4", address)
		if err != nil {
			return nil, err
		}

		server, client := conn.RemoteAddr().(*net.TCPAddr), conn.LocalAddr().(*net.TCPAddr)
		// The handshake may finish before accept creates the server descriptor.
		for range 10 {
			if owns(ctx, pid, server, client) {
				select {
				case <-done:
					conn.Close()
					return nil, errors.New("local runtime exited")
				default:
					return conn, nil
				}
			}

			select {
			case <-ctx.Done():
				conn.Close()
				return nil, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}

		conn.Close()
		return nil, errors.New("cannot confirm runtime connection ownership")
	}

	return &http.Client{
		Transport:     &http.Transport{DialContext: dial, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
