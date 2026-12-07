// Package bus delivers events from the agent to observers.
//
// Persisted events are appended to the store before delivery, under one lock,
// so seq order equals delivery order. Publishing never blocks on a slow
// subscriber: each subscription is an unbounded queue in which consecutive
// streaming deltas of the same kind are merged, so a busy UI just receives
// larger fragments.
package bus

import (
	"sync"

	"lostra/internal/event"
)

// Bus fans events out to subscribers and the store.
type Bus struct {
	mu      sync.Mutex
	store   *event.Store
	subs    map[*Sub]struct{}
	session string
}

// New creates a bus writing persisted events to store (may be nil).
func New(store *event.Store, session string) *Bus {
	return &Bus{store: store, subs: map[*Sub]struct{}{}, session: session}
}

// SetStore switches the backing store (session switch).
func (b *Bus) SetStore(store *event.Store, session string) {
	b.mu.Lock()
	b.store, b.session = store, session
	b.mu.Unlock()
}

// Store returns the current store.
func (b *Bus) Store() *event.Store {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.store
}

// Session returns the current session id.
func (b *Bus) Session() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.session
}

// Emit builds and publishes an event in the current session.
func (b *Bus) Emit(turn string, t event.Type, payload any) (event.Envelope, error) {
	return b.Publish(event.New(b.Session(), turn, t, payload))
}

// Publish persists (when applicable) and delivers e.
func (b *Bus) Publish(e event.Envelope) (event.Envelope, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e.Session == "" {
		e.Session = b.session
	}
	var err error
	if e.Type.Persisted() && b.store != nil {
		e, err = b.store.Append(e)
	}
	for s := range b.subs {
		s.push(e)
	}
	return e, err
}

// Subscribe returns a new subscription.
func (b *Bus) Subscribe() *Sub {
	s := &Sub{notify: make(chan struct{}, 1), done: make(chan struct{})}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Unsubscribe removes s and closes it.
func (b *Bus) Unsubscribe(s *Sub) {
	b.mu.Lock()
	delete(b.subs, s)
	b.mu.Unlock()
	s.close()
}

// Sub is a subscription queue.
type Sub struct {
	mu     sync.Mutex
	queue  []event.Envelope
	notify chan struct{}
	done   chan struct{}
	closed bool
}

func (s *Sub) push(e event.Envelope) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if n := len(s.queue); n > 0 && e.Type == event.Delta && s.queue[n-1].Type == event.Delta {
		last := &s.queue[n-1]
		if lp, ok := last.Typed().(event.DeltaP); ok {
			if np, ok := e.Typed().(event.DeltaP); ok && np.Kind == lp.Kind && last.Turn == e.Turn {
				*last = event.New(last.Session, last.Turn, event.Delta, event.DeltaP{Kind: lp.Kind, Text: lp.Text + np.Text})
				s.mu.Unlock()
				s.signal()
				return
			}
		}
	}
	s.queue = append(s.queue, e)
	s.mu.Unlock()
	s.signal()
}

func (s *Sub) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// Ready is signalled when events are queued.
func (s *Sub) Ready() <-chan struct{} { return s.notify }

// Done is closed when the subscription ends.
func (s *Sub) Done() <-chan struct{} { return s.done }

// Drain returns and clears queued events.
func (s *Sub) Drain() []event.Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queue
	s.queue = nil
	return q
}

// Next blocks until events are available or the subscription closes (nil).
func (s *Sub) Next() []event.Envelope {
	for {
		if q := s.Drain(); len(q) > 0 {
			return q
		}
		select {
		case <-s.notify:
		case <-s.done:
			return s.Drain()
		}
	}
}

func (s *Sub) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
}
