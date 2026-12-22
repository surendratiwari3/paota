package provider

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/surendratiwari3/paota/config"
	appErrors "github.com/surendratiwari3/paota/schema/errors"
)

func poolConfig(size int) *config.AMQPConfig {
	return &config.AMQPConfig{
		// Port 1 is never a RabbitMQ broker, so dialling always fails fast.
		Url:                "amqp://guest:guest@127.0.0.1:1/",
		ConnectionPoolSize: size,
		HeartBeatInterval:  10,
		ConnectionTimeout:  1,
	}
}

func TestCreateConnectionPoolValidatesConfig(t *testing.T) {
	tests := []struct {
		name     string
		conf     *config.AMQPConfig
		expected error
	}{
		{"nil config", nil, appErrors.ErrNilConfig},
		{"zero pool size", &config.AMQPConfig{Url: "amqp://localhost:5672"}, appErrors.ErrInvalidConfig},
		{"negative pool size", &config.AMQPConfig{Url: "amqp://localhost:5672", ConnectionPoolSize: -1}, appErrors.ErrInvalidConfig},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prov := NewAmqpProvider(tt.conf)

			err := prov.CreateConnectionPool()

			assert.ErrorIs(t, err, tt.expected)
		})
	}
}

func TestCreateConnectionPoolReportsDialFailure(t *testing.T) {
	prov := NewAmqpProvider(poolConfig(2))

	err := prov.CreateConnectionPool()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "CreateConnectionPool failed")
}

func TestCreateConnectionRequiresConfig(t *testing.T) {
	prov := &amqpProvider{}

	conn, err := prov.CreateConnection()

	assert.Nil(t, conn)
	assert.ErrorIs(t, err, appErrors.ErrNilConfig)
}

// TestGetConnectionFromPoolSkipsDeadConnections: a closed connection sitting in
// the pool must never be handed to a publisher.
func TestGetConnectionFromPoolSkipsDeadConnections(t *testing.T) {
	prov := &amqpProvider{
		amqpConf: poolConfig(2),
		// A zero value connection reports itself as closed.
		ConnectionPool: []*amqp.Connection{nil, nil},
	}

	conn, err := prov.GetConnectionFromPool()

	// Every pooled entry was unusable, so the provider tried to dial a
	// replacement (which fails against a dead address) instead of returning a
	// broken connection.
	assert.Nil(t, conn)
	assert.Error(t, err)
	assert.Empty(t, prov.ConnectionPool, "dead connections must be evicted")
}

// TestGetAmqpConnectionNeverReturnsNilNil covers callers that dereferenced the
// (nil, nil) this used to return when the pool entry had the wrong type.
func TestGetAmqpConnectionNeverReturnsNilNil(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1)}

	conn, err := prov.GetAmqpConnection()

	assert.Nil(t, conn)
	assert.Error(t, err, "a nil connection must always come with an error")
}

func TestGetConnectionFromPoolAfterClose(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1)}
	require.NoError(t, prov.CloseConnection())

	conn, err := prov.GetConnectionFromPool()

	assert.Nil(t, conn)
	assert.ErrorIs(t, err, appErrors.ErrConnectionPoolClosed)
}

// TestReleaseConnectionToPoolIgnoresNonConnections keeps the release path total:
// it is called from deferred cleanups that cannot check the type themselves.
func TestReleaseConnectionToPoolIgnoresNonConnections(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(2)}

	assert.NoError(t, prov.ReleaseConnectionToPool(nil))
	assert.NoError(t, prov.ReleaseConnectionToPool("not a connection"))
	assert.NoError(t, prov.ReleaseConnectionToPool((*amqp.Connection)(nil)))
	assert.Empty(t, prov.ConnectionPool)
}

// TestReleaseConnectionToPoolIsBounded covers unbounded pool growth: releases
// used to append unconditionally, so a busy publisher grew the slice forever.
func TestReleaseConnectionToPoolIsBounded(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(2)}

	// Fill the pool to its configured size with placeholder entries.
	prov.ConnectionPool = []*amqp.Connection{nil, nil}

	require.NoError(t, prov.ReleaseConnectionToPool((*amqp.Connection)(nil)))

	assert.LessOrEqual(t, len(prov.ConnectionPool), 2)
}

func TestRemoveConnectionEvictsFromPool(t *testing.T) {
	first := &amqp.Connection{}
	second := &amqp.Connection{}
	prov := &amqpProvider{
		amqpConf:       poolConfig(2),
		ConnectionPool: []*amqp.Connection{first, second},
	}

	prov.removeConnection(first)

	assert.Equal(t, []*amqp.Connection{second}, prov.ConnectionPool)

	// Removing something that is not in the pool is a no-op, not a panic.
	assert.NotPanics(t, func() { prov.removeConnection(&amqp.Connection{}) })
	assert.Len(t, prov.ConnectionPool, 1)
}

