// Package natsx connects services to NATS, declares the streams, and runs
// consumers that dedupe on the event id, retry with a delay, and dead-letter
// what they cannot process.
package natsx

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/donaina/echo/internal/platform/events"
)

// Streams is the declarative set. The transfer service is the only publisher
// today; the others exist so a stream is never created ad hoc at a consumer.
var Streams = []struct {
	Name     string
	Subjects []string
}{
	{Name: "PAYMENTS_TRANSFER", Subjects: []string{"payments.transfer.>"}},
	{Name: "PAYMENTS_WALLET", Subjects: []string{"payments.wallet.>"}},
	{Name: "PAYMENTS_IDENTITY", Subjects: []string{"payments.identity.>"}},
	{Name: "PAYMENTS_OPS", Subjects: []string{"payments.ops.>"}},
}

// Connect dials NATS and returns the JetStream context.
func Connect(ctx context.Context, url, name string) (*nats.Conn, jetstream.JetStream, error) {
	nc, err := nats.Connect(url, nats.Name(name),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(time.Second),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("nats: connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("nats: jetstream: %w", err)
	}
	if err := ensureStreams(ctx, js); err != nil {
		nc.Close()
		return nil, nil, err
	}
	return nc, js, nil
}

// ensureStreams creates or updates the platform's streams. Limits-based
// retention, so a slow consumer cannot stall the publisher.
func ensureStreams(ctx context.Context, js jetstream.JetStream) error {
	for _, s := range Streams {
		_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
			Name:       s.Name,
			Subjects:   s.Subjects,
			Retention:  jetstream.LimitsPolicy,
			MaxAge:     7 * 24 * time.Hour,
			MaxBytes:   1 << 30,
			Discard:    jetstream.DiscardOld,
			Storage:    jetstream.FileStorage,
			Duplicates: 2 * time.Minute,
		})
		if err != nil {
			return fmt.Errorf("nats: ensure stream %s: %w", s.Name, err)
		}
	}
	return nil
}

// Healthy reports whether the connection is usable, for readiness.
func Healthy(nc *nats.Conn) func(context.Context) error {
	return func(context.Context) error {
		if nc == nil || !nc.IsConnected() {
			return fmt.Errorf("nats: not connected")
		}
		return nil
	}
}

// Handler processes one event. Returning an error retries it, or dead-letters
// it once the delivery limit is reached.
type Handler func(context.Context, events.Envelope) error

// Consumer is how a service reads one event type.
type Consumer struct {
	Stream     string
	Durable    string
	Filter     string // subject filter, e.g. payments.transfer.>
	MaxDeliver int
	Logger     *slog.Logger
}

// Subscribe creates the durable consumer and processes messages until ctx ends.
func (c Consumer) Subscribe(ctx context.Context, js jetstream.JetStream, handle Handler) error {
	stream, err := js.Stream(ctx, c.Stream)
	if err != nil {
		return fmt.Errorf("nats: stream %s: %w", c.Stream, err)
	}
	maxDeliver := c.MaxDeliver
	if maxDeliver <= 0 {
		maxDeliver = 5
	}
	cons, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       c.Durable,
		FilterSubject: c.Filter,
		AckPolicy:     jetstream.AckExplicitPolicy,
		MaxDeliver:    maxDeliver,
		AckWait:       30 * time.Second,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	})
	if err != nil {
		return fmt.Errorf("nats: consumer %s: %w", c.Durable, err)
	}

	cc, err := cons.Consume(func(msg jetstream.Msg) {
		c.deliver(ctx, js, msg, handle, maxDeliver)
	})
	if err != nil {
		return fmt.Errorf("nats: consume %s: %w", c.Durable, err)
	}
	c.Logger.Info("consumer started", "durable", c.Durable, "filter", c.Filter)
	<-ctx.Done()
	cc.Stop()
	return nil
}

func (c Consumer) deliver(ctx context.Context, js jetstream.JetStream, msg jetstream.Msg, handle Handler, maxDeliver int) {
	env, err := events.Parse(msg.Data())
	if err != nil {
		c.deadLetter(ctx, js, msg, "unparseable: "+err.Error())
		return
	}

	// Each handler runs in a context that outlives shutdown long enough to
	// finish the effect it has already begun.
	err = handle(context.WithoutCancel(ctx), env)
	if err == nil {
		_ = msg.Ack()
		return
	}

	delivered := 1
	if meta, err := msg.Metadata(); err == nil {
		delivered = int(meta.NumDelivered)
	}
	if delivered >= maxDeliver {
		c.deadLetter(ctx, js, msg, fmt.Sprintf("after %d deliveries: %v", delivered, err))
		return
	}
	c.Logger.Warn("event failed, retrying", "event", env.EventID, "type", env.Type,
		"delivery", delivered, "err", err)
	_ = msg.NakWithDelay(time.Duration(delivered) * 2 * time.Second)
}

// deadLetter publishes the poison message to a DLQ subject and stops retrying.
func (c Consumer) deadLetter(ctx context.Context, js jetstream.JetStream, msg jetstream.Msg, reason string) {
	subject := "payments.dlq." + events.Domain(subjectType(c.Filter)) + "." + c.Durable
	_, err := js.Publish(ctx, subject, msg.Data())
	if err != nil {
		c.Logger.Error("dead letter failed", "subject", subject, "err", err)
		_ = msg.Nak()
		return
	}
	c.Logger.Error("event dead-lettered", "subject", subject, "reason", reason)
	_ = msg.Term()
}

// subjectType turns "payments.transfer.>" into "transfer" for a DLQ name.
func subjectType(filter string) string {
	const prefix = "payments."
	rest := filter
	if len(filter) >= len(prefix) && filter[:len(prefix)] == prefix {
		rest = filter[len(prefix):]
	}
	return rest
}
