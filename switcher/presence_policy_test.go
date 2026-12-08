package switcher

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/packet"
	"github.com/stretchr/testify/require"
)

func newTestPresenceCenter(t *testing.T, out *captureBuffer) *presenceCenter {
	t.Helper()
	return &presenceCenter{
		logger:   logging.From(testLogger(out)),
		sampler:  logging.NewKeyedSampler(1, 1, 64, time.Minute),
		state:    make(map[string]presenceEntry),
		subs:     make(map[uint16]*presenceSub),
		watchers: make(map[string]map[uint16]struct{}),
	}
}

func TestPresenceSubscribeRejectedLogs(t *testing.T) {
	t.Run("invalid domain", func(t *testing.T) {
		var out captureBuffer
		pc := newTestPresenceCenter(t, &out)
		ctx, peer := newContextWithPeerLink(t, 1, "sub", 10)
		require.NoError(t, peer.SetReadTimeout(2*time.Second))

		pc.handleSubscribe(ctx, packet.SubscribeRequest{Op: packet.SubscribeAdd, Domains: []string{"bad domain!"}}, 7)

		f, err := peer.ReadFrame()
		require.NoError(t, err)
		defer f.Release()
		ack := packet.DecodeSubscribeACK(f.Payload())
		require.False(t, ack.OK)
		require.Contains(t, ack.Error, "invalid domain")

		rec := findEvent(t, &out, string(EvSubscribeRejected))
		require.NotNil(t, rec)
		require.Equal(t, "invalid_domain", rec["reason"])
	})

	t.Run("quota", func(t *testing.T) {
		var out captureBuffer
		pc := newTestPresenceCenter(t, &out)
		pc.maxSubscriptions.Store(1)
		ctx, peer := newContextWithPeerLink(t, 2, "sub", 11)
		require.NoError(t, peer.SetReadTimeout(2*time.Second))

		pc.handleSubscribeMsg(presenceMsg{
			kind: presenceEventSubscribe, subCtx: ctx, op: packet.SubscribeAdd,
			domains: []string{"a", "b"}, ackPort: 8,
		})

		f, err := peer.ReadFrame()
		require.NoError(t, err)
		defer f.Release()
		ack := packet.DecodeSubscribeACK(f.Payload())
		require.False(t, ack.OK)
		require.Contains(t, ack.Error, "quota")
		require.Empty(t, pc.subs)

		rec := findEvent(t, &out, string(EvSubscribeRejected))
		require.NotNil(t, rec)
		require.Equal(t, "quota", rec["reason"])
	})

	t.Run("snapshot too large", func(t *testing.T) {
		var out captureBuffer
		pc := newTestPresenceCenter(t, &out)
		ctx, peer := newContextWithPeerLink(t, 3, "sub", 12)
		require.NoError(t, peer.SetReadTimeout(2*time.Second))

		domains := make([]string, 0, 255)
		for i := 0; i < 255; i++ {
			d := fmt.Sprintf("%063d", i)
			domains = append(domains, d)
			pc.state[d] = presenceEntry{online: true, ip: uint16(i + 1), mac: strings.Repeat("m", 255), version: 1}
		}

		pc.handleSubscribeMsg(presenceMsg{
			kind: presenceEventSubscribe, subCtx: ctx, op: packet.SubscribeAdd,
			domains: domains, ackPort: 9,
		})

		f, err := peer.ReadFrame()
		require.NoError(t, err)
		defer f.Release()
		ack := packet.DecodeSubscribeACK(f.Payload())
		require.False(t, ack.OK)
		require.Contains(t, ack.Error, "snapshot too large")
		require.Empty(t, pc.subs, "a rejected snapshot must not apply the subscription")

		rec := findEvent(t, &out, string(EvSubscribeRejected))
		require.NotNil(t, rec)
		require.Equal(t, "snapshot_too_large", rec["reason"])
		require.Positive(t, rec["state_count"])
	})
}

func TestPresenceSubscribeChangedDebug(t *testing.T) {
	var out captureBuffer
	pc := newTestPresenceCenter(t, &out)
	ctx, peer := newContextWithPeerLink(t, 4, "sub", 13)
	require.NoError(t, peer.SetReadTimeout(2*time.Second))

	pc.handleSubscribeMsg(presenceMsg{
		kind: presenceEventSubscribe, subCtx: ctx, op: packet.SubscribeAdd,
		domains: []string{"a"}, ackPort: 10,
	})
	f, err := peer.ReadFrame()
	require.NoError(t, err)
	f.Release()

	require.Equal(t, 1, countEvent(t, &out, string(EvSubscribeChanged)))
}

func TestSubscribeACKEncodedSize(t *testing.T) {
	ack := packet.SubscribeACK{OK: true, States: []packet.PresenceState{
		{Domain: "a", Online: true, IP: 2, Mac: "m", Version: 3},
	}}
	require.Equal(t, len(ack.Encode()), ack.EncodedSize())

	bad := packet.SubscribeACK{OK: false, Error: "boom"}
	require.Equal(t, len(bad.Encode()), bad.EncodedSize())
}
