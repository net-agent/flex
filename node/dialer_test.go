package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/pending"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runEchoForListener(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go io.Copy(c, c)
	}
}

func TestDial(t *testing.T) {
	port := uint16(80)
	payloadSize := 1024 * 1024 * 64
	node1, node2 := Pipe("test1", "test2")

	// 第一步：监听端口
	l, err := node1.Listen(port)
	assert.Nil(t, err, "listen port should ok")

	// 第二步：创建简单echo服务
	go runEchoForListener(l)

	// 第三步：从客户端创建连接
	conn, err := node2.DialIP(node1.GetIP(), port)
	assert.Nil(t, err, "dial ip should ok")
	defer conn.Close()

	// 第四步：准备客户端数据
	payload := make([]byte, payloadSize)
	rand.Read(payload)

	// 第五步：将数据发送至服务端
	var writerGroup sync.WaitGroup
	writerGroup.Add(1)
	go func() {
		defer writerGroup.Done()
		n, err := conn.Write(payload)
		assert.Nil(t, err, "write payload should ok")
		assert.Equal(t, n, len(payload), "write size should ok")
	}()

	// 第六步，读取服务端返回的数据，并校验正确性
	resp := make([]byte, payloadSize)
	_, err = io.ReadFull(conn, resp)
	assert.Nil(t, err, "read payload should ok")
	assert.True(t, bytes.Equal(payload, resp), "resp should equal to payload")

	writerGroup.Wait()
}

// TestDialConcurrency 多stream并发下的传输测试
func TestDialConcurrency(t *testing.T) {
	n1, n2 := Pipe("test1", "test2")
	port := uint16(80)
	l, err := n2.Listen(port)
	assert.Nil(t, err, "listen should be ok")
	go runEchoForListener(l)

	sizes := []int{
		10,
		1024 * 1024 * 64,
		1024 * 1024 * 64,
		1024 * 1024 * 64,
		1024 * 1024 * 64,
		0,
		1,
		10,
		1024,
		1024 * 1024,
	}

	var wg sync.WaitGroup
	for _, size := range sizes {
		wg.Add(1)
		go func(size int) {
			defer wg.Done()

			payload := make([]byte, size)
			rand.Read(payload) // 随机填充

			// DialDomain需要服务端配合
			c, err := n1.DialIP(n2.GetIP(), port)
			assert.Nil(t, err, "dial should be ok")
			go func() {
				n, err := c.Write(payload)
				assert.Nil(t, err, "write should be ok")
				assert.Equal(t, n, size, "")
			}()

			result := make([]byte, size)
			n, err := io.ReadFull(c, result)
			assert.Nil(t, err, "ReadFull should be ok")
			assert.Equal(t, n, size, "read size equal")
			assert.True(t, bytes.Equal(result, payload), "result should equal to payload")

			c.Close()
		}(size)
	}

	wg.Wait()
	n1.Close()
	n2.Close()
}

func TestDialAddr(t *testing.T) {
	n1, n2 := Pipe("test1", "test2")
	assert.NotNil(t, n1, "node should not be nil")
	assert.NotNil(t, n2, "node should not be nil")

	port := uint16(80)
	l, err := n2.Listen(port)
	assert.Nil(t, err, "listen should be ok")
	go runEchoForListener(l)

	_, err = n1.Dial("test2:80")
	assert.Nil(t, err, "dial with domain")

	_, err = n1.Dial("test2:1080")
	assert.NotNil(t, err, "test dial error")

	// cover: 测试Dial/parseAddress err
	_, err = n1.Dial("invalidaddr")
	assert.NotNil(t, err, "cover test: Dial/parseAddress")

	// cover: 测试DialDomain/DialIP branch
	_, err = n2.Dial("local:80")
	assert.Nil(t, err, "dial local should be ok")
}

