//go:build integration

package integration

import (
	"context"
	"fmt"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/surendratiwari3/paota/schema"
	"github.com/surendratiwari3/paota/workerpool"
)

// total is the number of times the task ran, duplicates included.
func (r *recorder) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.seen {
		n += c
	}
	return n
}

// publishRaw puts a message on the task queue without going through paota, to
// simulate other publishers and corrupted messages.
func publishRaw(t *testing.T, topo testTopology, msg amqp.Publishing) {
	t.Helper()
	conn, err := amqp.Dial(amqpURL())
	require.NoError(t, err)
	defer conn.Close()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer ch.Close()
	require.NoError(t, ch.PublishWithContext(context.Background(), topo.Exchange, topo.BindingKey, false, false, msg))
}

// TestGracefulShutdownAcksInFlightWork: a task that was running when Stop was
// called must be acknowledged once it finishes. If the consumer channel is
// closed under the running workers their acks fail, RabbitMQ requeues the
// messages and the next worker runs them a second time.
func TestGracefulShutdownAcksInFlightWork(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	const messages = 40

	rec := newRecorder(400 * time.Millisecond)
	pool, stop := startPool(t, topo, 4, rec)
	publishAll(t, pool, messages, "inflight")

	// Stop while the first batch is still running.
	eventually(t, 30*time.Second, func() bool { return rec.inFlight.Load() >= 4 }, "workers never got busy")
	stop()

	ran := rec.total()
	queued := queueDepth(t, topo.TaskQueue)
	t.Logf("ran %d before shutdown, %d left on the queue", ran, queued)
	assert.Equal(t, messages, ran+queued,
		"every task that ran must have left the queue (ran %d + queued %d != %d published)", ran, queued, messages)

	// A second worker drains the rest; nothing may run twice.
	_, stop2 := startPool(t, topo, 4, rec)
	defer stop2()
	eventually(t, 60*time.Second, func() bool { return rec.distinct() == messages }, "the queue was not drained")
	time.Sleep(time.Second)
	assert.Empty(t, rec.duplicates(), "tasks ran more than once across a graceful restart")
}

// TestShutdownWaitsForLongTask: Stop must let a running task finish and ack
// it, even when the task outlasts the old fixed 30 s drain window would allow
// for tasks shorter than MaxTaskExecutionDuration.
func TestShutdownWaitsForLongTask(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	rec := newRecorder(3 * time.Second)
	pool, stop := startPool(t, topo, 1, rec)
	publishAll(t, pool, 1, "long")

	eventually(t, 30*time.Second, func() bool { return rec.inFlight.Load() == 1 }, "task never started")
	stop()

	assert.Equal(t, 1, rec.total(), "the running task must have completed before Stop returned")
	assert.Equal(t, 0, queueDepth(t, topo.TaskQueue), "the completed task must not be requeued")
}

// TestDelayedTaskWaitsForETA: a task with an ETA must not run before it. With
// no routing key the message used to go straight to the task queue, where the
// per-message TTL has no effect on a message that is consumed at once.
func TestDelayedTaskWaitsForETA(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	var ranAt atomic.Int64
	pool, err := workerpool.NewWorkerPoolWithConfig(struct{}{}, 1, "integration", topo.config(1))
	require.NoError(t, err)
	require.NoError(t, pool.RegisterTasks(map[string]interface{}{
		taskName: func(*schema.Signature) error {
			ranAt.CompareAndSwap(0, time.Now().UnixNano())
			return nil
		},
	}))
	done := make(chan error, 1)
	go func() { done <- pool.Start() }()
	defer func() { pool.Stop(); <-done }()

	sig := newSignature(0, "eta")
	eta := time.Now().UTC().Add(3 * time.Second)
	sig.ETA = &eta
	sent := time.Now()
	_, err = pool.SendTaskWithContext(context.Background(), sig)
	require.NoError(t, err)

	eventually(t, 30*time.Second, func() bool { return ranAt.Load() != 0 }, "delayed task never ran")
	waited := time.Duration(ranAt.Load() - sent.UnixNano())
	assert.GreaterOrEqual(t, waited, 2500*time.Millisecond, "task ran %s after publish, before its ETA", waited)
}

// TestETAOnTaskQueueIsNotDroppedWithoutConsumer: a delayed task published while
// no worker is running must still be there when one starts. A per-message TTL
// on the task queue (which has no dead-letter exchange) used to make RabbitMQ
// silently discard it once the ETA passed.
func TestETAOnTaskQueueIsNotDroppedWithoutConsumer(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	publisher, err := workerpool.NewWorkerPoolWithConfig(struct{}{}, 1, "integration", topo.config(1))
	require.NoError(t, err)

	sig := newSignature(0, "eta-explicit")
	sig.RoutingKey = topo.BindingKey
	eta := time.Now().UTC().Add(2 * time.Second)
	sig.ETA = &eta
	_, err = publisher.SendTaskWithContext(context.Background(), sig)
	require.NoError(t, err)

	time.Sleep(4 * time.Second)

	rec := newRecorder(0)
	_, stop := startPool(t, topo, 1, rec)
	defer stop()
	eventually(t, 30*time.Second, func() bool { return rec.distinct() == 1 }, "the delayed task expired instead of running")
}

