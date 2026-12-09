package transports

import (
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/quic-go/quic-go"
	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/v3/pkg/types"
	"github.com/zishang520/socket.io/v3/pkg/webtransport"
)

func TestWebTransportReadErrorClassification(t *testing.T) {
	for _, test := range []struct {
		name        string
		err         error
		normalClose bool
	}{
		{"wrapped_normal_session", fmt.Errorf("read: %w", &wt.SessionError{ErrorCode: 0}), true},
		{"failed_session", &wt.SessionError{ErrorCode: 37}, false},
		{"canceled_stream", &wt.StreamError{ErrorCode: 0}, false},
		// QUIC ApplicationError already unwraps net.ErrClosed. Preserve this
		// existing classification independently of the new SessionError rule.
		{"quic_closed_connection", &quic.ApplicationError{ErrorCode: 0}, true},
		{"stream_fin", &webtransport.CloseError{Code: webtransport.CloseAbnormalClosure}, true},
		{"closed_connection", net.ErrClosed, true},
		{"read_failure", errors.New("read failed"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := MakeWebTransport().(*webTransport)
			transport.session = &types.WebTransportConn{EventEmitter: types.NewEventEmitter()}
			closes, failures := 0, 0
			_ = transport.session.On("close", func(...any) { closes++ })
			_ = transport.session.On("error", func(args ...any) {
				failures++
				if args[0] != test.err {
					t.Errorf("error identity changed: %v", args[0])
				}
			})
			transport.onReadError(test.err)
			wantFailures := 1
			if test.normalClose {
				wantFailures = 0
			}
			if closes != 0 || failures != wantFailures {
				t.Fatalf("close=%d errors=%d, want close=0 errors=%d", closes, failures, wantFailures)
			}
		})
	}
}
