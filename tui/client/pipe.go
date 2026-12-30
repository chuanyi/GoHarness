package client

import "sync"

// pipe is an unbounded FIFO between a producer that must never block (the
// gateway's host-frame broadcaster blocks every stream when one subscriber
// stalls) and a consumer channel read at UI pace.
type pipe[T any] struct {
	mu       sync.Mutex
	buf      []T
	finished bool // no more pushes; close out once drained
	signal   chan struct{}
	abort    chan struct{}
	once     sync.Once
	out      chan T
}

func newPipe[T any]() *pipe[T] {
	p := &pipe[T]{
		signal: make(chan struct{}, 1),
		abort:  make(chan struct{}),
		out:    make(chan T),
	}
	go p.pump()
	return p
}

// Push enqueues v without blocking. Pushes after finish/stop are dropped.
func (p *pipe[T]) Push(v T) {
	p.mu.Lock()
	if p.finished {
		p.mu.Unlock()
		return
	}
	p.buf = append(p.buf, v)
	p.mu.Unlock()
	p.wake()
}

// Finish closes the output channel after every queued value is delivered.
func (p *pipe[T]) Finish() {
	p.mu.Lock()
	p.finished = true
	p.mu.Unlock()
	p.wake()
}

// Stop drops queued values and closes the output channel promptly.
func (p *pipe[T]) Stop() {
	p.mu.Lock()
	p.finished = true
	p.buf = nil
	p.mu.Unlock()
	p.once.Do(func() { close(p.abort) })
}

func (p *pipe[T]) wake() {
	select {
	case p.signal <- struct{}{}:
	default:
	}
}

func (p *pipe[T]) pump() {
	defer close(p.out)
	for {
		p.mu.Lock()
		if len(p.buf) == 0 {
			done := p.finished
			p.mu.Unlock()
			if done {
				return
			}
			select {
			case <-p.signal:
			case <-p.abort:
				return
			}
			continue
		}
		v := p.buf[0]
		var zero T
		p.buf[0] = zero
		p.buf = p.buf[1:]
		p.mu.Unlock()
		select {
		case p.out <- v:
		case <-p.abort:
			return
		}
	}
}
