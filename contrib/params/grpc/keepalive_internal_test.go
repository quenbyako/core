package grpc

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// A client that pings every 10 seconds, the most gRPC allows, keeps its idle
// connection: without the policy the server answers the fourth ping with
// GOAWAY "too_many_pings" and drops it.
func TestServer_KeepsAClientThatPingsEveryTenSeconds(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for four keepalive pings")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := newGRPCServer(slog.DiscardHandler, metricnoop.NewMeterProvider(), tracenoop.NewTracerProvider())
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                10 * time.Second,
			Timeout:             3 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	conn.Connect()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for state := conn.GetState(); state != connectivity.Ready; state = conn.GetState() {
		if !conn.WaitForStateChange(ctx, state) {
			t.Fatalf("connection never got ready, last state %s", state)
		}
	}

	watch, stop := context.WithTimeout(t.Context(), 50*time.Second)
	defer stop()

	if conn.WaitForStateChange(watch, connectivity.Ready) {
		t.Errorf("connection left READY for %s while it pinged every 10 seconds", conn.GetState())
	}
}
