package pending

import (
	"errors"
	"sync"
)

var (
	ErrAlreadyRegistered = errors.New("key already registered")
	ErrNotFound          = errors.New("key not found")
	ErrTimeout           = errors.New("wait reply timeout")
	ErrClosed            = errors.New("requests closed")
)

type Result[T any] struct {
	Val T
	Err error
}

type Requests[T any] struct {
	mu      sync.Mutex
	waiters map[uint16]chan Result[T]
	closed  bool
}

func (r *Requests[T]) Register(key uint16) (<-chan Result[T], error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil, ErrClosed
	}
	if r.waiters == nil {
		r.waiters = make(map[uint16]chan Result[T])
	}

	if _, ok := r.waiters[key]; ok {
		return nil, ErrAlreadyRegistered
	}

	ch := make(chan Result[T], 1)
	r.waiters[key] = ch
	return ch, nil
}

func (r *Requests[T]) Complete(key uint16, val T, err error) error {
	r.mu.Lock()
	ch, ok := r.waiters[key]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	delete(r.waiters, key)
	r.mu.Unlock()

	ch <- Result[T]{Val: val, Err: err}
	return nil
}

func (r *Requests[T]) Remove(key uint16) {
	r.mu.Lock()
	ch, ok := r.waiters[key]
	if ok {
		delete(r.waiters, key)
		close(ch)
	}
	r.mu.Unlock()
}

// CloseAll 以 err 结束所有在途请求，并终止该等待表：此后的 Register
// 返回 ErrClosed。用于底层连接关闭——关闭后不应再有新的控制面请求注册。
func (r *Requests[T]) CloseAll(err error) {
	r.mu.Lock()
	r.closed = true
	waiters := r.waiters
	r.waiters = nil
	r.mu.Unlock()

	// 每个 channel 容量为 1，且已从表中摘除，投递不会阻塞也不会与
	// Complete 竞争（后者拿不到条目，只会返回 ErrNotFound）。
	for _, ch := range waiters {
		ch <- Result[T]{Err: err}
	}
}

// Len returns the number of currently registered (in-flight) requests.
func (r *Requests[T]) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.waiters)
}
