package node

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/packet"
)

// presenceDeps 是 presenceState 获取节点与连接代数的入口，由 Session 装配。
type presenceDeps struct {
	waitNode    func() (*Node, error) // 冷启动语义复用 Session.waitNode
	currentNode func() *Node
	epoch       func() uint64
	logger      *logging.Logger
}

// presenceState 维护 Session 级 presence 订阅意图与本地视图。
// 订阅意图跨重连存活；view 由订阅快照与后续事件增量维护。
// 它不持有 Session：节点获取、连接代数与日志通过 presenceDeps 注入。
type presenceState struct {
	deps presenceDeps

	mu        sync.RWMutex
	watched   map[string]struct{}
	handler   func(packet.PresenceEvent)
	view      PresenceView
	viewEpoch uint64   // 由 mu 保护
	resyncing sync.Map // domain → struct{}，缺口重同步去重
}

func newPresenceState(deps presenceDeps) *presenceState {
	if deps.logger == nil {
		deps.logger = logging.From(slog.Default())
	}
	return &presenceState{
		deps:    deps,
		watched: make(map[string]struct{}),
	}
}

func (p *presenceState) setLogger(l *logging.Logger) {
	p.mu.Lock()
	p.deps.logger = l
	p.mu.Unlock()
}

func (p *presenceState) log() *logging.Logger {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.deps.logger
}

// watch 记录订阅意图并获取一次快照。调用方负责参数校验与触发连接。
func (p *presenceState) watch(timeout time.Duration, domains ...string) ([]packet.PresenceState, error) {
	p.mu.Lock()
	for _, d := range domains {
		p.watched[d] = struct{}{}
	}
	p.mu.Unlock()

	n, err := p.deps.waitNode()
	if err != nil {
		return nil, err
	}
	states, err := n.Watch(timeout, domains...)
	if err != nil {
		return nil, err
	}
	p.applySnapshot(states)
	return states, nil
}

// unwatch 删除订阅意图并通知当前节点。离线时只删除意图。
func (p *presenceState) unwatch(timeout time.Duration, domains ...string) error {
	p.mu.Lock()
	for _, d := range domains {
		delete(p.watched, d)
	}
	p.mu.Unlock()

	n := p.deps.currentNode()
	if n == nil {
		return ErrSessionDisconnected
	}
	if err := n.Unwatch(timeout, domains...); err != nil {
		return err
	}
	p.view.remove(domains...)
	return nil
}

// setHandler 设置 presence 事件回调，可在运行期间替换。
// 回调在 dispatcher 的 cmd goroutine 中同步执行，不得阻塞。
func (p *presenceState) setHandler(fn func(packet.PresenceEvent)) {
	p.mu.Lock()
	p.handler = fn
	p.mu.Unlock()
}

func (p *presenceState) get(domain string) (packet.PresenceState, bool) {
	return p.view.get(domain)
}

func (p *presenceState) list() []packet.PresenceState {
	return p.view.list()
}

// dispatch 接收当前 Node 推送的 presence 事件：先维护本地视图
// （stale 丢弃、缺口触发重同步），再投递给用户 handler。
func (p *presenceState) dispatch(ev packet.PresenceEvent) {
	applied, gap := p.view.applyEvent(ev)
	if gap {
		p.logAt(slog.LevelWarn, modulePresence, evPresenceGap,
			"presence event gap detected, resync",
			"domain", logging.Field(ev.Domain), "version", ev.Version)
		go p.resync(ev.Domain)
		return
	}
	if !applied {
		return
	}
	p.mu.RLock()
	fn := p.handler
	p.mu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

// resync 通过当前 Node 对指定域名做一次 Watch 重同步（自愈兜底）。
func (p *presenceState) resync(domain string) {
	n := p.deps.currentNode()
	if n == nil {
		return
	}
	states, err := n.Watch(time.Second*5, domain)
	if err != nil {
		p.logAt(slog.LevelWarn, modulePresence, evPresenceResyncFail,
			"presence resync failed", "domain", logging.Field(domain), "error", err)
		return
	}
	p.applySnapshot(states)
	p.logAt(slog.LevelDebug, modulePresence, evPresenceResync,
		"presence resync completed", "domain", logging.Field(domain))
}

// applySnapshot 应用一次订阅快照。
// 跨连接（epoch 变化）时使用权威重置：switcher 重启或离线条目淘汰会让
// version 归零，此时必须接受更小的版本号。
// 同一条连接内使用版本单调应用：快照与事件在线上有序，但 ACK 唤醒的
// goroutine 可能晚于后续事件执行，强行重置会让已经应用的新事件回滚。
func (p *presenceState) applySnapshot(states []packet.PresenceState) {
	epoch := p.deps.epoch()
	p.mu.Lock()
	if p.viewEpoch != epoch {
		p.view.resetSnapshot(states)
		p.viewEpoch = epoch
	} else {
		p.view.applySnapshot(states)
	}
	p.mu.Unlock()
}

// onNodeOnline 在重连成功后恢复全部订阅意图，并用返回的快照 reconcile
// 本地视图。失败仅记日志，不影响重连流程。
// 快照以权威重置语义应用：version 回退只可能来自 switcher 重启或离线条目
// 淘汰，此时新快照就是当前真相，必须覆盖旧视图而不是按版本丢弃。
func (p *presenceState) onNodeOnline(n *Node) {
	p.mu.RLock()
	domains := make([]string, 0, len(p.watched))
	for d := range p.watched {
		domains = append(domains, d)
	}
	p.mu.RUnlock()
	if len(domains) == 0 {
		return
	}
	states, err := n.Watch(time.Second*5, domains...)
	if err != nil {
		p.logAt(slog.LevelWarn, modulePresence, evPresenceResubFail,
			"presence resubscribe failed",
			"domain_count", len(domains),
			"domains", logging.Field(strings.Join(domains, ",")),
			"error", err)
		return
	}
	p.applySnapshot(states)
}