// TestParkedTaskWithETADoesNotExpire: an unregistered task that carries a
// future ETA is parked on the failed queue. Parking must strip the ETA, or the
// message expires out of the failed queue and is lost.
func TestParkedTaskWithETADoesNotExpire(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	rec := newRecorder(0)
	pool, stop := startPool(t, topo, 1, rec)
	defer stop()

	sig := newSignature(0, "park-eta")
	sig.Name = "taskThisWorkerDoesNotKnow"
	sig.RoutingKey = topo.BindingKey
	eta := time.Now().UTC().Add(3 * time.Second)
	sig.ETA = &eta
	_, err := pool.SendTaskWithContext(context.Background(), sig)
	require.NoError(t, err)

	eventually(t, 30*time.Second, func() bool { return queueDepth(t, topo.FailedQueue) == 1 }, "task was not parked")
	time.Sleep(5 * time.Second)
	assert.Equal(t, 1, queueDepth(t, topo.FailedQueue), "the parked task expired out of the failed queue")
}

// TestPoisonMessagesDoNotStopConsumer: garbage, empty and nameless messages
// from other publishers are rejected one by one; good tasks behind them still
// run.
func TestPoisonMessagesDoNotStopConsumer(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	rec := newRecorder(0)
	pool, stop := startPool(t, topo, 2, rec)
	defer stop()

	publishRaw(t, topo, amqp.Publishing{Body: []byte("{not json")})
	publishRaw(t, topo, amqp.Publishing{Body: []byte{}})
	publishRaw(t, topo, amqp.Publishing{Body: []byte(`{"Args":[]}`)})
	publishRaw(t, topo, amqp.Publishing{Body: []byte(`{}`), Headers: amqp.Table{"task_name": int32(7), "retry_count": "x"}})
	publishAll(t, pool, 20, "after-poison")

	eventually(t, 30*time.Second, func() bool { return rec.distinct() == 20 }, "good tasks behind poison messages did not run")
}

// TestConcurrentPublishersShareConnections: many goroutines publishing at once
// must reuse the pooled connections instead of dialling one per publish.
func TestConcurrentPublishersShareConnections(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	cfg := topo.config(1)
	cfg.AMQP.ConnectionPoolSize = 2
	publisher, err := workerpool.NewWorkerPoolWithConfig(struct{}{}, 1, "integration", cfg)
	require.NoError(t, err)

	before := connectionsCreated(t)
	var wg sync.WaitGroup
	var failures atomic.Int64
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := publisher.SendTaskWithContext(context.Background(), newSignature(g*10+i, "share")); err != nil {
					failures.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	created := connectionsCreated(t) - before

	assert.Zero(t, failures.Load())
	assert.Equal(t, 500, queueDepth(t, topo.TaskQueue))
	assert.LessOrEqual(t, created, 2, "500 concurrent publishes opened %d new connections", created)
}

// connectionsCreated reads RabbitMQ's lifetime connection counter.
func connectionsCreated(t *testing.T) int {
	t.Helper()
	name := containerName()
	if name == "" {
		t.Skip("set PAOTA_TEST_RABBITMQ_CONTAINER to count broker connections")
	}
	// connection_churn_metrics holds {Node, ConnectionsCreated, ConnectionsClosed, ...}.
	out, err := exec.Command("docker", "exec", name, "rabbitmqctl", "eval",
		`[T] = ets:lookup(connection_churn_metrics, node()), element(2, T).`).CombinedOutput()
	if err != nil {
		t.Fatalf("reading connection counter: %v: %s", err, out)
	}
	var n int
	_, err = fmt.Sscanf(string(out), "%d", &n)
	require.NoErrorf(t, err, "parsing %q", out)
	return n
}

// TestPublishRecoversAfterBrokerRestart: the shared publisher connections all
// die with the broker; publishing must recover on its own once it is back.
func TestPublishRecoversAfterBrokerRestart(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	publisher, err := workerpool.NewWorkerPoolWithConfig(struct{}{}, 1, "integration", topo.config(1))
	require.NoError(t, err)
	publishAll(t, publisher, 5, "before-restart")

	restartBroker(t)

	var lastErr error
	eventually(t, 30*time.Second, func() bool {
		_, lastErr = publisher.SendTaskWithContext(context.Background(), newSignature(99, "after-restart"))
		return lastErr == nil
	}, "publishing never recovered after the broker restart")
	assert.Equal(t, 6, queueDepth(t, topo.TaskQueue))
}

// TestStopWhileBrokerDown: shutting down while RabbitMQ is unreachable must
// return promptly instead of hanging on reconnect attempts.
func TestStopWhileBrokerDown(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	rec := newRecorder(0)
	_, stop := startPool(t, topo, 2, rec)

	stopBroker(t)
	t.Cleanup(func() { startBroker(t) })
	time.Sleep(2 * time.Second)

	start := time.Now()
	stop()
	assert.Less(t, time.Since(start), 15*time.Second, "Stop took %s with the broker down", time.Since(start))
}

// TestStopWithAllWorkersBusyStartsNothingNew: when every worker is busy and a
// delivery is waiting for one, Stop must abandon that hand-over (the message is
// redelivered later) rather than start another task during shutdown.
func TestStopWithAllWorkersBusyStartsNothingNew(t *testing.T) {
	requireBroker(t)
	topo := newTopology(t)
	t.Cleanup(func() { topo.cleanup(t) })

	rec := newRecorder(3 * time.Second)
	pool, stop := startPool(t, topo, 1, rec)
	publishAll(t, pool, 5, "busy")

	eventually(t, 30*time.Second, func() bool { return rec.inFlight.Load() == 1 }, "task never started")
	start := time.Now()
	stop()

	assert.Equal(t, 1, rec.total(), "a new task was started during shutdown")
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 4, queueDepth(t, topo.TaskQueue))
}
