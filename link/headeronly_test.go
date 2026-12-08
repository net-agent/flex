package link

import (
	"errors"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/require"
)

// TestWSLinkHeaderOnlyFramesDoNotStall covers the regression where Link
// skipped the transport payload call for a zero-length body. WSTransport keeps
// the decoded message cached until that call, so the next ReadHeader used to
// fail with ErrFrameNotConsumed after the first AckPushStreamData/CloseStream.
func TestWSLinkHeaderOnlyFramesDoNotStall(t *testing.T) {
	tests := []struct {
		name    string
		hdr     wire.Header
		wantAck uint16
	}{
		{
			name: "ack push stream data",
			hdr: wire.Header{
				Class: wire.ClassData,
				Cmd:   wire.Cmd(wire.AckPushStreamData),
				Src:   wire.Addr{IP: 2, Port: 1000},
				Dst:   wire.Addr{IP: 1, Port: 80},
				Size:  4096,
			},
			wantAck: 4096,
		},
		{
			name: "close stream",
			hdr: wire.Header{
				Class: wire.ClassControl,
				Cmd:   wire.Cmd(wire.CmdCloseStream),
				Src:   wire.Addr{IP: 2, Port: 1000},
				Dst:   wire.Addr{IP: 1, Port: 80},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := newWSPair(t)
			lnk := NewDirect(NewWS(server))
			peer := NewWS(client)
			t.Cleanup(func() {
				_ = lnk.Close()
				_ = peer.Close()
			})

			require.NoError(t, peer.WriteFrames([]FrameBytes{{Header: encodeHeader(t, tt.hdr)}}))
			f, err := lnk.ReadFrame()
			require.NoError(t, err)
			require.Equal(t, tt.hdr.Cmd, f.Cmd())
			require.Empty(t, f.Payload())
			require.Equal(t, tt.wantAck, f.AckSize())
			f.Release()

			data := encodeHeader(t, wire.Header{
				Class: wire.ClassData,
				Cmd:   wire.Cmd(wire.CmdPushStreamData),
				Src:   tt.hdr.Src,
				Dst:   tt.hdr.Dst,
				Size:  5,
			})
			require.NoError(t, peer.WriteFrames([]FrameBytes{{Header: data, Payload: []byte("hello")}}))
			f, err = lnk.ReadFrame()
			require.NoError(t, err)
			require.Equal(t, "hello", string(f.Payload()))
			f.Release()
		})
	}
}

// TestSecureWSLinkHeaderOnlyFrameDoesNotStall exercises the same path through
// the secure read loop, which is the production WebSocket link setup.
func TestSecureWSLinkHeaderOnlyFrameDoesNotStall(t *testing.T) {
	client, server := newSecureWSLinkPair(t)
	src := wire.Addr{IP: 1, Port: 1000}
	dst := wire.Addr{IP: 7, Port: 80}

	require.NoError(t, client.SendAck(4096, src, dst))
	f, err := server.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, wire.Cmd(wire.AckPushStreamData), f.Cmd())
	require.Empty(t, f.Payload())
	require.Equal(t, uint16(4096), f.AckSize())
	f.Release()

	require.NoError(t, client.SendData(src, dst, []byte("hello")))
	f, err = server.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, "hello", string(f.Payload()))
	f.Release()
}

// TestLinkHeaderOnlyFrameFallbackTransport covers transports that only
// implement ReadPayload: the zero-length drain must go through that method.
func TestLinkHeaderOnlyFrameFallbackTransport(t *testing.T) {
	ack := encodeHeader(t, wire.Header{
		Class: wire.ClassData,
		Cmd:   wire.Cmd(wire.AckPushStreamData),
		Size:  7,
	})
	data := encodeHeader(t, wire.Header{
		Class: wire.ClassData,
		Cmd:   wire.Cmd(wire.CmdPushStreamData),
		Size:  2,
	})
	tr := newScriptTransport(
		FrameBytes{Header: ack},
		FrameBytes{Header: data, Payload: []byte("hi")},
	)
	lnk := NewDirect(tr)
	t.Cleanup(func() { _ = lnk.Close() })

	f, err := lnk.ReadFrame()
	require.NoError(t, err)
	f.Release()

	f, err = lnk.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, "hi", string(f.Payload()))
	f.Release()
}

// TestLinkHeaderOnlyFrameDrainErrors makes sure a failing drain is reported
// instead of being silently ignored.
func TestLinkHeaderOnlyFrameDrainErrors(t *testing.T) {
	hdr := encodeHeader(t, wire.Header{
		Class: wire.ClassData,
		Cmd:   wire.Cmd(wire.AckPushStreamData),
		Size:  1,
	})
	drainErr := errors.New("drain failed")

	t.Run("payload reader error", func(t *testing.T) {
		tr := &intoTransport{
			scriptTransport: newScriptTransport(FrameBytes{Header: hdr}),
			intoErr:         drainErr,
		}
		lnk := NewDirect(tr)
		t.Cleanup(func() { _ = lnk.Close() })

		_, err := lnk.ReadFrame()
		require.ErrorIs(t, err, drainErr)
	})

	t.Run("read payload error", func(t *testing.T) {
		tr := newScriptTransport(FrameBytes{Header: hdr})
		tr.payloadErr = drainErr
		lnk := NewDirect(tr)
		t.Cleanup(func() { _ = lnk.Close() })

		_, err := lnk.ReadFrame()
		require.ErrorIs(t, err, drainErr)
	})
}

// newSecureWSLinkPair performs the v4 handshake over a real WebSocket pair.
func newSecureWSLinkPair(t *testing.T) (*Link, *Link) {
	t.Helper()

	clientConn, serverConn := newWSPair(t)
	dialer := NewDialer(DialConfig{
		PSK:     "test-password",
		Domain:  "client-a",
		KDF:     KDFHKDF,
		Timeout: 5 * time.Second,
	})
	acceptor := NewAcceptor(AcceptConfig{
		PSK:     "test-password",
		KDF:     KDFHKDF,
		Timeout: 5 * time.Second,
	})

	type result struct {
		lnk *Link
		err error
	}
	serverCh := make(chan result, 1)
	go func() {
		pending, _, err := acceptor.Accept(NewWS(serverConn))
		if err != nil {
			serverCh <- result{err: err}
			return
		}
		lnk, err := pending.Respond(7)
		serverCh <- result{lnk: lnk, err: err}
	}()

	client, ip, err := dialer.Dial(NewWS(clientConn))
	require.NoError(t, err)
	require.Equal(t, uint16(7), ip)
	res := <-serverCh
	require.NoError(t, res.err)
	t.Cleanup(func() {
		_ = client.Close()
		_ = res.lnk.Close()
	})
	return client, res.lnk
}