func TestCloseConnectionIsIdempotent(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1)}

	assert.NoError(t, prov.CloseConnection())
	assert.NoError(t, prov.CloseConnection())
	assert.True(t, prov.closed)
	assert.Nil(t, prov.ConnectionPool)
}

func TestPublishConfirmTimeout(t *testing.T) {
	assert.Equal(t, defaultPublishConfirmTimeout, (&amqpProvider{}).publishConfirmTimeout())
	assert.Equal(t, defaultPublishConfirmTimeout,
		(&amqpProvider{amqpConf: &config.AMQPConfig{}}).publishConfirmTimeout())
	assert.Equal(t, 12*time.Second,
		(&amqpProvider{amqpConf: &config.AMQPConfig{PublishConfirmTimeout: 12}}).publishConfirmTimeout())
}

func TestPoolSizeFallsBackToDefault(t *testing.T) {
	assert.Equal(t, defaultConnectionPoolSize, (&amqpProvider{}).poolSize())
	assert.Equal(t, defaultConnectionPoolSize,
		(&amqpProvider{amqpConf: &config.AMQPConfig{ConnectionPoolSize: 0}}).poolSize())
	assert.Equal(t, 4, (&amqpProvider{amqpConf: &config.AMQPConfig{ConnectionPoolSize: 4}}).poolSize())
}

// TestPublishRetriesBeforeGivingUp: a publish must not fail on the first
// stale-connection error, which is exactly what a broker restart produces.
func TestPublishRetriesBeforeGivingUp(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1)}

	start := time.Now()
	err := prov.AmqpPublishWithConfirm(context.Background(), "key", amqp.Publishing{}, "exchange")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "publish failed after")
	// Each attempt dials and fails, so more than one attempt was made.
	assert.Greater(t, time.Since(start), 50*time.Millisecond)
}

func TestPublishHonoursCancelledContext(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := prov.AmqpPublishWithConfirm(ctx, "key", amqp.Publishing{}, "exchange")

	assert.ErrorIs(t, err, context.Canceled)
}

func TestNilArgumentsAreRejectedNotDereferenced(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1)}

	assert.NotPanics(t, func() {
		_, _, err := prov.CreateAmqpChannel(nil, false)
		assert.ErrorIs(t, err, appErrors.ErrInvalidConnectionPool)

		assert.NoError(t, prov.CloseAmqpChannel(nil))

		_, err = prov.CreateConsumer(nil, "queue", "tag")
		assert.ErrorIs(t, err, appErrors.ErrInvalidConnectionPool)

		assert.ErrorIs(t, prov.SetChannelQoS(nil, 1), appErrors.ErrInvalidConnectionPool)

		assert.ErrorIs(t, prov.AmqpPublish(context.Background(), nil, "key", amqp.Publishing{}, "exchange"),
			appErrors.ErrInvalidConnectionPool)
	})
}

// TestConcurrentPoolAccess runs under -race to check the pool's locking.
func TestConcurrentPoolAccess(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(4)}

	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = prov.GetConnectionFromPool()
		}()
		go func() {
			defer wg.Done()
			_ = prov.ReleaseConnectionToPool((*amqp.Connection)(nil))
		}()
	}
	wg.Wait()

	assert.LessOrEqual(t, len(prov.ConnectionPool), 4)
}

// --- shared pool --------------------------------------------------------------

// fakeDialer hands out placeholder connections and counts dials. A zero value
// amqp.Connection reports itself open, which is all the pool looks at.
type fakeDialer struct {
	mu    sync.Mutex
	dials int
	fail  bool
	delay time.Duration
}

func (f *fakeDialer) dial() (*amqp.Connection, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials++
	if f.fail {
		return nil, assert.AnError
	}
	return &amqp.Connection{}, nil
}

func (f *fakeDialer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

// TestConcurrentGetsShareConnections: 200 concurrent publishers must not open
// more connections than the pool size. Handing connections out exclusively
// used to dial one per concurrent publish.
func TestConcurrentGetsShareConnections(t *testing.T) {
	d := &fakeDialer{delay: 5 * time.Millisecond}
	prov := &amqpProvider{amqpConf: poolConfig(3), dial: d.dial}

	var wg sync.WaitGroup
	var failures sync.Map
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conn, err := prov.GetConnectionFromPool()
			if err != nil || conn == nil {
				failures.Store(i, err)
				return
			}
			_ = prov.ReleaseConnectionToPool(conn)
		}(i)
	}
	wg.Wait()

	failures.Range(func(k, v interface{}) bool { t.Errorf("get %v failed: %v", k, v); return true })
	assert.LessOrEqual(t, d.count(), 3)
	assert.Len(t, prov.ConnectionPool, d.count())
}

