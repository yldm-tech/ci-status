package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// refused is the error a dial to a closed port or a packet dropped by a not yet programmed NetworkPolicy produces, wrapped the way pgx wraps it.
func refused() error {
	return fmt.Errorf("failed to connect: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

func TestPingUntilReadyRetriesARefusedDial(t *testing.T) {
	calls := 0
	err := pingUntilReady(context.Background(), func(context.Context) error {
		calls++
		if calls < 3 {
			return refused()
		}
		return nil
	}, time.Millisecond, time.Second)
	if err != nil {
		t.Fatalf("pingUntilReady error = %v, want nil once the database answers", err)
	}
	if calls != 3 {
		t.Errorf("pings = %d, want 3", calls)
	}
}

func TestPingUntilReadyReturnsOtherErrorsAtOnce(t *testing.T) {
	calls := 0
	auth := errors.New("FATAL: password authentication failed")
	err := pingUntilReady(context.Background(), func(context.Context) error {
		calls++
		return auth
	}, time.Millisecond, time.Second)
	if !errors.Is(err, auth) {
		t.Fatalf("pingUntilReady error = %v, want the authentication error", err)
	}
	if calls != 1 {
		t.Errorf("pings = %d, want 1: an error that waiting cannot fix is not retried", calls)
	}
}

func TestPingUntilReadyGivesUpAfterTheBudget(t *testing.T) {
	calls := 0
	err := pingUntilReady(context.Background(), func(context.Context) error {
		calls++
		return refused()
	}, time.Millisecond, 20*time.Millisecond)
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("pingUntilReady error = %v, want the last dial error", err)
	}
	if calls < 2 {
		t.Errorf("pings = %d, want retries before giving up", calls)
	}
}

func TestPingUntilReadyStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := pingUntilReady(ctx, func(context.Context) error { return refused() }, time.Hour, time.Hour)
	if err == nil {
		t.Fatal("pingUntilReady error = nil, want an error after the context ended")
	}
}

func TestPingUntilReadyRetriesARealRefusedDial(t *testing.T) {
	// A port nothing listens on, so the dial is refused the way a not yet reachable database refuses it; this checks that pgx's error still carries the *net.OpError the retry depends on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@"+addr+"/none?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()
	calls := 0
	err = pingUntilReady(context.Background(), func(ctx context.Context) error {
		calls++
		return pool.Ping(ctx)
	}, 10*time.Millisecond, 200*time.Millisecond)
	if err == nil {
		t.Fatal("pingUntilReady error = nil, want the refused dial")
	}
	if calls < 2 {
		t.Errorf("pings = %d, want a refused dial retried; error = %v", calls, err)
	}
}
