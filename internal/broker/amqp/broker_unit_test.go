package amqp

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/surendratiwari3/paota/config"
	"github.com/surendratiwari3/paota/internal/provider"
	"github.com/surendratiwari3/paota/schema"
	appErrors "github.com/surendratiwari3/paota/schema/errors"
)

// capturingProvider records what was published without touching a real broker.
type capturingProvider struct {
	provider.AmqpProviderInterface

	mu           sync.Mutex
	routingKeys  []string
	exchanges    []string
	messages     []amqp.Publishing
	publishError error
}

func (c *capturingProvider) AmqpPublishWithConfirm(_ context.Context, routingKey string, msg amqp.Publishing, exchange string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.publishError != nil {
		return c.publishError
	}
	c.routingKeys = append(c.routingKeys, routingKey)
	c.exchanges = append(c.exchanges, exchange)
	c.messages = append(c.messages, msg)
	return nil
}

func (c *capturingProvider) lastPublish() (string, amqp.Publishing) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.messages) - 1
	return c.routingKeys[n], c.messages[n]
}

func testBroker(cfg *config.Config) (*AMQPBroker, *capturingProvider) {
	prov := &capturingProvider{}
	return &AMQPBroker{
		config:       cfg,
		amqpProvider: prov,
	}, prov
}

func brokerConfig() *config.Config {
	return &config.Config{
		Broker:        "amqp",
		TaskQueueName: "paota_tasks",
		AMQP: &config.AMQPConfig{
			Url:                "amqp://localhost:5672",
			Exchange:           "paota_task_exchange",
			ExchangeType:       "direct",
			BindingKey:         "paota_task_binding_key",
			DelayedQueue:       "paota_task_delayed_queue",
			FailedQueue:        "paota_task_failed_queue",
			TimeoutQueue:       "paota_task_timeout_queue",
			PrefetchCount:      10,
			ConnectionPoolSize: 2,
		},
	}
}

// --- construction -----------------------------------------------------------

// TestNewAMQPBrokerRejectsMissingConfig covers a nil dereference on start-up.
func TestNewAMQPBrokerRejectsMissingConfig(t *testing.T) {
	tests := []struct {
		name     string
		provider config.ConfigProvider
	}{
		{"nil provider", nil},
		{"nil config", &stubConfigProvider{cfg: nil}},
		{"nil amqp section", &stubConfigProvider{cfg: &config.Config{Broker: "amqp"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotPanics(t, func() {
				brk, err := NewAMQPBroker(tt.provider)
				assert.Nil(t, brk)
				assert.ErrorIs(t, err, appErrors.ErrNilConfig)
			})
		})
	}
}

type stubConfigProvider struct{ cfg *config.Config }

func (s *stubConfigProvider) ReadFromEnv() error                       { return nil }
func (s *stubConfigProvider) SetApplicationConfig(config.Config) error { return nil }
func (s *stubConfigProvider) ValidateConfig(config.Config) error       { return nil }
func (s *stubConfigProvider) GetConfig() *config.Config                { return s.cfg }

// --- routing ----------------------------------------------------------------

func TestGetRoutingKey(t *testing.T) {
	tests := []struct {
		name         string
		exchangeType string
		bindingKey   string
		expected     string
	}{
		{"direct exchange uses binding key", "direct", "paota_task_binding_key", "paota_task_binding_key"},
		{"topic exchange uses queue name", "topic", "paota_task_binding_key", "paota_tasks"},
		{"empty binding key uses queue name", "direct", "", "paota_tasks"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := brokerConfig()
			cfg.AMQP.ExchangeType = tt.exchangeType
			cfg.AMQP.BindingKey = tt.bindingKey
			b, _ := testBroker(cfg)

			assert.Equal(t, tt.expected, b.getRoutingKey())
		})
	}
}

// TestGetRoutingKeyWithNilAmqpConfig covers a nil dereference: the nil check
// lived in isDirectExchange but getRoutingKey read BindingKey first.
func TestGetRoutingKeyWithNilAmqpConfig(t *testing.T) {
	b, _ := testBroker(&config.Config{TaskQueueName: "paota_tasks"})

	assert.NotPanics(t, func() {
		assert.Equal(t, "paota_tasks", b.getRoutingKey())
	})
}

// --- publishing -------------------------------------------------------------

func TestPublishUsesDefaultRoutingKey(t *testing.T) {
	b, prov := testBroker(brokerConfig())

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{Name: "sendEmail"}))

	routingKey, msg := prov.lastPublish()
	assert.Equal(t, "paota_task_binding_key", routingKey)
	assert.Equal(t, amqp.Persistent, msg.DeliveryMode, "tasks must survive a broker restart")
}

