package run

import "sync"

// maxBacklog bounds the events held while nobody is subscribed. The oldest are
// dropped first: a front end that reattaches wants the recent past, not all of
// it, and the session itself is the record of what happened.
const maxBacklog = 4096

// subscriber delivers events to one channel without ever blocking the session:
// events queue here and a pump goroutine hands them to the consumer.
type subscriber struct {
	ch     chan Event
	done   chan struct{} // closed by detach
	mu     sync.Mutex
	cond   *sync.Cond
	q      []Event
	closed bool // no more events will be queued; drain what is queued, then close ch
	gone   bool // the consumer detached; drop the queue
}

func newSubscriber(backlog []Event) *subscriber {
	sub := &subscriber{ch: make(chan Event), done: make(chan struct{}), q: backlog}
	sub.cond = sync.NewCond(&sub.mu)
	go sub.pump()
	return sub
}

func (sub *subscriber) push(ev Event) {
	sub.mu.Lock()
	if !sub.closed && !sub.gone {
		sub.q = append(sub.q, ev)
		sub.cond.Signal()
	}
	sub.mu.Unlock()
}

// finish ends the stream after the queued events were delivered.
func (sub *subscriber) finish() {
	sub.mu.Lock()
	sub.closed = true
	sub.cond.Broadcast()
	sub.mu.Unlock()
}

// detach ends the stream at once, dropping what is queued. It is idempotent.
func (sub *subscriber) detach() {
	sub.mu.Lock()
	if !sub.gone {
		sub.gone = true
		sub.q = nil
		close(sub.done)
		sub.cond.Broadcast()
	}
	sub.mu.Unlock()
}

func (sub *subscriber) pump() {
	defer close(sub.ch)
	for {
		sub.mu.Lock()
		for len(sub.q) == 0 && !sub.closed && !sub.gone {
			sub.cond.Wait()
		}
		if sub.gone || len(sub.q) == 0 {
			sub.mu.Unlock()
			return
		}
		ev := sub.q[0]
		sub.q = sub.q[1:]
		sub.mu.Unlock()

		select {
		case sub.ch <- ev:
		case <-sub.done:
			return
		}
	}
}
