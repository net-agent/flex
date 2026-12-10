package node

import (
	"context"
	"errors"
	"io"
	"net"

	"github.com/net-agent/flex/v4/link"
)

// callOnNode 在"当前可用的 Node"上执行一次操作，并在 Node 于执行过程中断开时
// 等待下一代连接后重试。ctx 约束整个等待+执行过程；Session 关闭时返回
// ErrSessionClosed，ctx 先结束时返回 ctx.Err()。
//
// 重试只针对底层连接已消亡的情况（nodeGone）。对端拒绝、协议超时、地址非法
// 等业务错误原样返回，避免把服务器拒绝放大成重连风暴。
func callOnNode[T any](m *connManager, ctx context.Context, fn func(*Node) (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		n, err := m.waitNodeContext(ctx)
		if err != nil {
			return zero, err
		}
		v, err := fn(n)
		if err == nil {
			return v, nil
		}
		if !nodeGone(n, err) {
			return zero, err
		}
		if _, err := m.waitNodeAfter(ctx, n); err != nil {
			return zero, err
		}
	}
}

// nodeGone 判断错误是否来自"当前 Node 连接已不可用"。
// 它只用于区分"需要等下一代"与"对端明确拒绝/超时"；不要让业务错误进入
// 重试路径，否则上层就没有办法做 fail-fast 决策。
func nodeGone(n *Node, err error) bool {
	if n == nil {
		return true
	}
	select {
	case <-n.done:
		return true
	default:
	}
	return errors.Is(err, errNodeClosed) ||
		errors.Is(err, ErrNodeIsStopped) ||
		errors.Is(err, ErrWriterIsNil) ||
		errors.Is(err, link.ErrWriterClosed) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe)
}
