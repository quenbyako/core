package grpcclient

import (
	"errors"
	"testing"
	"time"

	"github.com/quenbyako/core"
	logsnoop "go.opentelemetry.io/otel/log/noop"
)

func TestParseGRPCDialer_ReadsKeepaliveAndReconnect(t *testing.T) {
	dialer, err := parseGRPCDialer(t.Context(), "grpc://?keepalive=10s&keepalive_timeout=3s&reconnect_max=2s")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	wrapper := dialer.(*dialerWrapper)
	if wrapper.keepalive.Time != 10*time.Second || wrapper.keepalive.Timeout != 3*time.Second ||
		!wrapper.keepalive.PermitWithoutStream || wrapper.reconnectMax != 2*time.Second {
		t.Errorf("dialer = keepalive %+v, reconnect max %s", wrapper.keepalive, wrapper.reconnectMax)
	}
}

func TestParseGRPCDialer_KeepaliveIsOffWhenUnset(t *testing.T) {
	dialer, err := parseGRPCDialer(t.Context(), "grpc://")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if wrapper := dialer.(*dialerWrapper); wrapper.keepalive.Time != 0 ||
		wrapper.keepalive.PermitWithoutStream {
		t.Errorf("keepalive = %+v, want off", wrapper.keepalive)
	}
}

func TestParseGRPCDialer_RefusesWhatItCannotUse(t *testing.T) {
	for _, raw := range []string{
		"http://?keepalive=10s",
		"grpc://127.0.0.1:5001",
		"grpc://?keepalive=often",
		"grpc://?keepalive_timeout=-3s",
		"grpc://?reconnect_max=soon",
	} {
		if _, err := parseGRPCDialer(t.Context(), raw); err == nil {
			t.Errorf("parse %q: no error", raw)
		}
	}
}

func TestDialer_ClosesWhatIsLeftOpenAndDialsNoMore(t *testing.T) {
	dialer, err := parseGRPCDialer(t.Context(), "grpc://")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	wrapper := dialer.(*dialerWrapper)
	if err := wrapper.Configure(t.Context(), &core.ConfigureData{Logger: logsnoop.NewLoggerProvider()}); err != nil {
		t.Fatalf("Configure: %v", err)
	}

	conn, err := wrapper.Dial("127.0.0.1:50053")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	if err := wrapper.Shutdown(t.Context(), &core.ShutdownData{}); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if err := conn.Close(); err != nil {
		t.Errorf("Close after Shutdown: %v", err)
	}

	if _, err := wrapper.Dial("127.0.0.1:50053"); !errors.Is(err, ErrDialerClosed) {
		t.Errorf("Dial after Shutdown = %v, want ErrDialerClosed", err)
	}
}