func TestPublishHonoursExplicitRoutingKey(t *testing.T) {
	b, prov := testBroker(brokerConfig())

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		Name:       "sendEmail",
		RoutingKey: "custom_queue",
	}))

	routingKey, _ := prov.lastPublish()
	assert.Equal(t, "custom_queue", routingKey)
}

// TestPublishDelayedMessageStillHasRoutingKey covers messages published into
// the void: with an ETA set and no explicit routing key, the routing key
// defaulting was skipped and the broker dropped the message.
func TestPublishDelayedMessageStillHasRoutingKey(t *testing.T) {
	b, prov := testBroker(brokerConfig())
	eta := time.Now().UTC().Add(30 * time.Second)

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		Name: "sendEmail",
		ETA:  &eta,
	}))

	routingKey, msg := prov.lastPublish()
	assert.NotEmpty(t, routingKey, "a delayed message must still be routable")
	// It waits in the delay queue, which dead-letters it to the task queue.
	assert.Equal(t, "paota_task_delayed_queue", routingKey)
	assert.NotEmpty(t, msg.Expiration, "a delayed message must carry a TTL")
}

func TestDelayBucketQueueMatchesRetryBackoff(t *testing.T) {
	b, _ := testBroker(brokerConfig())

	assert.Equal(t, "paota_task_delayed_queue.2000", b.delayBucketQueue(2000))
	assert.Equal(t, "paota_task_delayed_queue.2000", b.delayBucketQueue(1980), "publish latency still belongs on the 2s queue")
	assert.Equal(t, "", b.delayBucketQueue(60000), "a 60s ETA is not the retry interval")
	assert.Equal(t, "", b.delayBucketQueue(1500), "a timeout-capped wait is not the retry interval")
	assert.Equal(t, "", b.delayBucketQueue(5000), "a 5s ETA is not the retry interval")
}

func TestPublishSerialisesFullSignatureWhenNoRawArgs(t *testing.T) {
	b, prov := testBroker(brokerConfig())

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		UUID: "task_1",
		Name: "sendEmail",
	}))

	_, msg := prov.lastPublish()
	var decoded schema.Signature
	require.NoError(t, json.Unmarshal(msg.Body, &decoded))
	assert.Equal(t, "sendEmail", decoded.Name)
	assert.Equal(t, "task_1", decoded.UUID)
}

func TestPublishUsesRawArgsAsBody(t *testing.T) {
	b, prov := testBroker(brokerConfig())
	raw := json.RawMessage(`{"to":"someone@example.com"}`)

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		UUID:    "task_1",
		Name:    "sendEmail",
		RawArgs: raw,
	}))

	_, msg := prov.lastPublish()
	assert.JSONEq(t, string(raw), string(msg.Body))
	assert.Equal(t, "sendEmail", msg.Headers["task_name"])
}

func TestPublishRejectsNilSignature(t *testing.T) {
	b, _ := testBroker(brokerConfig())

	assert.NotPanics(t, func() {
		assert.Error(t, b.Publish(context.Background(), nil))
	})
}

// TestBuildHeadersRoundTrip is the header contract between publisher and
// consumer: every field the consumer reads must actually be written.
func TestBuildHeadersRoundTrip(t *testing.T) {
	createdAt := time.Now().UTC().Truncate(time.Second)
	eta := createdAt.Add(time.Minute)
	sig := &schema.Signature{
		UUID:                        "task_1",
		Name:                        "sendEmail",
		RoutingKey:                  "paota_tasks",
		Priority:                    7,
		RetryCount:                  3,
		RetryTimeout:                60,
		WaitTime:                    2,
		RetriesDone:                 1,
		TaskTimeOut:                 30,
		IgnoreWhenTaskNotRegistered: true,
		CreatedAt:                   &createdAt,
		ETA:                         &eta,
	}

	headers := buildHeadersFromSignature(sig)

	// The headers have to be encodable by amqp091 or the publish fails at
	// runtime.
	require.NoError(t, headers.Validate())

	assert.Equal(t, "task_1", headers["uuid"])
	assert.Equal(t, "sendEmail", headers["task_name"])
	assert.Equal(t, 3, headers["retry_count"])
	assert.Equal(t, 60, headers["retry_timeout"])
	assert.Equal(t, 30, headers["timeout"])
	assert.Equal(t, 2, headers["wait_time"])
	assert.Equal(t, 1, headers["retries_done"])
	assert.Equal(t, true, headers["ignore_if_unregistered"])
	assert.Equal(t, createdAt.Unix(), headers["created_at"])
	assert.Equal(t, eta.Unix(), headers["eta"])
	// These two were read by the consumer but never written by the publisher.
	assert.Equal(t, "paota_tasks", headers["routing_key"])
	assert.Equal(t, 7, headers["priority"])
}

