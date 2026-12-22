package amqp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/surendratiwari3/paota/config"
	"github.com/surendratiwari3/paota/internal/broker"
	"github.com/surendratiwari3/paota/internal/provider"
	"github.com/surendratiwari3/paota/internal/workergroup"
	"github.com/surendratiwari3/paota/logger"
	"github.com/surendratiwari3/paota/schema"
	"github.com/surendratiwari3/paota/schema/errors"
)

// AMQPBroker represents an AMQP broker
type AMQPBroker struct {
	config           *config.Config
	connectionsMutex sync.Mutex
	amqpErrorChannel <-chan *amqp.Error
	amqpProvider     provider.AmqpProviderInterface

	// run is the consumer currently running, nil when there is none. Each
	// StartConsumer call gets its own stop and done channels: shared buffered
	// channels used to carry a stale "stop" or "done" from one run into the
	// next, so a restarted consumer exited at once or StopConsumer returned
	// before the consumer had actually stopped.
	runMu sync.Mutex
	run   *consumerRun
}

// consumerRun is the state of one StartConsumer call.
type consumerRun struct {
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

func (r *consumerRun) requestStop() {
	r.stopOnce.Do(func() { close(r.stop) })
}

// globalAmqpProvider defined just for unit test cases
var (
	globalAmqpProvider provider.AmqpProviderInterface
)

func (b *AMQPBroker) getConnection() (*amqp.Connection, error) {
	amqpConn, err := b.amqpProvider.GetConnectionFromPool()
	if err != nil {
		return nil, err
	}
	amqpConnection, ok := amqpConn.(*amqp.Connection)
	if !ok || amqpConnection == nil {
		// Returning (nil, nil) here used to push a nil connection into
		// callers that immediately dereferenced it.
		return nil, errors.ErrInvalidConnectionPool
	}
	return amqpConnection, nil
}

// getRoutingKey gets the routing key from the signature
func (b *AMQPBroker) getRoutingKey() string {
	if b.config.AMQP == nil || b.config.AMQP.BindingKey == "" {
		return b.getTaskQueue()
	}
	if b.isDirectExchange() {
		return b.config.AMQP.BindingKey
	}

	return b.getTaskQueue()
}

// isDirectExchange checks if the exchange type is direct
func (b *AMQPBroker) isDirectExchange() bool {
	return b.config.AMQP != nil && b.config.AMQP.ExchangeType == "direct"
}

// NewAMQPBroker creates a new instance of the AMQP broker
// It opens connections to RabbitMQ, declares an exchange, opens a channel,
// declares and binds the queue, and enables publish notifications
func NewAMQPBroker(configProvider config.ConfigProvider) (broker.Broker, error) {
	if configProvider == nil {
		return nil, errors.ErrNilConfig
	}

	cfg := configProvider.GetConfig()
	// GetConfig returns nil when no configuration was ever set; every accessor
	// below dereferences cfg.AMQP, so fail loudly instead of panicking.
	if cfg == nil || cfg.AMQP == nil {
		return nil, errors.ErrNilConfig
	}

	amqpErrorChannel := make(chan *amqp.Error, 1)
	amqpBroker := &AMQPBroker{
		config:           cfg,
		connectionsMutex: sync.Mutex{},
		amqpErrorChannel: amqpErrorChannel,
		amqpProvider:     globalAmqpProvider,
	}

	if amqpBroker.amqpProvider == nil {
		amqpBroker.amqpProvider = provider.NewAmqpProvider(cfg.AMQP)
	}

	err := amqpBroker.amqpProvider.CreateConnectionPool()
	if err != nil {
		logger.ApplicationLogger.Error("failed to created connection pool, return", err)
		return nil, err
	}

	// Set up exchange, queue, and binding
	if err := amqpBroker.setupExchangeQueueBinding(); err != nil {
		logger.ApplicationLogger.Error("failed to created exchange queue binding, return", err)
		return nil, err
	}

	return amqpBroker, nil
}

// processDelivery hands one delivery to the worker group. It returns false if
// the worker group did not take it (the consumer is stopping), in which case
// the delivery is left unacknowledged and RabbitMQ redelivers it once the
// channel closes.
func (b *AMQPBroker) processDelivery(ctx context.Context, amqpMsg amqp.Delivery, workerGroup workergroup.WorkerGroupInterface, inflight *sync.WaitGroup) (bool, error) {
	if len(amqpMsg.Body) == 0 {
		logger.ApplicationLogger.Error("empty message, rejecting")
		if err := amqpMsg.Nack(false, false); err != nil {
			return true, err
		}
		return true, errors.ErrEmptyMessage
	}

	// Count the delivery as in flight until a worker settles it, so a
	// graceful stop can wait for the ack before it closes the channel.
	inflight.Add(1)
	amqpMsg.Acknowledger = newTrackingAcknowledger(amqpMsg.Acknowledger, inflight.Done)

	if !workerGroup.AssignJobContext(ctx, amqpMsg) {
		inflight.Done()
		return false, nil
	}
	return true, nil
}

// trackingAcknowledger reports when a delivery has been settled. Each delivery
// is settled once, and done is called exactly once whatever the outcome.
type trackingAcknowledger struct {
	inner amqp.Acknowledger
	once  sync.Once
	done  func()
}

func newTrackingAcknowledger(inner amqp.Acknowledger, done func()) *trackingAcknowledger {
	return &trackingAcknowledger{inner: inner, done: done}
}

func (t *trackingAcknowledger) settled() { t.once.Do(t.done) }

func (t *trackingAcknowledger) Ack(tag uint64, multiple bool) error {
	defer t.settled()
	if t.inner == nil {
		return amqp.ErrClosed
	}
	return t.inner.Ack(tag, multiple)
}

func (t *trackingAcknowledger) Nack(tag uint64, multiple bool, requeue bool) error {
	defer t.settled()
	if t.inner == nil {
		return amqp.ErrClosed
	}
	return t.inner.Nack(tag, multiple, requeue)
}

func (t *trackingAcknowledger) Reject(tag uint64, requeue bool) error {
	defer t.settled()
	if t.inner == nil {
		return amqp.ErrClosed
	}
	return t.inner.Reject(tag, requeue)
}

// Publish sends a task to the AMQP broker.
// If the Signature contains RawArgs, it publishes only RawArgs as the message body,
// and encodes metadata in AMQP headers. Otherwise, it publishes the entire Signature as JSON.
func (b *AMQPBroker) Publish(ctx context.Context, signature *schema.Signature) error {
	if signature == nil {
		return errors.ErrEmptyMessage
	}

	// Always resolve a routing key before the message is built. Previously the
	// default was only applied on the non-delayed path, so a delayed task with
	// an empty RoutingKey was published with routing key "" and silently
	// dropped by the exchange.
	if signature.RoutingKey == "" {
		signature.RoutingKey = b.getRoutingKey()
	}

	body, headers, err := b.prepareMessageBodyAndHeaders(signature)
	if err != nil {
		return err
	}

	amqpPublishMessage := amqp.Publishing{
		ContentType:  "application/json",
		Priority:     signature.Priority,
		Body:         body,
		DeliveryMode: amqp.Persistent,
		Headers:      headers,
		MessageId:    signature.UUID,
		Timestamp:    time.Now().UTC(),
	}

	routingKey := signature.RoutingKey
	delayMs := b.getTaskTTL(signature)
	switch {
	case delayMs > 0 && b.getDelayedQueue() != "" && (b.isDelayedQueueRoute(routingKey) || b.isDelayBucketRoute(routingKey) || b.isTaskQueueRoute(routingKey)):
		// The delay queue dead-letters into the task queue once the TTL
		// expires. A TTL on the task queue itself does nothing for a
		// message that is consumed at once, and drops it (the task queue
		// has no dead-letter exchange) when nobody is consuming.
		routingKey = b.routeDelayedMessage(delayMs, &amqpPublishMessage)
	case delayMs > 0:
		// Any other queue (failed, timeout, another service's) has no
		// way to release a delayed message, so a TTL would only ever
		// delete it. Deliver it now instead.
		logger.ApplicationLogger.Warnf("task %s has an ETA but routing key %q cannot delay it; publishing without delay",
			signature.UUID, routingKey)
	case b.isDelayedQueueRoute(routingKey) || b.isDelayBucketRoute(routingKey):
		// A delay queue has no consumer. Without a TTL the message would
		// sit there forever, so an already-due task goes to the task queue.
		routingKey = b.getRoutingKey()
	}

	return b.amqpProvider.AmqpPublishWithConfirm(ctx, routingKey, amqpPublishMessage, b.getExchangeName())
}

// routeDelayedMessage picks the queue that will hold a delayed task. The
// fixed 2 s retry lands on a queue whose TTL is 2 s, so every retry leaves
// the delay queue on that interval. Other delays keep the original
// per-message TTL queue.
func (b *AMQPBroker) routeDelayedMessage(delayMs int64, msg *amqp.Publishing) string {
	if bucket := b.delayBucketQueue(delayMs); bucket != "" {
		return bucket
	}
	msg.Expiration = fmt.Sprint(delayMs)
	return b.getDelayedQueue()
}

// isDelayedQueueRoute reports whether routingKey addresses the delay queue.
func (b *AMQPBroker) isDelayedQueueRoute(routingKey string) bool {
	return b.getDelayedQueue() != "" && routingKey == b.getDelayedQueue()
}

// isDelayBucketRoute reports whether routingKey addresses one of the
// fixed-TTL retry delay queues.
func (b *AMQPBroker) isDelayBucketRoute(routingKey string) bool {
	dq := b.getDelayedQueue()
	if dq == "" {
		return false
	}
	for _, ttlMs := range delayBucketTTLsMs {
		if routingKey == delayBucketQueueName(dq, ttlMs) {
			return true
		}
	}
	return false
}

// isTaskQueueRoute reports whether routingKey addresses this broker's task
// queue, which is where the delay queue dead-letters to.
func (b *AMQPBroker) isTaskQueueRoute(routingKey string) bool {
	return routingKey == b.getRoutingKey() || routingKey == b.getTaskQueue()
}

// prepareMessageBodyAndHeaders returns the AMQP message body and headers.
// If RawArgs is set on the Signature, RawArgs is used as the body and other metadata
// is encoded into headers. Otherwise, the entire Signature is marshaled into the body.
func (b *AMQPBroker) prepareMessageBodyAndHeaders(signature *schema.Signature) ([]byte, amqp.Table, error) {
	var body []byte
	var err error
	headers := amqp.Table{}

	if len(signature.RawArgs) > 0 && string(signature.RawArgs) != "null" {
		body = signature.RawArgs
		headers = buildHeadersFromSignature(signature)
	} else {
		toSend := signature
		if len(signature.Headers) > 0 {
			clean := *signature
			clean.Headers = schema.CleanHeaders(signature.Headers)
			toSend = &clean
		}
		body, err = json.Marshal(toSend)
		if err != nil {
			return nil, nil, fmt.Errorf("JSON marshal error: %w", err)
		}
	}
	// Custom headers go on the wire in both formats, so tools that read AMQP
	// headers (and consumers of other libraries) see them too.
	schema.MergeCustomHeaders(headers, signature.Headers)

	return body, headers, nil
}

// buildHeadersFromSignature converts task metadata fields from the Signature
// into AMQP headers. Used when publishing RawArgs-only messages.
func buildHeadersFromSignature(sig *schema.Signature) amqp.Table {
	headers := amqp.Table{
		"uuid":          sig.UUID,
		"task_name":     sig.Name,
		"retry_count":   sig.RetryCount,
		"retry_timeout": sig.RetryTimeout,
		"timeout":       sig.TaskTimeOut,
		"wait_time":     sig.WaitTime,
		"retries_done":  sig.RetriesDone,
		// routing_key and priority are read back by the consumer, so they have
		// to be written here too; without them a retried task lost its routing
		// key and every consumed task came back with priority 0.
		"routing_key":            sig.RoutingKey,
		"priority":               int(sig.Priority),
		"ignore_if_unregistered": sig.IgnoreWhenTaskNotRegistered,
	}

	if sig.CreatedAt != nil {
		headers["created_at"] = sig.CreatedAt.Unix()
	}
	if sig.ETA != nil {
		headers["eta"] = sig.ETA.Unix()
	}

	return headers
}

// setupExchangeQueueBinding sets up the exchange, queue, and binding
func (b *AMQPBroker) setupExchangeQueueBinding() error {
	amqpConn, err := b.getConnection()
	if err != nil {
		return err
	}
	defer func(amqpProvider provider.AmqpProviderInterface, i interface{}) {
		if err := amqpProvider.ReleaseConnectionToPool(i); err != nil {
			logger.ApplicationLogger.Error("failed to release connection to pool", err)
		}
	}(b.amqpProvider, amqpConn)

	channel, _, err := b.amqpProvider.CreateAmqpChannel(amqpConn, false)
	if err != nil {
		return err
	}
	defer func(channel *amqp.Channel) {
		if err := b.amqpProvider.CloseAmqpChannel(channel); err != nil {
			logger.ApplicationLogger.Error("failed to close amqp channel", err)
		}
	}(channel)

	// Declare the exchange
	err = b.amqpProvider.DeclareExchange(channel, b.getExchangeName(), b.getExchangeType())
	if err != nil {
		return err
	}

	declareQueueArgs := amqp.Table(b.config.AMQP.QueueDeclareArgs)

	// Declare the task queue
	err = b.amqpProvider.DeclareQueue(channel, b.getTaskQueue(), declareQueueArgs)
	if err != nil {
		return err
	}

	// Declare the delay queue
	declareQueueArgs = amqp.Table{
		// Exchange where to send messages after TTL expiration.
		"x-dead-letter-exchange": b.getDelayedQueueDLX(),
		// Routing key which use when resending expired messages.
		"x-dead-letter-routing-key": b.getRoutingKey(),
	}
	err = b.amqpProvider.DeclareQueue(channel, b.getDelayedQueue(), declareQueueArgs)
	if err != nil {
		return err
	}
	if err = b.declareDelayBucketQueues(channel); err != nil {
		return err
	}
	// Bind the queue to the exchange
	err = b.amqpProvider.QueueExchangeBind(channel, b.getTaskQueue(), b.config.AMQP.BindingKey, b.config.AMQP.Exchange)
	if err != nil {
		return err
	}

	// The task queue is also addressed by its own name (retries and the
	// dead-letter routing key both use it), so bind that too. Without this a
	// delayed message dead-lettered with routing key == queue name is dropped
	// whenever BindingKey differs from the queue name.
	if b.config.AMQP.BindingKey != b.getTaskQueue() {
		err = b.amqpProvider.QueueExchangeBind(channel, b.getTaskQueue(), b.getTaskQueue(), b.config.AMQP.Exchange)
		if err != nil {
			return err
		}
	}

	err = b.amqpProvider.QueueExchangeBind(channel, b.getDelayedQueue(), b.getDelayedQueue(), b.getDelayedQueueDLX())
	if err != nil {
		return err
	}
	if err = b.bindDelayBucketQueues(channel); err != nil {
		return err
	}

	if fq := b.getFailedQueue(); fq != "" {
		declareFailedQueueArgs := amqp.Table(b.config.AMQP.QueueDeclareArgs)
		// Bind Queue and Bind
		err = b.amqpProvider.DeclareQueue(channel, fq, declareFailedQueueArgs)
		if err != nil {
			return err
		}
		err = b.amqpProvider.QueueExchangeBind(channel, fq, fq, b.config.AMQP.Exchange)
		if err != nil {
			return err
		}
	}

	if tq := b.getTimeoutQueue(); tq != "" && tq != b.getFailedQueue() {
		declareTimeoutQueueArgs := amqp.Table(b.config.AMQP.QueueDeclareArgs)
		// Bind Timeout Queue and Bind
		err = b.amqpProvider.DeclareQueue(channel, tq, declareTimeoutQueueArgs)
		if err != nil {
			return err
		}
		err = b.amqpProvider.QueueExchangeBind(channel, tq, tq, b.config.AMQP.Exchange)
		if err != nil {
			return err
		}
	}

	return nil
}

// StopConsumer stops the running consumer and waits until it has exited: new
// deliveries stop, deliveries already handed to workers are acknowledged and
// only then is the channel closed. It is safe to call when no consumer is
// running, and more than once.
func (b *AMQPBroker) StopConsumer() {
	b.runMu.Lock()
	run := b.run
	b.runMu.Unlock()

	if run == nil {
		logger.ApplicationLogger.Warning("stop requested but no consumer is running")
		return
	}

	run.requestStop()

	select {
	case <-run.done:
	case <-time.After(b.drainTimeout() + consumerStopTimeout):
		logger.ApplicationLogger.Warning("timed out waiting for consumer to stop")
	}
}

// waitTimeout waits for wg, returning false if the timeout elapsed first.
func waitTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// consumerStopTimeout bounds the parts of a stop that do not depend on task
// run time, so shutdown can never hang forever.
const consumerStopTimeout = 30 * time.Second

// defaultTaskExecutionDuration mirrors the task registrar's default limit.
const defaultTaskExecutionDuration = 10 * time.Second

// drainTimeout is how long a stopping consumer waits for in-flight deliveries
// to be acknowledged. The registrar settles every delivery within its
// execution limit plus the time to publish a retry, so waiting that long
// guarantees a finished task is never requeued and run twice.
func (b *AMQPBroker) drainTimeout() time.Duration {
	exec := defaultTaskExecutionDuration
	if b.config.MaxTaskExecutionDuration > 0 {
		exec = time.Duration(b.config.MaxTaskExecutionDuration) * time.Second
	}
	confirm := 5 * time.Second
	if b.config.AMQP != nil && b.config.AMQP.PublishConfirmTimeout > 0 {
		confirm = time.Duration(b.config.AMQP.PublishConfirmTimeout) * time.Second
	}
	return exec + 3*confirm + 5*time.Second
}

// StartConsumer runs a consumer until it is stopped (StopConsumer or ctx,
// returning nil) or loses its connection or channel (returning an error), so
// the caller can reconnect.
func (b *AMQPBroker) StartConsumer(ctx context.Context, workerGroup workergroup.WorkerGroupInterface) error {
	if workerGroup == nil {
		return errors.ErrInvalidConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}

	run := &consumerRun{stop: make(chan struct{}), done: make(chan struct{})}
	b.runMu.Lock()
	if b.run != nil {
		b.runMu.Unlock()
		return fmt.Errorf("consumer is already running")
	}
	b.run = run
	b.runMu.Unlock()
	defer func() {
		b.runMu.Lock()
		b.run = nil
		b.runMu.Unlock()
		close(run.done)
	}()

	// The consumer gets a connection of its own: RabbitMQ blocks publishing
	// connections under flow control, and a consumer sharing one could then
	// no longer acknowledge, so the queue could never drain.
	conn, err := b.amqpProvider.GetConsumerConnection()
	if err != nil {
		return err
	}
	defer func() {
		if !conn.IsClosed() {
			_ = conn.Close()
		}
	}()

	channel, _, err := b.amqpProvider.CreateAmqpChannel(conn, false)
	if err != nil {
		return err
	}

	// Deliveries handed to workers; the channel must outlive them, because an
	// ack on a closed channel fails and RabbitMQ then redelivers a task that
	// has already run.
	var inflight sync.WaitGroup
	// dispatchCtx aborts a hand-over that is waiting for a free worker.
	dispatchCtx, cancelDispatch := context.WithCancel(ctx)
	defer cancelDispatch()
	// A stop must not wait for a worker to free up just to hand over one more
	// message; abandoning the hand-over leaves it unacked for redelivery.
	go func() {
		select {
		case <-run.stop:
			cancelDispatch()
		case <-dispatchCtx.Done():
		}
	}()

	healthy := true
	defer func() {
		if healthy && !waitTimeout(&inflight, b.drainTimeout()) {
			logger.ApplicationLogger.Warning("timed out waiting for in-flight tasks to be acknowledged; they will be redelivered")
		}
		if err := b.amqpProvider.CloseAmqpChannel(channel); err != nil {
			logger.ApplicationLogger.Error("failed to close amqp channel", err)
		}
	}()

	if err = b.amqpProvider.SetChannelQoS(channel, b.getQueuePrefetchCount(workerGroup)); err != nil {
		logger.ApplicationLogger.Error("failed to set channel qos, exit", err)
		return err
	}

	consumerTag := consumerTagFor(workerGroup.GetWorkerGroupName())
	deliveries, err := b.amqpProvider.CreateConsumer(channel, b.getTaskQueue(), consumerTag)
	if err != nil {
		logger.ApplicationLogger.Error("failed to get deliveries, exit", err)
		return err
	}

	logger.ApplicationLogger.Info("[*] Waiting for messages. To exit press CTRL+C")

	connClosed := conn.NotifyClose(make(chan *amqp.Error, 1))
	chClosed := channel.NotifyClose(make(chan *amqp.Error, 1))
	cancelled := channel.NotifyCancel(make(chan string, 1))

	// stopConsuming asks RabbitMQ for no more deliveries; whatever was
	// prefetched but not handed out is requeued when the channel closes.
	stopConsuming := func() {
		cancelDispatch()
		if err := channel.Cancel(consumerTag, false); err != nil {
			logger.ApplicationLogger.Warning("failed to cancel consumer: ", err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			logger.ApplicationLogger.Warning("context cancelled, consumer exiting")
			stopConsuming()
			return nil
		case <-run.stop:
			logger.ApplicationLogger.Warning("stop request in consumer, exit")
			stopConsuming()
			return nil
		case tag := <-cancelled:
			logger.ApplicationLogger.Error("RabbitMQ cancelled the consumer, exit")
			return fmt.Errorf("consumer cancelled by broker: %s", tag)
		case amqpErr := <-b.amqpErrorChannel:
			logger.ApplicationLogger.Error("error in consumer, exit", amqpErr)
			healthy = false
			return amqpErr
		case err := <-connClosed:
			logger.ApplicationLogger.Error("AMQP connection closed — RabbitMQ restarted:", err)
			healthy = false
			return connectionError(err, "amqp connection closed")
		case err := <-chClosed:
			logger.ApplicationLogger.Error("AMQP channel closed — RabbitMQ restarted:", err)
			healthy = false
			return connectionError(err, "amqp channel closed")
		case d, ok := <-deliveries:
			if !ok {
				logger.ApplicationLogger.Error("deliveries channel closed, exiting consumer loop")
				healthy = false
				return errors.ErrDeliveriesChannelClosed
			}
			accepted, err := b.processDelivery(dispatchCtx, d, workerGroup, &inflight)
			if err != nil {
				// A single bad delivery must not tear down the consumer.
				logger.ApplicationLogger.Warning("delivery in error: ", err)
			}
			if !accepted {
				// Stopping while waiting for a worker; the loop picks up
				// the reason on its next turn.
				continue
			}
		}
	}
}

// consumerTagFor builds a consumer tag that is unique per consumer, so the
// consumer can be cancelled by tag. An empty tag would be generated inside
// amqp091 and never returned.
func consumerTagFor(name string) string {
	if name == "" {
		name = "paota"
	}
	return fmt.Sprintf("%s-%d-%d", name, os.Getpid(), consumerSeq.Add(1))
}

var consumerSeq atomic.Uint64

// connectionError normalises the nil *amqp.Error that NotifyClose delivers on a
// graceful close into a non-nil error, so callers can rely on `err != nil`
// meaning "the consumer must be restarted".
func connectionError(err *amqp.Error, msg string) error {
	if err == nil {
		return fmt.Errorf("%s", msg)
	}
	return err
}

func (b *AMQPBroker) getDelayedQueue() string {
	return b.config.AMQP.DelayedQueue
}

func (b *AMQPBroker) getFailedQueue() string {
	return b.config.AMQP.FailedQueue
}

func (b *AMQPBroker) getTimeoutQueue() string {
	return b.config.AMQP.TimeoutQueue
}

// getQueuePrefetchCount returns the configured prefetch. Zero means unlimited
// to RabbitMQ, which pulls the whole queue into this process's memory and
// redelivers all of it on every restart, so it defaults to twice the number of
// workers instead.
func (b *AMQPBroker) getQueuePrefetchCount(workerGroup workergroup.WorkerGroupInterface) int {
	if b.config.AMQP.PrefetchCount > 0 {
		return b.config.AMQP.PrefetchCount
	}
	if workerGroup != nil && workerGroup.GetConcurrency() > 0 {
		return int(workerGroup.GetConcurrency()) * 2
	}
	return 2
}

func (b *AMQPBroker) getDelayedQueueDLX() string {
	return b.config.AMQP.Exchange
}

func (b *AMQPBroker) getExchangeName() string {
	return b.config.AMQP.Exchange
}

func (b *AMQPBroker) getExchangeType() string {
	return b.config.AMQP.ExchangeType
}

func (b *AMQPBroker) getTaskQueue() string {
	return b.config.TaskQueueName
}

func (b *AMQPBroker) getTaskTTL(task *schema.Signature) int64 {
	// If ETA is not defined, no delay
	if task.ETA == nil {
		return 0
	}

	now := time.Now().UTC()
	if task.ETA.After(now) {
		return int64(task.ETA.Sub(now) / time.Millisecond)
	}

	return 0
}

// delayBucketTTLsMs is the fixed retry wait that gets a dedicated delay queue.
// The queue has a matching x-message-ttl, so every retry expires after 2 s
// and moves to the task queue. Keep this in sync with retryInterval in the
// task registrar.
var delayBucketTTLsMs = []int64{2000}

// delayBucketSlackMs is how far below a bucket TTL a computed delay may land
// and still use that bucket. Publish happens a few milliseconds after the ETA
// is chosen, so a 2 s retry often arrives as 1990 ms.
const delayBucketSlackMs int64 = 200

func delayBucketQueueName(delayedQueue string, ttlMs int64) string {
	return fmt.Sprintf("%s.%d", delayedQueue, ttlMs)
}

func (b *AMQPBroker) delayBucketQueue(delayMs int64) string {
	dq := b.getDelayedQueue()
	if dq == "" || delayMs <= 0 {
		return ""
	}
	for _, ttlMs := range delayBucketTTLsMs {
		if delayMs <= ttlMs && ttlMs-delayMs <= delayBucketSlackMs {
			return delayBucketQueueName(dq, ttlMs)
		}
	}
	return ""
}

func (b *AMQPBroker) declareDelayBucketQueues(channel *amqp.Channel) error {
	dq := b.getDelayedQueue()
	if dq == "" {
		return nil
	}
	for _, ttlMs := range delayBucketTTLsMs {
		args := amqp.Table{
			"x-dead-letter-exchange":    b.getDelayedQueueDLX(),
			"x-dead-letter-routing-key": b.getRoutingKey(),
			"x-message-ttl":             int32(ttlMs),
		}
		if err := b.amqpProvider.DeclareQueue(channel, delayBucketQueueName(dq, ttlMs), args); err != nil {
			return err
		}
	}
	return nil
}

func (b *AMQPBroker) bindDelayBucketQueues(channel *amqp.Channel) error {
	dq := b.getDelayedQueue()
	if dq == "" {
		return nil
	}
	for _, ttlMs := range delayBucketTTLsMs {
		name := delayBucketQueueName(dq, ttlMs)
		if err := b.amqpProvider.QueueExchangeBind(channel, name, name, b.getDelayedQueueDLX()); err != nil {
			return err
		}
	}
	return nil
}
