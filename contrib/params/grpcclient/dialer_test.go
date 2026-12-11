package grpcclient_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/quenbyako/core"
	"github.com/quenbyako/core/contrib/params/grpc"
	"github.com/quenbyako/core/contrib/runtime"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"

	. "github.com/quenbyako/core/contrib/params/grpcclient"
)

// A dialer opens a client of an address known only at run time; the client
// calls the server and closes once, whatever its holder repeats.
func TestDialer_OpensAClientOfAnyTarget(t *testing.T) {
	t.Parallel()

	type Config struct {
		core.UnimplementedActionConfig

		Server grpc.Server `env:"GRPC_SERVER"`
		Dialer Dialer      `env:"GRPC_DIALER"`
	}

	cmd := runtime.Run(func(ctx context.Context, appCtx core.AppContext[Config]) core.ExitCode {
		innerCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var wg sync.WaitGroup
		wg.Go(func() { appCtx.Config().Server.Serve(innerCtx) })

		conn, err := appCtx.Config().Dialer.Dial("127.0.0.1:50052")
		if err != nil {
			t.Errorf("Dial: %v", err)
			return 1
		}

		stream, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
		if err != nil {
			t.Errorf("failed to create reflection client: %v", err)
			return 1
		}
		stream.CloseSend()

		for {
			_, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Errorf("failed to receive reflection response: %v", err)
				return 1
			}
		}

		if err := conn.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Errorf("second Close: %v", err)
		}

		cancel()

		wg.Wait()
		return 0
	})

	ctx := runtime.WithEnvContext(t.Context(), map[string]string{
		"GRPC_SERVER": "grpc://127.0.0.1:50052",
		"GRPC_DIALER": "grpc://?keepalive=10s&keepalive_timeout=3s&reconnect_max=2s",
	})

	cmd(ctx, []string{})
}