func TestBuildHeadersOmitsUnsetTimestamps(t *testing.T) {
	headers := buildHeadersFromSignature(&schema.Signature{Name: "sendEmail"})

	require.NoError(t, headers.Validate())
	_, hasCreatedAt := headers["created_at"]
	_, hasETA := headers["eta"]
	assert.False(t, hasCreatedAt)
	assert.False(t, hasETA)
}

// --- delay calculation ------------------------------------------------------

func TestGetTaskTTL(t *testing.T) {
	b, _ := testBroker(brokerConfig())
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	future := now.Add(10 * time.Second)

	assert.Equal(t, int64(0), b.getTaskTTL(&schema.Signature{}), "no ETA means no delay")
	assert.Equal(t, int64(0), b.getTaskTTL(&schema.Signature{ETA: &past}), "an ETA in the past means no delay")

	ttl := b.getTaskTTL(&schema.Signature{ETA: &future})
	assert.Greater(t, ttl, int64(0))
	assert.LessOrEqual(t, ttl, int64(10_000))

	// Priority and a start timeout must not collapse the delay to 5 ms:
	// retries of a timed task would otherwise skip their backoff and the
	// task would bounce between the delay queue and the worker.
	highPriorityTTL := b.getTaskTTL(&schema.Signature{
		ETA:         &future,
		Priority:    5,
		TaskTimeOut: 30,
		CreatedAt:   &now,
	})
	assert.Greater(t, highPriorityTTL, int64(5))
	assert.LessOrEqual(t, highPriorityTTL, int64(10_000))
}

// --- lifecycle --------------------------------------------------------------

// TestStopConsumerWithoutConsumer covers a guaranteed deadlock: StopConsumer
// used to block forever on an unbuffered channel nobody was reading.
func TestStopConsumerWithoutConsumer(t *testing.T) {
	b, _ := testBroker(brokerConfig())

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.StopConsumer()
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("StopConsumer deadlocked when no consumer was running")
	}
}

func TestStopConsumerIsIdempotent(t *testing.T) {
	b, _ := testBroker(brokerConfig())

	assert.NotPanics(t, func() {
		b.StopConsumer()
		b.StopConsumer()
	})
}

func TestStartConsumerRejectsNilWorkerGroup(t *testing.T) {
	b, _ := testBroker(brokerConfig())

	err := b.StartConsumer(context.Background(), nil)

	assert.Error(t, err)
	assert.Nil(t, b.run)
}

func TestConnectionErrorIsNeverNil(t *testing.T) {
	// NotifyClose delivers a nil *amqp.Error on a graceful close; the caller
	// relies on a non-nil error meaning "restart the consumer".
	assert.Error(t, connectionError(nil, "amqp channel closed"))
	assert.EqualError(t, connectionError(nil, "amqp channel closed"), "amqp channel closed")

	amqpErr := &amqp.Error{Code: 320, Reason: "connection closed"}
	assert.ErrorIs(t, connectionError(amqpErr, "ignored"), amqpErr)
}

func TestWaitTimeout(t *testing.T) {
	var wg sync.WaitGroup
	assert.True(t, waitTimeout(&wg, time.Second), "an empty wait group returns immediately")

	wg.Add(1)
	assert.False(t, waitTimeout(&wg, 50*time.Millisecond), "a blocked wait group must time out")
	wg.Done()
}

// --- hardening --------------------------------------------------------------

// TestPublishRoutesDelayedTasksThroughDelayQueue: a task with an ETA must go
// to the delay queue, not the task queue, where a TTL either does nothing (the
// message is consumed at once) or deletes it (nobody is consuming).
func TestPublishRoutesDelayedTasksThroughDelayQueue(t *testing.T) {
	cfg := brokerConfig()
	eta := time.Now().UTC().Add(5 * time.Second)

	for _, rk := range []string{"", cfg.AMQP.BindingKey, cfg.TaskQueueName} {
		b, prov := testBroker(cfg)
		require.NoError(t, b.Publish(context.Background(), &schema.Signature{Name: "t", RoutingKey: rk, ETA: &eta}))

		key, msg := prov.lastPublish()
		assert.Equal(t, cfg.AMQP.DelayedQueue, key, "routing key %q", rk)
		assert.NotEmpty(t, msg.Expiration, "routing key %q", rk)
	}
}