func TestPing(t *testing.T) {
	n1, _ := Pipe("test1", "test2")

	_, err := n1.PingDomain("invaliddomain", time.Second)
	if err == nil {
		t.Error("unexpected nil error")
		return
	}

	d, err := n1.PingDomain("test2", time.Second)
	if err != nil {
		t.Error(err)
		return
	}

	log.Printf("ping domain duration=%v\n", d)
}

func Test_parseAddress(t *testing.T) {
	type args struct {
		addr string
	}
	tests := []struct {
		name         string
		args         args
		wantIsDomain bool
		wantDomain   string
		wantIP       uint16
		wantPort     uint16
		wantErr      bool
	}{
		{"split host port failed", args{"invalidhostport"}, false, "", 0, 0, true},
		{"invalid port1", args{"test:a123"}, false, "", 0, 0, true},
		{"invalid port2", args{"test:"}, false, "", 0, 0, true},
		{"port out of range", args{"test:-1"}, false, "", 0, 0, true},
		{"port out of range", args{"test:65536"}, false, "", 0, 0, true},
		{"invalid ip number", args{"-1:100"}, false, "", 0, 100, true},
		{"invalid ip number", args{fmt.Sprintf("%v:100", int(packet.MaxIP)+1)}, false, "", 0, 100, true},
		{"domain address", args{"testdomain:1080"}, true, "testdomain", 0, 1080, false},
		{"ip address", args{"1001:443"}, false, "", 1001, 443, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotIsDomain, gotDomain, gotIP, gotPort, err := parseAddress(tt.args.addr)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseAddress() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if gotIsDomain != tt.wantIsDomain {
				t.Errorf("parseAddress() gotIsDomain = %v, want %v", gotIsDomain, tt.wantIsDomain)
			}
			if gotDomain != tt.wantDomain {
				t.Errorf("parseAddress() gotDomain = %v, want %v", gotDomain, tt.wantDomain)
			}
			if gotIP != tt.wantIP {
				t.Errorf("parseAddress() gotIP = %v, want %v", gotIP, tt.wantIP)
			}
			if gotPort != tt.wantPort {
				t.Errorf("parseAddress() gotPort = %v, want %v", gotPort, tt.wantPort)
			}
		})
	}
}

func TestDialRemoteDomain(t *testing.T) {
	n1, n2 := Pipe("test1", "test2")
	defer n1.Close()
	defer n2.Close()

	port := uint16(80)
	l, err := n2.Listen(port)
	assert.Nil(t, err, "listen should be ok")
	go runEchoForListener(l)

	// DialDomain：remoteDomain 应取 payload 中编码的域名
	s1, err := n1.Dial("test2:80")
	assert.Nil(t, err, "dial domain should be ok")
	assert.Equal(t, "test2", s1.GetState().RemoteDomain, "remote domain should come from open-stream request")
	s1.Close()

	// DialIP：payload 中无域名，应回退为对端 IP 字符串
	s2, err := n1.DialIP(n2.GetIP(), port)
	assert.Nil(t, err, "dial ip should be ok")
	assert.Equal(t, "2", s2.GetState().RemoteDomain, "remote domain should fallback to remote ip")
	s2.Close()

	// 本地回环（local）：应回退为本节点域名
	s3, err := n2.Dial("local:80")
	assert.Nil(t, err, "dial local should be ok")
	assert.Equal(t, "test2", s3.GetState().RemoteDomain, "remote domain should fallback to local domain")
	s3.Close()
}

