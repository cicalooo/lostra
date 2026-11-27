// Package bus implements the in-process typed pub/sub event bus connecting
// the agent runtime to the reactive TUI and headless observers.
package bus

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"lostra/internal/event"
)

const defaultBufferSize = 4096

// ErrClosed is returned when publishing or subscribing to a closed Bus.
var ErrClosed = errors.New("bus: closed")

// Option configures a Bus instance.
type Option func(*Bus)

// WithStore attaches an append-only event.Store so every published event is
// persisted and sequenced before subscriber fan-out.
func WithStore(store *event.Store) Option {
	return func(b *Bus) {
		b.store = store
	}
}

// WithBufferSize sets the default channel buffer capacity for new subscribers.
func WithBufferSize(size int) Option {
	return func(b *Bus) {
		if size > 0 {
			b.defaultBuf = size
		}
	}
}

// SubOption configures an individual Subscription.
type SubOption func(*subConfig)

type subConfig struct {
	bufferSize  int
	nonBlocking bool
}

// WithSubBuffer overrides the channel buffer size for a single subscription.
func WithSubBuffer(size int) SubOption {
	return func(c *subConfig) {
		if size > 0 {
			c.bufferSize = size
		}
	}
}

// NonBlocking drops new events instead of blocking Publish if the subscriber's
// channel buffer is full, incrementing Subscription.Dropped().
func NonBlocking() SubOption {
	return func(c *subConfig) {
		c.nonBlocking = true
	}
}

// Subscription represents an active event stream consumer.
type Subscription struct {
	id          uint64
	bus         *Bus
	ch          chan event.Envelope
	done        chan struct{}
	nonBlocking bool
	dropped     atomic.Uint64
	closeOnce   sync.Once
}

// Events returns the read-only channel delivering committed Envelopes in order.
func (s *Subscription) Events() <-chan event.Envelope {
	return s.ch
}

// Dropped returns the number of events dropped due to a full buffer when
// NonBlocking() is enabled.
func (s *Subscription) Dropped() uint64 {
	return s.dropped.Load()
}

// Close unsubscribes from the Bus and closes the subscription signal channel.
func (s *Subscription) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.bus.removeSubscriber(s.id)
	})
}

// Bus provides ordered commit-before-broadcast pub/sub for event.Envelope.
type Bus struct {
	store      *event.Store
	defaultBuf int

	pubMu  sync.Mutex // Serializes commit + subscriber fan-out ordering.
	subMu  sync.RWMutex
	subs   map[uint64]*Subscription
	nextID uint64
	seq    uint64
	closed bool
}

// New constructs a new Bus with the given options.
func New(opts ...Option) *Bus {
	b := &Bus{
		defaultBuf: defaultBufferSize,
		subs:       make(map[uint64]*Subscription),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// Subscribe registers a new event stream consumer.
func (b *Bus) Subscribe(opts ...SubOption) (*Subscription, error) {
	cfg := subConfig{bufferSize: b.defaultBuf}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	b.subMu.Lock()
	defer b.subMu.Unlock()

	if b.closed {
		return nil, ErrClosed
	}

	b.nextID++
	sub := &Subscription{
		id:          b.nextID,
		bus:         b,
		ch:          make(chan event.Envelope, cfg.bufferSize),
		done:        make(chan struct{}),
		nonBlocking: cfg.nonBlocking,
	}
	b.subs[sub.id] = sub
	return sub, nil
}

func (b *Bus) removeSubscriber(id uint64) {
	b.subMu.Lock()
	sub, ok := b.subs[id]
	if ok {
		delete(b.subs, id)
	}
	b.subMu.Unlock()
	if ok {
		// Safe because Publish holds pubMu or snapshots subs and only sends
		// under select with sub.done, never closing sub.ch concurrently with send.
		// We leave sub.ch open until GC or close after Wait? Better: close sub.done
		// to unblock senders and do not close sub.ch while Publish might still select.
		_ = sub
	}
}

// Publish commits env (via Store if attached, otherwise assigning in-memory Seq)
// and dispatches it in exact sequence order to all active subscribers.
func (b *Bus) Publish(ctx context.Context, env event.Envelope) (event.Envelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	b.subMu.RLock()
	if b.closed {
		b.subMu.RUnlock()
		return EnvelopeZero(), ErrClosed
	}
	subs := make([]*Subscription, 0, len(b.subs))
	for _, sub := range b.subs {
		subs = append(subs, sub)
	}
	b.subMu.RUnlock()

	committed, err := b.commitLocked(env)
	if err != nil {
		return EnvelopeZero(), err
	}

	for _, sub := range subs {
		if sub.nonBlocking {
			select {
			case <-sub.done:
			case sub.ch <- committed:
			default:
				sub.dropped.Add(1)
			}
			continue
		}

		select {
		case <-sub.done:
		case <-ctx.Done():
			return committed, ctx.Err()
		case sub.ch <- committed:
		}
	}

	return committed, nil
}

func (b *Bus) commitLocked(env event.Envelope) (event.Envelope, error) {
	if b.store != nil {
		return b.store.Append(env)
	}

	if env.Version == 0 {
		env.Version = event.SchemaVersion
	}
	if env.ID == "" {
		env.ID = event.NewID("evt")
	}
	if env.TS.IsZero() {
		env.TS = time.Now().UTC()
	} else {
		env.TS = env.TS.UTC()
	}
	if len(env.Payload) == 0 {
		env.Payload = json.RawMessage(`{}`)
	}

	b.seq++
	env.Seq = b.seq
	if err := env.Validate(); err != nil {
		return EnvelopeZero(), err
	}
	return env, nil
}

// HasStore reports whether an append-only event.Store is currently attached.
func (b *Bus) HasStore() bool {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()
	return b.store != nil
}

// SwapStore atomically replaces the attached event.Store and resets the
// in-memory fallback sequence counter, returning the previous store (if any).
func (b *Bus) SwapStore(newStore *event.Store) *event.Store {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()
	prev := b.store
	b.store = newStore
	b.seq = 0
	return prev
}

// CloseStore closes and detaches the currently attached event.Store, if any.
func (b *Bus) CloseStore() error {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()
	if b.store == nil {
		return nil
	}
	err := b.store.Close()
	b.store = nil
	return err
}

// Close shuts down the bus and closes all active subscriptions idempotently.
// It does not close any externally provided event.Store.
func (b *Bus) Close() error {
	b.subMu.Lock()
	if b.closed {
		b.subMu.Unlock()
		return nil
	}
	b.closed = true
	subs := make([]*Subscription, 0, len(b.subs))
	for _, sub := range b.subs {
		subs = append(subs, sub)
	}
	b.subs = make(map[uint64]*Subscription)
	b.subMu.Unlock()

	for _, sub := range subs {
		sub.closeOnce.Do(func() {
			close(sub.done)
		})
	}
	return nil
}

// EnvelopeZero returns an empty Envelope value.
func EnvelopeZero() event.Envelope {
	return event.Envelope{}
}