func TestPublishKeepsTTLOnExplicitDelayQueue(t *testing.T) {
	cfg := brokerConfig()
	b, prov := testBroker(cfg)
	eta := time.Now().UTC().Add(2 * time.Second)

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{Name: "t", RoutingKey: cfg.AMQP.DelayedQueue, ETA: &eta}))

	key, msg := prov.lastPublish()
	assert.Equal(t, cfg.AMQP.DelayedQueue+".2000", key)
	assert.Empty(t, msg.Expiration, "the 2s bucket queue already has a queue TTL")
}

func TestPublishArbitraryETAUsesPerMessageTTL(t *testing.T) {
	cfg := brokerConfig()
	b, prov := testBroker(cfg)
	eta := time.Now().UTC().Add(60 * time.Second)

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{Name: "t", ETA: &eta}))

	key, msg := prov.lastPublish()
	assert.Equal(t, cfg.AMQP.DelayedQueue, key)
	assert.NotEmpty(t, msg.Expiration)
}

// TestPublishPastETAOnDelayQueueGoesToTaskQueue: a delay queue has no
// consumer, so a message published there without a TTL never leaves.
func TestPublishPastETAOnDelayQueueGoesToTaskQueue(t *testing.T) {
	cfg := brokerConfig()
	b, prov := testBroker(cfg)
	past := time.Now().UTC().Add(-time.Second)

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		Name:       "t",
		RoutingKey: cfg.AMQP.DelayedQueue,
		ETA:        &past,
	}))

	key, msg := prov.lastPublish()
	assert.Equal(t, cfg.AMQP.BindingKey, key)
	assert.Empty(t, msg.Expiration)
}

// TestPublishNeverSetsTTLOnOtherQueues: the failed and timeout queues have
// nothing that releases a delayed message, so a TTL would only delete it.
func TestPublishNeverSetsTTLOnOtherQueues(t *testing.T) {
	cfg := brokerConfig()
	eta := time.Now().UTC().Add(time.Hour)

	for _, rk := range []string{cfg.AMQP.FailedQueue, cfg.AMQP.TimeoutQueue, "some_other_service"} {
		b, prov := testBroker(cfg)
		require.NoError(t, b.Publish(context.Background(), &schema.Signature{Name: "t", RoutingKey: rk, ETA: &eta}))

		key, msg := prov.lastPublish()
		assert.Equal(t, rk, key)
		assert.Empty(t, msg.Expiration, "a TTL on %s would expire the message there", rk)
	}
}

// TestPublishWithoutDelayQueueDoesNotExpire: with no delay queue configured an
// ETA cannot be honoured; the task must still run rather than expire.
func TestPublishWithoutDelayQueueDoesNotExpire(t *testing.T) {
	cfg := brokerConfig()
	cfg.AMQP.DelayedQueue = ""
	b, prov := testBroker(cfg)
	eta := time.Now().UTC().Add(time.Hour)

	require.NoError(t, b.Publish(context.Background(), &schema.Signature{Name: "t", ETA: &eta}))

	_, msg := prov.lastPublish()
	assert.Empty(t, msg.Expiration)
}

func TestPrefetchDefaultsToWorkerCount(t *testing.T) {
	cfg := brokerConfig()
	b, _ := testBroker(cfg)
	assert.Equal(t, 10, b.getQueuePrefetchCount(&stubWorkerGroup{concurrency: 3}), "explicit prefetch wins")

	cfg.AMQP.PrefetchCount = 0
	assert.Equal(t, 6, b.getQueuePrefetchCount(&stubWorkerGroup{concurrency: 3}),
		"prefetch 0 means unlimited to RabbitMQ; it must default to a bound")
	assert.Equal(t, 2, b.getQueuePrefetchCount(nil))
}

func TestDrainTimeoutCoversTaskExecution(t *testing.T) {
	cfg := brokerConfig()
	cfg.MaxTaskExecutionDuration = 120
	cfg.AMQP.PublishConfirmTimeout = 2
	b, _ := testBroker(cfg)

	assert.GreaterOrEqual(t, b.drainTimeout(), 126*time.Second,
		"a stop must wait at least as long as a task may run plus its retry publish")
}

