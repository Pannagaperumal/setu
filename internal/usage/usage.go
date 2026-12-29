// Package usage carries usage events from the gateway to the ledger through NATS JetStream.
//
// An event may arrive more than once, so every step can be repeated without counting twice.
package usage

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	"github.com/pannagaperumal/setu/internal/budget"
	"github.com/pannagaperumal/setu/internal/store"
	"github.com/pannagaperumal/setu/internal/usagepb"
)

const (
	streamName = "SETU_USAGE"
	subject    = "setu.usage"
)

type Pipeline struct {
	conn     *nats.Conn
	js       jetstream.JetStream
	stream   jetstream.Stream
	consumer jetstream.Consumer
	store    *store.Store
	budget   *budget.Budget
	waiting  atomic.Int64 // events that NATS has not accepted yet
	retries  sync.WaitGroup
}

func Open(ctx context.Context, url string, s *store.Store, b *budget.Budget) (*Pipeline, error) {
	conn, err := nats.Connect(url, nats.Name("setu"), nats.MaxReconnects(-1), nats.ReconnectWait(500*time.Millisecond),
		nats.ReconnectBufSize(-1)) // no hidden buffer: a failed publish must be an error
	if err != nil {
		return nil, err
	}
	js, err := jetstream.New(conn)
	if err != nil {
		return nil, err
	}
	stream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: streamName, Subjects: []string{subject}, Retention: jetstream.WorkQueuePolicy,
	})
	if err != nil {
		return nil, err
	}
	consumer, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable: "ledger", AckPolicy: jetstream.AckExplicitPolicy, AckWait: 12 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return &Pipeline{conn: conn, js: js, stream: stream, consumer: consumer, store: s, budget: b}, nil
}

// Close waits for events that are still being sent, until ctx ends. An event that is lost
// here is not free: its reservation expires and is charged in full.
func (p *Pipeline) Close(ctx context.Context) {
	done := make(chan struct{})
	go func() { p.retries.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		slog.Error("usage events were not sent before shutdown", "count", p.waiting.Load())
	}
	p.conn.Close()
}

// Healthy reports whether usage can be recorded. If not, the gateway must not take requests.
func (p *Pipeline) Healthy() bool { return p.conn.IsConnected() && p.waiting.Load() == 0 }

func (p *Pipeline) Waiting() int64 { return p.waiting.Load() }

func (p *Pipeline) publish(event *usagepb.UsageEvent) error {
	data, err := proto.Marshal(event)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = p.js.Publish(ctx, subject, data, jetstream.WithMsgID(event.RequestId))
	return err
}

// Record sends an event. If NATS does not accept it, Record keeps trying in the background.
func (p *Pipeline) Record(event *usagepb.UsageEvent) {
	if p.publish(event) == nil {
		return
	}
	p.waiting.Add(1)
	p.retries.Add(1)
	go func() {
		defer p.retries.Done()
		defer p.waiting.Add(-1)
		for {
			time.Sleep(500 * time.Millisecond)
			err := p.publish(event)
			if err == nil {
				return
			}
			if errors.Is(err, nats.ErrConnectionClosed) {
				return
			}
			slog.Warn("usage event is waiting for NATS", "request", event.RequestId, "error", err)
		}
	}()
}

// Run writes events to the ledger until ctx ends. Several gateways can run it at the same time.
func (p *Pipeline) Run(ctx context.Context) {
	for ctx.Err() == nil {
		batch, err := p.consumer.Fetch(200, jetstream.FetchMaxWait(200*time.Millisecond))
		if err != nil {
			sleep(ctx, time.Second)
			continue
		}
		var messages []jetstream.Msg
		var events []*usagepb.UsageEvent
		for m := range batch.Messages() {
			event := &usagepb.UsageEvent{}
			if err := proto.Unmarshal(m.Data(), event); err != nil || event.RequestId == "" {
				slog.Error("unreadable usage event dropped", "error", err)
				m.Term()
				continue
			}
			messages, events = append(messages, m), append(events, event)
		}
		if len(events) == 0 {
			if batch.Error() != nil && !errors.Is(batch.Error(), nats.ErrTimeout) {
				sleep(ctx, time.Second)
			}
			continue
		}
		if err := p.write(events); err != nil {
			slog.Error("usage events could not be written, trying again", "count", len(events), "error", err)
			for _, m := range messages {
				m.NakWithDelay(time.Second)
			}
			sleep(ctx, time.Second)
			continue
		}
		for _, m := range messages {
			m.Ack() // if this is lost the event comes again, which is harmless
		}
	}
}

// write saves to the ledger first and settles the budget after. If it stops in between, the
// events are delivered again and the budget is settled then.
func (p *Pipeline) write(events []*usagepb.UsageEvent) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // shorter than AckWait
	defer cancel()
	added, err := p.store.Record(ctx, events)
	if err != nil {
		return err
	}
	list := make([]budget.Settlement, len(events))
	for i, e := range events {
		list[i] = budget.Settlement{Event: e, First: added[i]}
	}
	return p.budget.Settle(ctx, list)
}

// Reap charges requests whose gateway died before it could report them. The provider may have
// done the work, so they cost what was reserved.
func (p *Pipeline) Reap(ctx context.Context, every time.Duration) {
	for sleep(ctx, every) {
		if !p.caughtUp(ctx) {
			continue
		}
		events, err := p.budget.Expired(ctx)
		if err != nil {
			slog.Error("expired reservations could not be read", "error", err)
			continue
		}
		for _, e := range events {
			slog.Warn("request was never reported, charging what was reserved", "request", e.RequestId)
			if err := p.publish(e); err != nil {
				slog.Error("lost request could not be reported, trying again later", "error", err)
				break
			}
		}
	}
}

// caughtUp reports whether the ledger is up to date. While it is behind, the real event of an
// expired reservation may still be in the queue, and it must be the one that counts.
func (p *Pipeline) caughtUp(ctx context.Context) bool {
	if !p.Healthy() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := p.stream.Info(ctx)
	return err == nil && (info.State.Msgs == 0 || time.Since(info.State.FirstTime) < 2*time.Second)
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
