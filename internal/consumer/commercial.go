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
	Brokers  []string
	Topic    string // defaults to CommercialTopic
	GroupID  string
	DLQTopic string
	Pool     *pgxpool.Pool
	Handler  *Handler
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
	cfg := platformevents.ConsumerConfig{
		Brokers:     opts.Brokers,
		Topic:       topic,
		GroupID:     opts.GroupID,
		Handler:     opts.Handler,
		Dedupe:      platformevents.PostgresDedupe(opts.Pool, ProcessedEventsTable),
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