// TestTrackingAcknowledgerSettlesOnce: the in-flight count must drop exactly
// once per delivery, whichever way and however often it is settled.
func TestTrackingAcknowledgerSettlesOnce(t *testing.T) {
	for name, settle := range map[string]func(a amqp.Acknowledger) error{
		"ack":    func(a amqp.Acknowledger) error { return a.Ack(1, false) },
		"nack":   func(a amqp.Acknowledger) error { return a.Nack(1, false, true) },
		"reject": func(a amqp.Acknowledger) error { return a.Reject(1, false) },
	} {
		t.Run(name, func(t *testing.T) {
			var wg sync.WaitGroup
			wg.Add(1)
			inner := &countingAcknowledger{}
			tracked := newTrackingAcknowledger(inner, wg.Done)

			require.NoError(t, settle(tracked))
			assert.NotPanics(t, func() { _ = settle(tracked) }, "settling twice must not call Done twice")
			assert.True(t, waitTimeout(&wg, time.Second))
			assert.Equal(t, int64(2), inner.calls.Load(), "calls still reach RabbitMQ")
		})
	}
}

func TestTrackingAcknowledgerWithoutInner(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	tracked := newTrackingAcknowledger(nil, wg.Done)

	assert.ErrorIs(t, tracked.Ack(1, false), amqp.ErrClosed)
	assert.True(t, waitTimeout(&wg, time.Second))
}

// TestProcessDeliveryNotAcceptedIsNotInFlight: a delivery the worker group
// refuses (stopping) must not hold the drain open until it times out.
func TestProcessDeliveryNotAcceptedIsNotInFlight(t *testing.T) {
	b, _ := testBroker(brokerConfig())
	var inflight sync.WaitGroup

	accepted, err := b.processDelivery(context.Background(),
		amqp.Delivery{Body: []byte("{}"), Acknowledger: &countingAcknowledger{}},
		&stubWorkerGroup{refuse: true}, &inflight)

	assert.NoError(t, err)
	assert.False(t, accepted)
	assert.True(t, waitTimeout(&inflight, time.Second))
}

func TestProcessDeliveryTracksUntilSettled(t *testing.T) {
	b, _ := testBroker(brokerConfig())
	var inflight sync.WaitGroup
	wg := &stubWorkerGroup{}

	accepted, err := b.processDelivery(context.Background(),
		amqp.Delivery{Body: []byte("{}"), Acknowledger: &countingAcknowledger{}}, wg, &inflight)
	require.NoError(t, err)
	require.True(t, accepted)

	assert.False(t, waitTimeout(&inflight, 50*time.Millisecond), "still in flight until a worker settles it")
	require.NoError(t, wg.last.Ack(false))
	assert.True(t, waitTimeout(&inflight, time.Second))
}

func TestConsumerTagsAreUnique(t *testing.T) {
	a, b := consumerTagFor("group"), consumerTagFor("group")
	assert.NotEqual(t, a, b)
	assert.NotEmpty(t, consumerTagFor(""))
}

// TestStopConsumerHasNoStaleSignal: a consumer that exited on its own must not
// leave a "done" behind that makes the next StopConsumer return early, and a
// stop must not leak into the next run.
func TestStopConsumerHasNoStaleSignal(t *testing.T) {
	b, _ := testBroker(brokerConfig())

	first := &consumerRun{stop: make(chan struct{}), done: make(chan struct{})}
	b.run = first
	first.requestStop()
	first.requestStop()
	b.run = nil
	close(first.done)

	second := &consumerRun{stop: make(chan struct{}), done: make(chan struct{})}
	b.run = second
	select {
	case <-second.stop:
		t.Fatal("a stop from the previous run reached the new one")
	default:
	}

	returned := make(chan struct{})
	go func() { b.StopConsumer(); close(returned) }()
	select {
	case <-returned:
		t.Fatal("StopConsumer returned before the running consumer finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(second.done)
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("StopConsumer did not return after the consumer finished")
	}
}

type countingAcknowledger struct{ calls atomic.Int64 }

func (c *countingAcknowledger) Ack(uint64, bool) error        { c.calls.Add(1); return nil }
func (c *countingAcknowledger) Nack(uint64, bool, bool) error { c.calls.Add(1); return nil }
func (c *countingAcknowledger) Reject(uint64, bool) error     { c.calls.Add(1); return nil }

type stubWorkerGroup struct {
	concurrency uint
	refuse      bool
	last        amqp.Delivery
}

func (s *stubWorkerGroup) GetWorkerGroupName() string { return "stub" }
func (s *stubWorkerGroup) GetConcurrency() uint       { return s.concurrency }
func (s *stubWorkerGroup) AssignJob(job interface{})  { s.AssignJobContext(context.Background(), job) }
func (s *stubWorkerGroup) AssignJobContext(_ context.Context, job interface{}) bool {
	if s.refuse {
		return false
	}
	s.last = job.(amqp.Delivery)
	return true
}
func (s *stubWorkerGroup) Start() {}
func (s *stubWorkerGroup) Stop()  {}