func TestGetConnectionFromPoolReusesWithoutRelease(t *testing.T) {
	d := &fakeDialer{}
	prov := &amqpProvider{amqpConf: poolConfig(1), dial: d.dial}

	first, err := prov.GetConnectionFromPool()
	require.NoError(t, err)
	second, err := prov.GetConnectionFromPool()
	require.NoError(t, err)

	assert.Same(t, first, second, "a pool of one shares its connection")
	assert.Equal(t, 1, d.count())
}

func TestGetConnectionFromPoolRoundRobins(t *testing.T) {
	a, b := &amqp.Connection{}, &amqp.Connection{}
	prov := &amqpProvider{amqpConf: poolConfig(2), ConnectionPool: []*amqp.Connection{a, b}}

	seen := map[*amqp.Connection]int{}
	for i := 0; i < 10; i++ {
		c, err := prov.GetAmqpConnection()
		require.NoError(t, err)
		seen[c]++
	}
	assert.Equal(t, 5, seen[a])
	assert.Equal(t, 5, seen[b])
}

// TestGetConnectionFromPoolFallsBackWhenGrowingFails: with one connection up
// and the dial for the second failing, publishers keep using the first.
func TestGetConnectionFromPoolFallsBackWhenGrowingFails(t *testing.T) {
	live := &amqp.Connection{}
	d := &fakeDialer{fail: true}
	prov := &amqpProvider{amqpConf: poolConfig(2), ConnectionPool: []*amqp.Connection{live}, dial: d.dial}

	for i := 0; i < 3; i++ {
		c, err := prov.GetAmqpConnection()
		require.NoError(t, err)
		assert.Same(t, live, c)
	}
}

func TestReleaseKeepsSharedConnectionInPool(t *testing.T) {
	d := &fakeDialer{}
	prov := &amqpProvider{amqpConf: poolConfig(2), dial: d.dial}

	conn, err := prov.GetConnectionFromPool()
	require.NoError(t, err)
	require.NoError(t, prov.ReleaseConnectionToPool(conn))
	require.NoError(t, prov.ReleaseConnectionToPool(conn))

	assert.Len(t, prov.ConnectionPool, 1, "releasing a pooled connection must not duplicate it")
}

// TestConsumerConnectionIsNotShared: the consumer's connection must stay out
// of the publisher pool, and Close must still close it.
func TestConsumerConnectionIsNotShared(t *testing.T) {
	d := &fakeDialer{}
	prov := &amqpProvider{amqpConf: poolConfig(2), dial: d.dial}

	conn, err := prov.GetConsumerConnection()
	require.NoError(t, err)
	require.NotNil(t, conn)

	assert.Empty(t, prov.ConnectionPool)
	assert.Contains(t, prov.dedicated, conn)

	prov.removeConnection(conn)
	assert.NotContains(t, prov.dedicated, conn, "a dead consumer connection is forgotten")
}

func TestConsumerConnectionAfterClose(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1), dial: (&fakeDialer{}).dial}
	require.NoError(t, prov.CloseConnection())

	_, err := prov.GetConsumerConnection()
	assert.ErrorIs(t, err, appErrors.ErrConnectionPoolClosed)
}

func TestConsumerConnectionDialFailure(t *testing.T) {
	prov := &amqpProvider{amqpConf: poolConfig(1), dial: (&fakeDialer{fail: true}).dial}

	conn, err := prov.GetConsumerConnection()
	assert.Nil(t, conn)
	assert.Error(t, err)
}

// TestCloseWakesWaitingGetters: callers waiting for an in-progress dial must
// return as soon as the provider is closed, not when the dial finishes.
func TestCloseWakesWaitingGetters(t *testing.T) {
	unblock := make(chan struct{})
	prov := &amqpProvider{amqpConf: poolConfig(1), dial: func() (*amqp.Connection, error) {
		<-unblock
		return nil, assert.AnError
	}}

	var returned atomic.Int64
	for i := 0; i < 5; i++ {
		go func() { _, _ = prov.GetConnectionFromPool(); returned.Add(1) }()
	}
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, prov.CloseConnection())

	// Four callers were waiting on the one dial in progress.
	assert.Eventually(t, func() bool { return returned.Load() == 4 }, time.Second, 10*time.Millisecond,
		"getters waiting on a dial hung after Close")
	close(unblock)
	assert.Eventually(t, func() bool { return returned.Load() == 5 }, time.Second, 10*time.Millisecond)
	assert.Empty(t, prov.ConnectionPool)
}
