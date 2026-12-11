package grpcclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/quenbyako/core"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/stats"
)

// Dialer opens clients to targets the program learns only while it runs, such
// as the peers of a cluster. Every client it opens is prepared the same way:
// telemetry from the runtime, and keepalive and reconnect settings from the
// environment value, e.g. "grpc://?keepalive=10s&keepalive_timeout=3s".
type Dialer interface {
	// Dial opens a client of target, given as host:port. The caller closes it.
	Dial(target string) (Conn, error)
}

// Conn is a client a [Dialer] opened; its holder closes it.
type Conn interface {
	Client

	Close() error
}

// ErrDialerClosed is returned by Dial once the runtime shut the dialer down.
var ErrDialerClosed = errors.New("grpc dialer is shut down")

const (
	// QueryKeepalive sets how often a client pings an idle connection; off when
	// unset. gRPC raises anything below 10 seconds to 10 seconds.
	QueryKeepalive = "keepalive"
	// QueryKeepaliveTimeout sets how long a client waits for the answer to a
	// ping before it drops the connection.
	QueryKeepaliveTimeout = "keepalive_timeout"
	// QueryReconnectMax caps the pause between two attempts to reconnect.
	QueryReconnectMax = "reconnect_max"
)

func init() {
	core.RegisterEnvParser(parseGRPCDialer)
}

type dialerWrapper struct {
	log *slog.Logger

	keepalive    keepalive.ClientParameters
	reconnectMax time.Duration
	options      []grpc.DialOption

	mu     sync.Mutex
	open   map[*dialedConn]struct{}
	closed bool
}

var _ core.EnvParam = (*dialerWrapper)(nil)
var _ Dialer = (*dialerWrapper)(nil)

func parseGRPCDialer(ctx context.Context, v string) (Dialer, error) {
	v = setDefaultScheme(v, "grpc")

	u, err := url.Parse(v)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "grpc" {
		return nil, fmt.Errorf("unsupported gRPC dialer scheme %q", u.Scheme)
	}
	if u.Host != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("gRPC dialer takes no target, got %q", v)
	}

	query := u.Query()

	every, err := queryDuration(query, QueryKeepalive)
	if err != nil {
		return nil, err
	}
	timeout, err := queryDuration(query, QueryKeepaliveTimeout)
	if err != nil {
		return nil, err
	}
	reconnectMax, err := queryDuration(query, QueryReconnectMax)
	if err != nil {
		return nil, err
	}

	return &dialerWrapper{
		keepalive: keepalive.ClientParameters{
			Time:                every,
			Timeout:             timeout,
			PermitWithoutStream: every > 0,
		},
		reconnectMax: reconnectMax,
		open:         make(map[*dialedConn]struct{}),
	}, nil
}

func queryDuration(query url.Values, key string) (time.Duration, error) {
	raw := query.Get(key)
	if raw == "" {
		return 0, nil
	}

	value, err := time.ParseDuration(raw)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("invalid gRPC dialer %s %q", key, raw)
	}

	return value, nil
}

func (d *dialerWrapper) Configure(ctx context.Context, data *core.ConfigureData) error {
	d.log = otelslog.NewLogger("grpcdialer", otelslog.WithLoggerProvider(data.Logger))

	d.options = []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(clientStats(data)),
	}
	if d.keepalive.Time > 0 {
		d.options = append(d.options, grpc.WithKeepaliveParams(d.keepalive))
	}
	if d.reconnectMax > 0 {
		config := backoff.DefaultConfig
		config.MaxDelay = d.reconnectMax
		d.options = append(d.options, grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           config,
			MinConnectTimeout: min(d.reconnectMax, defaultMinConnectTimeout),
		}))
	}

	return nil
}

// defaultMinConnectTimeout is the gRPC default, kept unless a shorter reconnect
// cap asks for less.
const defaultMinConnectTimeout = 20 * time.Second

func clientStats(data *core.ConfigureData) stats.Handler {
	var opts []otelgrpc.Option
	if data.Metric != nil {
		opts = append(opts, otelgrpc.WithMeterProvider(data.Metric))
	}
	if data.Trace != nil {
		opts = append(opts, otelgrpc.WithTracerProvider(data.Trace))
	}

	return otelgrpc.NewClientHandler(opts...)
}

func (d *dialerWrapper) Acquire(ctx context.Context, data *core.AcquireData) error {
	return nil
}

// Shutdown closes the clients their holders left open.
func (d *dialerWrapper) Shutdown(ctx context.Context, data *core.ShutdownData) error {
	d.mu.Lock()
	d.closed = true
	open := make([]*dialedConn, 0, len(d.open))
	for conn := range d.open {
		open = append(open, conn)
	}
	clear(d.open)
	d.mu.Unlock()

	var errs []error
	for _, conn := range open {
		errs = append(errs, conn.Close())
	}

	return errors.Join(errs...)
}

func (d *dialerWrapper) Dial(target string) (Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, ErrDialerClosed
	}

	conn, err := grpc.NewClient(target, d.options...)
	if err != nil {
		return nil, fmt.Errorf("dialing %q: %w", target, err)
	}

	parsed, err := parseGRPCClient(context.Background(), target)
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("parsing %q: %w", target, err)
	}

	dialed := &dialedConn{dialer: d, conn: conn, target: parsed.BaseTarget()}
	d.open[dialed] = struct{}{}

	return dialed, nil
}

func (d *dialerWrapper) forget(conn *dialedConn) {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.open, conn)
}

// dialedConn is a client the dialer opened; the dialer forgets it once its
// holder closes it.
type dialedConn struct {
	dialer *dialerWrapper
	conn   *grpc.ClientConn
	target resolver.Target

	once sync.Once
	err  error
}

var _ Conn = (*dialedConn)(nil)

func (c *dialedConn) Invoke(ctx context.Context, method string, args any, reply any, opts ...grpc.CallOption) error {
	return c.conn.Invoke(ctx, method, args, reply, opts...)
}

func (c *dialedConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.conn.NewStream(ctx, desc, method, opts...)
}

func (c *dialedConn) BaseTarget() resolver.Target { return c.target }

// Close closes the client once; later calls return what the first one did.
func (c *dialedConn) Close() error {
	c.once.Do(func() {
		c.dialer.forget(c)
		c.err = c.conn.Close()
	})

	return c.err
}