func TestHandleAckOpen(t *testing.T) {
	n := New(nil)
	defer n.Close()
	n.SetDetachRetention(0)
	n.SetDomain("test1")
	n.SetIP(1)

	// branch: unsolicited ack (no pending request) is reclaimed immediately
	src, dst := wire.Addr{IP: 2, Port: 100}, wire.Addr{IP: 1, Port: 1000}
	f, err := wire.NewControl(wire.AckOpenStream, src, dst, nil)
	require.NoError(t, err)
	sid := f.SID().Uint64()
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	_, err = n.streamHub.getStream(sid)
	assert.ErrorIs(t, err, errStreamNotFound, "late ack must not leave an orphan stream")

	// branch: ok
	ch, err := n.dialer.pending.Register(dst.Port)
	require.NoError(t, err)
	f, err = wire.NewControl(wire.AckOpenStream, src, dst, nil)
	require.NoError(t, err)
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	res := <-ch
	require.NoError(t, res.Err)
	require.NotNil(t, res.Val)
	_, err = n.streamHub.getStream(sid)
	require.NoError(t, err, "accepted ack must attach the stream")

	// branch: duplicate SID -> attach fails
	ch, err = n.dialer.pending.Register(dst.Port)
	require.NoError(t, err)
	f, err = wire.NewControl(wire.AckOpenStream, src, dst, nil)
	require.NoError(t, err)
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	res = <-ch
	assert.ErrorIs(t, res.Err, ErrSidIsAttached)

	// branch: duplicate SID without a waiter -> attach error is dropped
	f, err = wire.NewControl(wire.AckOpenStream, src, dst, nil)
	require.NoError(t, err)
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	assert.Equal(t, 0, n.dialer.pending.Len())

	// branch: rejected ack
	src2, dst2 := wire.Addr{IP: 2, Port: 101}, wire.Addr{IP: 1, Port: 1001}
	ch, err = n.dialer.pending.Register(dst2.Port)
	require.NoError(t, err)
	f, err = wire.NewControl(wire.AckOpenStream, src2, dst2, []byte("denied"))
	require.NoError(t, err)
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	res = <-ch
	assert.EqualError(t, res.Err, "denied")

	// branch: rejected ack without a waiter -> the error is logged and dropped
	f, err = wire.NewControl(wire.AckOpenStream, wire.Addr{IP: 2, Port: 102}, wire.Addr{IP: 1, Port: 1002}, []byte("denied"))
	require.NoError(t, err)
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	assert.Equal(t, 0, n.dialer.pending.Len())
}

func TestHandleAckOpen_LateAckDoesNotLeakStream(t *testing.T) {
	h := &captureHandler{}
	n := New(nil)
	n.SetDetachRetention(0)
	n.SetDomain("test1")
	n.SetIP(1)
	n.SetLogger(slog.New(h))
	defer n.Close()

	ack := packet.OpenStreamACK{OK: true, WindowSize: 1024}
	f, err := wire.NewControl(
		wire.AckOpenStream,
		wire.Addr{IP: 2, Port: 80},
		wire.Addr{IP: 1, Port: 1000}, // evKey = Dst.Port = 1000 (not registered)
		ack.Encode(),
	)
	require.NoError(t, err)
	sid := f.SID().Uint64()
	require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))

	_, err = n.streamHub.getStream(sid)
	assert.Equal(t, errStreamNotFound, err, "late ack should not leave an attached orphan stream")
	assert.False(t, h.contains("release port failed"), "late ack must not release the port twice")
}

