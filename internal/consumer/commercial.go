package consumer

import (
	"context"
	"fmt"

	platformevents "github.com/alvor-technologies/iag-platform-go/events"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CommercialTopic is the IAG bus topic CRM subscribes to.
const CommercialTopic = "iag.commercial"

// OperationsTopic carries iag-dms events (dms.outlet.created) among other
// operations services'. DMS publishes nothing on iag.commercial.
const OperationsTopic = "iag.operations"

// ProcessedEventsTable is the dedupe table name.
const ProcessedEventsTable = "crm_processed_events"

// Options bundles everything needed to construct the CRM consumer.
type Options struct {
	Brokers []string
	Topic   string // defaults to CommercialTopic
	// Dedupe defaults to the crm_processed_events table. The operations
	// consumer passes platformevents.NoopDedupe: that topic is busy (alerts,
	// MES downtime and machine state) and CRM ignores nearly all of it, so
	// recording every id would grow the table for nothing. Its one handled
	// event is idempotent on its own.
	Dedupe   platformevents.Dedupe
	GroupID  string
	DLQTopic string
	Pool     *pgxpool.Pool
	Handler  platformevents.Handler
}

// New builds a platformevents.Consumer wired to CRM's handler.
func New(opts Options) (*platformevents.Consumer, func(), error) {
	if opts.Handler == nil {
		return nil, func() {}, fmt.Errorf("consumer: Handler is required")
	}
	if opts.Pool == nil {
		return nil, func() {}, fmt.Errorf("consumer: Pool is required")
	}
	if len(opts.Brokers) == 0 {
		return nil, func() {}, fmt.Errorf("consumer: at least one broker required")
	}
	if opts.GroupID == "" {
		return nil, func() {}, fmt.Errorf("consumer: GroupID is required")
	}

	var dlq *platformevents.Producer
	closeFn := func() {}
	if opts.DLQTopic != "" {
		dlq = platformevents.NewProducer(platformevents.ProducerConfig{
			Brokers:  opts.Brokers,
			ClientID: "iag.crm.dlq",
		})
		closeFn = func() { _ = dlq.Close() }
	}

	topic := opts.Topic
	if topic == "" {
		topic = CommercialTopic
	}
	dedupe := opts.Dedupe
	if dedupe == nil {
		dedupe = platformevents.PostgresDedupe(opts.Pool, ProcessedEventsTable)
	}
	cfg := platformevents.ConsumerConfig{
		Brokers:     opts.Brokers,
		Topic:       topic,
		GroupID:     opts.GroupID,
		Handler:     opts.Handler,
		Dedupe:      dedupe,
		DLQProducer: dlq,
		DLQTopic:    opts.DLQTopic,
	}
	c, err := platformevents.NewConsumer(cfg)
	if err != nil {
		closeFn()
		return nil, func() {}, err
	}
	return c, closeFn, nil
}

// Run blocks consuming until ctx is cancelled.
func Run(ctx context.Context, c *platformevents.Consumer) error {
	if c == nil {
		return nil
	}
	return c.Run(ctx)
}

// OnlyTypes passes the listed event types to next and acknowledges every
// other event untouched.
func OnlyTypes(next platformevents.Handler, types ...string) platformevents.Handler {
	allowed := make(map[string]bool, len(types))
	for _, t := range types {
		allowed[t] = true
	}
	return typeFilter{next: next, allowed: allowed}
}

type typeFilter struct {
	next    platformevents.Handler
	allowed map[string]bool
}

func (f typeFilter) Handle(ctx context.Context, env platformevents.Envelope) error {
	if !f.allowed[env.Type] {
		return nil
	}
	return f.next.Handle(ctx, env)
}