// A peer can send unsolicited AckOpenStream frames at frame rate. The rejected
// path used to Warn for every frame; the dialer gate must emit at most one Warn
// per second and report how many it suppressed.
func TestHandleAckOpen_UnsolicitedWarnSampled(t *testing.T) {
	h := &captureHandler{}
	n := New(nil)
	n.SetLogger(slog.New(h))
	defer n.Close()

	ack := packet.OpenStreamACK{Error: "denied"}
	send := func(i int) {
		t.Helper()
		f, err := wire.NewControl(
			wire.AckOpenStream,
			wire.Addr{IP: 2, Port: uint16(100 + i)},
			wire.Addr{IP: 1, Port: uint16(1000 + i)}, // no pending waiter
			ack.Encode(),
		)
		require.NoError(t, err)
		require.NoError(t, n.dialer.handleAckOpenStreamFrame(f))
	}

	ackWarns := func() []captureRecord {
		var out []captureRecord
		for _, rec := range h.snapshot() {
			if rec.level == slog.LevelWarn && rec.attrs["event"] == string(evProtocolViolation) {
				out = append(out, rec)
			}
		}
		return out
	}

	for i := 0; i < 5; i++ {
		send(i)
	}
	recs := ackWarns()
	require.Len(t, recs, 1, "a burst of unsolicited acks must emit exactly one Warn")
	assert.Equal(t, "dispatch ack-msg failed", recs[0].msg)
	assert.Equal(t, "ack_complete_failed", recs[0].attrs["reason"])
	assert.Equal(t, string(logging.ScopeControl), recs[0].attrs["scope"], "the stream was never attached")
	assert.Equal(t, string(logging.ComponentNode), recs[0].attrs["component"])
	assert.Equal(t, "0", recs[0].attrs["suppressed"])

	// After the one-second window the next record reports the suppressed count.
	time.Sleep(1100 * time.Millisecond)
	send(5)
	recs = ackWarns()
	require.Len(t, recs, 2)
	assert.Equal(t, "4", recs[1].attrs["suppressed"])
}

func TestDialStreamReleasesPortOnClose(t *testing.T) {
	n1, n2 := Pipe("test1", "test2")
	defer n1.Close()
	defer n2.Close()
	n1.SetDetachRetention(0) // release the local port as soon as the stream detaches

	l, err := n2.Listen(80)
	require.NoError(t, err)
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()

	s, err := n1.Dial("test2:80")
	require.NoError(t, err)
	require.Equal(t, 1, n1.dialer.portm.InUse(), "dialed stream must own its local port")

	require.NoError(t, s.Close())
	require.Eventually(t, func() bool {
		return n1.dialer.portm.InUse() == 0
	}, 2*time.Second, 10*time.Millisecond, "local port must be released when the stream detaches")
}

func TestDialPayloadPendingAlreadyRegistered(t *testing.T) {
	portm, err := idpool.New(1, 2)
	require.NoError(t, err)

	c1, _ := net.Pipe()
	pc := packet.NewWithConn(c1)
	pc.SetWriteTimeout(time.Millisecond * 100)
	n := New(pc)
	defer n.Close()

	d1 := newDialer(n, portm)

	// Pre-register the first port so the pending registration fails.
	_, err = d1.pending.Register(1)
	require.NoError(t, err)

	_, err = d1.dialPayload(context.Background(), wire.Addr{IP: 0}, nil, "")
	assert.Equal(t, pending.ErrAlreadyRegistered, err)

	// Exhaust the pool: allocation must fail before sending.
	for {
		if _, err = portm.Allocate(); err != nil {
			break
		}
	}
	_, err = d1.dialPayload(context.Background(), wire.Addr{IP: 0}, nil, "")
	assert.ErrorIs(t, err, idpool.ErrPoolExhausted)
}

func TestDialPayloadTimeoutAndWriteFailed(t *testing.T) {
	portm, err := idpool.New(1, 20)
	require.NoError(t, err)

	c1, _ := net.Pipe()
	pc := packet.NewWithConn(c1)
	pc.SetWriteTimeout(time.Millisecond * 100)
	n := New(pc)
	defer n.Close()

	d1 := newDialer(n, portm)
	d1.SetDialTimeout(time.Millisecond * 100)

	// dst IP 0 routes locally; no dispatcher is running, so the request is
	// dropped and the dial waits until its timeout.
	_, err = d1.dialPayload(context.Background(), wire.Addr{IP: 0}, nil, "")
	assert.ErrorIs(t, err, ErrWaitResponseTimeout)

	// dst IP 1 goes through the link; the pipe peer never reads, so the write
	// times out.
	_, err = d1.dialPayload(context.Background(), wire.Addr{IP: 1}, nil, "")
	assert.ErrorIs(t, err, ErrWriteDialPbufFailed)
}
