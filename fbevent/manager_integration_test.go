package fbevent_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firebirdsql/fbx"
	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/fbevent"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbxtest"
	"github.com/stretchr/testify/require"
)

var eventNameCounter atomic.Uint64

func TestManagerUnixSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	connString := fbxtest.RequireUnixSocketDatabase(ctx, t)
	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() { require.NoError(t, manager.Close(context.Background())) }()

	eventName := nextEventName("UNIX")
	sub, err := manager.Subscribe(eventName, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, sub.Close()) }()

	notifier, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() { require.NoError(t, notifier.Close(context.Background())) }()
	require.NoError(t, postEvents(ctx, notifier, eventName))
	select {
	case event := <-sub.Events():
		require.Equal(t, eventName, event.EventName)
	case <-ctx.Done():
		t.Fatal("timed out waiting for Unix socket event")
	}
}

func TestManagerWaitForEventTimeout(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	eventName := nextEventName("TIMEOUT")
	count, err := manager.WaitForEvent(ctx, eventName, 250*time.Millisecond)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	require.Equal(t, -1, count)
}

func TestManagerWaitForEventTriggered(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	notifier, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, notifier.Close(context.Background()))
	}()

	eventA := nextEventName("A")
	triggerErrA := make(chan error, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		triggerErrA <- postEvents(ctx, notifier, eventA, eventA)
	}()

	countA, err := manager.WaitForEvent(ctx, eventA, 5*time.Second)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	require.Equal(t, 2, countA)
	require.NoError(t, <-triggerErrA)

	eventB := nextEventName("B")
	triggerErrB := make(chan error, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		triggerErrB <- postEvents(ctx, notifier, eventB)
	}()

	countB, err := manager.WaitForEvent(ctx, eventB, 5*time.Second)
	require.NoError(t, err)
	require.Equal(t, 1, countB)
	require.NoError(t, <-triggerErrB)
}

func TestManagerAddRemoveEventListener(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	notifier, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, notifier.Close(context.Background()))
	}()

	eventName := nextEventName("LISTENER")
	events := make(chan fbevent.DatabaseEvent, 4)
	listener := fbevent.EventListenerFunc(func(e fbevent.DatabaseEvent) {
		events <- e
	})

	listenerCloser, err := manager.AddEventListener(eventName, listener)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)

	require.NoError(t, postEvents(ctx, notifier, eventName))
	got := waitEvent(t, events, 5*time.Second)
	require.Equal(t, eventName, got.EventName)
	require.Equal(t, 1, got.EventCount)

	require.NoError(t, listenerCloser.Close())
	require.NoError(t, postEvents(ctx, notifier, eventName))

	select {
	case unexpected := <-events:
		t.Fatalf("unexpected event after listener removal: %+v", unexpected)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestManagerAddEventListenerWaitsForInitialCount(t *testing.T) {
	manager := connectWithEventRead(t, func(c net.Conn, p []byte) (int, error) {
		if _, err := c.Read(p); err != nil {
			return 0, err
		}
		return 0, io.EOF
	})
	closer, err := manager.AddEventListener(nextEventName("BASELINE"), fbevent.EventListenerFunc(func(fbevent.DatabaseEvent) {}))
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.ErrorIs(t, err, io.EOF)
	require.Nil(t, closer)
}

func TestManagerWaitForEventTimeoutDuringInitialCount(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	manager := connectWithEventRead(t, func(c net.Conn, p []byte) (int, error) {
		<-release
		return c.Read(p)
	})

	count, err := manager.WaitForEvent(t.Context(), nextEventName("BASELINE_TIMEOUT"), 100*time.Millisecond)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	require.Equal(t, -1, count)
}

func TestManagerCloseDuringFirstRegistration(t *testing.T) {
	reading, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	block := sync.OnceFunc(func() {
		close(reading)
		<-release
	})
	manager := connectWithEventRead(t, func(c net.Conn, p []byte) (int, error) {
		n, err := c.Read(p)
		if err == nil {
			block()
		}
		return n, err
	})
	added := make(chan error, 1)
	go func() {
		_, err := manager.AddEventListener(nextEventName("CLOSE"), fbevent.EventListenerFunc(func(fbevent.DatabaseEvent) {}))
		added <- err
	}()
	select {
	case <-reading:
	case err := <-added:
		if skipIfAuxEventPortUnavailable(t, err) {
			return
		}
		t.Fatalf("registration returned before the initial count: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Firebird did not send the initial count")
	}

	count, err := manager.WaitForEvent(t.Context(), nextEventName("OTHER"), 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, -1, count)
	require.NoError(t, manager.Close(t.Context()))
	require.ErrorContains(t, <-added, "disconnected")
}

func connectWithEventRead(t *testing.T, read func(net.Conn, []byte) (int, error)) *fbevent.Manager {
	t.Helper()
	cfg, err := fbx.ParseConfig(requireIntegrationConnString(t))
	require.NoError(t, err)

	dial := cfg.DialFunc
	var eventChannel bool
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil && eventChannel {
			return readConn{Conn: conn, read: read}, nil
		}
		return conn, err
	}

	manager, err := fbevent.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close(context.Background())) })
	eventChannel = true
	return manager
}

type readConn struct {
	net.Conn
	read func(net.Conn, []byte) (int, error)
}

func (c readConn) Read(p []byte) (int, error) { return c.read(c.Conn, p) }

func TestManagerWaitForEventTimeoutPreservesTransaction(t *testing.T) {
	const timeout = 50 * time.Millisecond
	cfg, err := fbx.ParseConfig(requireIntegrationConnString(t))
	require.NoError(t, err)
	dial := cfg.DialFunc
	var delayNextRead atomic.Bool
	var mainConnected bool
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil || mainConnected {
			return conn, err
		}
		return readConn{conn, func(c net.Conn, p []byte) (int, error) {
			if delayNextRead.Swap(false) {
				time.Sleep(6 * timeout)
			}
			return c.Read(p)
		}}, nil
	}
	ctx := t.Context()
	conn, err := fbx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	mainConnected = true
	defer func() { require.NoError(t, conn.Close(context.Background())) }()
	manager, err := fbevent.ConnectFor(ctx, conn)
	require.NoError(t, err)
	defer func() { require.NoError(t, manager.Close(context.Background())) }()

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(context.Background())) }()

	var value int
	// The first wait opens the auxiliary channel. The next one goes straight to QueueEvent.
	for _, name := range []string{"AUX_TIMEOUT", "ACK_TIMEOUT"} {
		delayNextRead.Store(true)
		count, err := manager.WaitForEvent(ctx, nextEventName(name), timeout)
		if skipIfAuxEventPortUnavailable(t, err) {
			return
		}
		require.NoError(t, err, name)
		require.Equal(t, -1, count)
		require.False(t, delayNextRead.Load())
		require.NoError(t, tx.QueryRow(ctx, "select 1 from rdb$database").Scan(&value))
		require.Equal(t, 1, value)
	}

	rows, err := tx.Query(ctx, "select 2 from rdb$database")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, conn.FbConn().IsBusy())
	start := time.Now()
	count, err := manager.WaitForEvent(ctx, nextEventName("BUSY_TIMEOUT"), timeout)
	require.NoError(t, err)
	require.Equal(t, -1, count)
	require.Less(t, time.Since(start), time.Second)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&value))
	require.Equal(t, 2, value)
}

func TestManagerMultipleListeners(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	notifier, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, notifier.Close(context.Background()))
	}()

	eventName := nextEventName("MULTI")
	listenerAEvents := make(chan fbevent.DatabaseEvent, 2)
	listenerBEvents := make(chan fbevent.DatabaseEvent, 2)

	listenerA := fbevent.EventListenerFunc(func(e fbevent.DatabaseEvent) {
		listenerAEvents <- e
	})
	listenerB := fbevent.EventListenerFunc(func(e fbevent.DatabaseEvent) {
		listenerBEvents <- e
	})

	_, err = manager.AddEventListener(eventName, listenerA)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	_, err = manager.AddEventListener(eventName, listenerB)
	require.NoError(t, err)

	require.NoError(t, postEvents(ctx, notifier, eventName))

	receivedA := waitEvent(t, listenerAEvents, 5*time.Second)
	receivedB := waitEvent(t, listenerBEvents, 5*time.Second)
	require.Equal(t, eventName, receivedA.EventName)
	require.Equal(t, 1, receivedA.EventCount)
	require.Equal(t, eventName, receivedB.EventName)
	require.Equal(t, 1, receivedB.EventCount)
}

func TestManagerConnectForDisconnectsWhenConnectionClosed(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)

	manager, err := fbevent.ConnectFor(ctx, conn)
	require.NoError(t, err)
	require.True(t, manager.IsConnected())

	require.NoError(t, conn.Close(ctx))
	require.Eventually(t, func() bool { return !manager.IsConnected() }, 2*time.Second, 50*time.Millisecond)
	require.NoError(t, manager.Close(context.Background()))
}

func TestManagerLifecycleDefaultConnectDisconnectReconnect(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)

	require.True(t, manager.IsConnected())

	err = manager.Connect(ctx)
	require.ErrorContains(t, err, "connect called while already connected")

	require.NoError(t, manager.Disconnect(ctx))
	require.False(t, manager.IsConnected())

	err = manager.Disconnect(ctx)
	require.ErrorContains(t, err, "disconnect called while not connected")

	require.NoError(t, manager.Close(ctx))

	require.NoError(t, manager.Connect(ctx))
	require.True(t, manager.IsConnected())
	require.NoError(t, manager.Close(ctx))
}

func TestManagerConnectForCloseKeepsUnderlyingConnectionAlive(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, conn.Close(context.Background()))
	}()

	manager, err := fbevent.ConnectFor(ctx, conn)
	require.NoError(t, err)
	require.True(t, manager.IsConnected())

	require.NoError(t, manager.Close(ctx))
	require.False(t, manager.IsConnected())
	require.False(t, conn.IsClosed())
	require.NoError(t, conn.Ping(ctx))
}

func TestManagerWaitForEventContextDeadlineExceeded(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer waitCancel()

	count, err := manager.WaitForEvent(waitCtx, nextEventName("CTX_TIMEOUT"), 0)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.Equal(t, -1, count)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestManagerDuplicateSameListenerDeliveredPerRegistration(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	notifier, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, notifier.Close(context.Background()))
	}()

	eventName := nextEventName("DEDUP")
	var delivered atomic.Int64
	listener := fbevent.EventListenerFunc(func(e fbevent.DatabaseEvent) {
		delivered.Add(int64(normalizeIntegrationEventCount(e.EventCount)))
	})
	asyncErrs := make(chan error, 1)

	_, err = manager.AddEventListener(eventName, listener)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	_, err = manager.AddEventListener(eventName, listener)
	require.NoError(t, err)

	primeTimeout := 8 * time.Second
	require.NoError(t, primeEventCounterIntegration(ctx, notifier, eventName, &delivered, primeTimeout, asyncErrs, manager))
	base := delivered.Load()

	const posted = int64(5)
	const registrationCount = int64(2)
	require.NoError(t, postEventCountIntegration(ctx, notifier, eventName, int(posted)))
	require.NoError(t, waitForCounterAtLeastIntegration(ctx, &delivered, base+posted*registrationCount, 10*time.Second, asyncErrs, manager, "duplicate registration"))

	select {
	case <-time.After(300 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	require.Equal(t, posted*registrationCount, delivered.Load()-base)
}

func TestManagerDifferentClosureListenersSelectiveRemove(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	notifier, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, notifier.Close(context.Background()))
	}()

	eventName := nextEventName("CLOSURE")
	var deliveredA atomic.Int64
	var deliveredB atomic.Int64
	asyncErrs := make(chan error, 1)

	makeListener := func(counter *atomic.Int64) fbevent.EventListenerFunc {
		return fbevent.EventListenerFunc(func(e fbevent.DatabaseEvent) {
			counter.Add(int64(normalizeIntegrationEventCount(e.EventCount)))
		})
	}
	listenerA := makeListener(&deliveredA)
	listenerB := makeListener(&deliveredB)

	listenerACloser, err := manager.AddEventListener(eventName, listenerA)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	_, err = manager.AddEventListener(eventName, listenerB)
	require.NoError(t, err)

	primeTimeout := 8 * time.Second
	require.NoError(t, primeEventCounterIntegration(ctx, notifier, eventName, &deliveredA, primeTimeout, asyncErrs, manager))
	require.NoError(t, primeEventCounterIntegration(ctx, notifier, eventName, &deliveredB, primeTimeout, asyncErrs, manager))

	baseA := deliveredA.Load()
	baseB := deliveredB.Load()

	const phase1Posted = int64(3)
	require.NoError(t, postEventCountIntegration(ctx, notifier, eventName, int(phase1Posted)))
	require.NoError(t, waitForCounterAtLeastIntegration(ctx, &deliveredA, baseA+phase1Posted, 10*time.Second, asyncErrs, manager, "closure phase1 A"))
	require.NoError(t, waitForCounterAtLeastIntegration(ctx, &deliveredB, baseB+phase1Posted, 10*time.Second, asyncErrs, manager, "closure phase1 B"))

	select {
	case <-time.After(300 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	require.Equal(t, phase1Posted, deliveredA.Load()-baseA)
	require.Equal(t, phase1Posted, deliveredB.Load()-baseB)

	require.NoError(t, listenerACloser.Close())

	const phase2Posted = int64(3)
	require.NoError(t, postEventCountIntegration(ctx, notifier, eventName, int(phase2Posted)))
	require.NoError(t, waitForCounterAtLeastIntegration(ctx, &deliveredB, baseB+phase1Posted+phase2Posted, 10*time.Second, asyncErrs, manager, "closure phase2 B"))

	select {
	case <-time.After(300 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	require.Equal(t, phase1Posted, deliveredA.Load()-baseA)
	require.Equal(t, phase1Posted+phase2Posted, deliveredB.Load()-baseB)
}

func TestManagerWorkflowScenarioFromCmdEvents(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	producer, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, producer.Close(context.Background()))
	}()

	billingPoster, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, billingPoster.Close(context.Background()))
	}()

	shippingPoster, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, shippingPoster.Close(context.Background()))
	}()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	prefix := nextEventName("REAL_WORKFLOW")
	orderCreated := prefix + "_ORDER_CREATED"
	paymentConfirmed := prefix + "_PAYMENT_CONFIRMED"
	orderShipped := prefix + "_ORDER_SHIPPED"

	var createdCount atomic.Int64
	var paidCount atomic.Int64
	var shippedCount atomic.Int64
	var auditCount atomic.Int64

	asyncErrs := make(chan error, 1)
	reportAsyncErr := func(err error) {
		if err == nil {
			return
		}
		select {
		case asyncErrs <- err:
		default:
		}
	}

	createdListener := fbevent.EventListenerFunc(func(dbEvent fbevent.DatabaseEvent) {
		eventDelta := normalizeIntegrationEventCount(dbEvent.EventCount)
		createdCount.Add(int64(eventDelta))

		postCtx, postCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer postCancel()
		reportAsyncErr(postEventCountIntegration(postCtx, billingPoster, paymentConfirmed, eventDelta))
	})

	paymentListener := fbevent.EventListenerFunc(func(dbEvent fbevent.DatabaseEvent) {
		eventDelta := normalizeIntegrationEventCount(dbEvent.EventCount)
		paidCount.Add(int64(eventDelta))

		postCtx, postCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer postCancel()
		reportAsyncErr(postEventCountIntegration(postCtx, shippingPoster, orderShipped, eventDelta))
	})

	auditListener := fbevent.EventListenerFunc(func(dbEvent fbevent.DatabaseEvent) {
		eventDelta := normalizeIntegrationEventCount(dbEvent.EventCount)
		auditCount.Add(int64(eventDelta))
	})

	shippedListener := fbevent.EventListenerFunc(func(dbEvent fbevent.DatabaseEvent) {
		eventDelta := normalizeIntegrationEventCount(dbEvent.EventCount)
		shippedCount.Add(int64(eventDelta))
	})

	_, err = manager.AddEventListener(orderCreated, createdListener)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)

	_, err = manager.AddEventListener(paymentConfirmed, paymentListener)
	require.NoError(t, err)
	auditCloser, err := manager.AddEventListener(paymentConfirmed, auditListener)
	require.NoError(t, err)
	_, err = manager.AddEventListener(orderShipped, shippedListener)
	require.NoError(t, err)

	primeTimeout := 8 * time.Second
	require.NoError(t, primeEventCounterIntegration(ctx, producer, orderCreated, &createdCount, primeTimeout, asyncErrs, manager))
	require.NoError(t, primeEventCounterIntegration(ctx, producer, paymentConfirmed, &paidCount, primeTimeout, asyncErrs, manager))
	require.NoError(t, primeEventCounterIntegration(ctx, producer, orderShipped, &shippedCount, primeTimeout, asyncErrs, manager))

	baseCreated := createdCount.Load()
	basePaid := paidCount.Load()
	baseShipped := shippedCount.Load()
	baseAudit := auditCount.Load()

	const ordersPhase1 = 4
	const ordersPhase2 = 2
	require.NoError(t, emitOrdersIntegration(ctx, producer, orderCreated, ordersPhase1, 2, 100*time.Millisecond))

	phase1Target := baseShipped + ordersPhase1
	require.NoError(t, waitForCounterAtLeastIntegration(ctx, &shippedCount, phase1Target, 12*time.Second, asyncErrs, manager, "phase1 shipped"))

	auditBeforeRemove := auditCount.Load()
	require.NoError(t, auditCloser.Close())

	require.NoError(t, emitOrdersIntegration(ctx, producer, orderCreated, ordersPhase2, 2, 100*time.Millisecond))

	phase2Target := phase1Target + ordersPhase2
	require.NoError(t, waitForCounterAtLeastIntegration(ctx, &shippedCount, phase2Target, 12*time.Second, asyncErrs, manager, "phase2 shipped"))

	select {
	case <-time.After(250 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if err := readAsyncErrIntegration(asyncErrs); err != nil {
		t.Fatalf("async listener error: %v", err)
	}
	if err := manager.LastError(); err != nil {
		t.Fatalf("manager async error: %v", err)
	}

	totalExpected := int64(ordersPhase1 + ordersPhase2)
	totalCreated := createdCount.Load() - baseCreated
	totalPaid := paidCount.Load() - basePaid
	totalShipped := shippedCount.Load() - baseShipped
	totalAudit := auditCount.Load() - baseAudit

	require.GreaterOrEqual(t, totalCreated, totalExpected)
	require.GreaterOrEqual(t, totalPaid, totalExpected)
	require.GreaterOrEqual(t, totalShipped, totalExpected)
	require.Equal(t, auditBeforeRemove, auditCount.Load())
	require.GreaterOrEqual(t, totalAudit, int64(0))
}

func TestManagerWaitForEventOneShotFromCmdEvents(t *testing.T) {
	connString := requireIntegrationConnString(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	manager, err := fbevent.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, manager.Close(context.Background()))
	}()

	poster, err := fbx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, poster.Close(context.Background()))
	}()

	eventName := nextEventName("WAIT_ONE_SHOT")
	postDone := make(chan error, 1)

	go func() {
		time.Sleep(200 * time.Millisecond)
		if err := postEventCountIntegration(ctx, poster, eventName, 1); err != nil {
			postDone <- err
			return
		}
		time.Sleep(200 * time.Millisecond)
		postDone <- postEventCountIntegration(ctx, poster, eventName, 1)
	}()

	count, err := manager.WaitForEvent(ctx, eventName, 8*time.Second)
	if skipIfAuxEventPortUnavailable(t, err) {
		return
	}
	require.NoError(t, err)
	require.NoError(t, <-postDone)
	require.Greater(t, count, 0)
}

func requireIntegrationConnString(t testing.TB) string {
	t.Helper()
	connString := os.Getenv("FBX_TEST_DATABASE")
	if connString == "" {
		t.Skipf("Skipping due to missing environment variable %v", "FBX_TEST_DATABASE")
	}
	return connString
}

func nextEventName(prefix string) string {
	id := eventNameCounter.Add(1)
	return fmt.Sprintf("FBX_EVT_%s_%d", prefix, id)
}

func postEvents(ctx context.Context, conn *fbx.Conn, eventNames ...string) error {
	var sb strings.Builder
	sb.WriteString("execute block as begin ")
	for _, eventName := range eventNames {
		escaped := strings.ReplaceAll(eventName, "'", "''")
		sb.WriteString("post_event '")
		sb.WriteString(escaped)
		sb.WriteString("'; ")
	}
	sb.WriteString("end")

	_, err := conn.Exec(ctx, sb.String())
	return err
}

func waitEvent(t testing.TB, events <-chan fbevent.DatabaseEvent, timeout time.Duration) fbevent.DatabaseEvent {
	t.Helper()
	select {
	case received := <-events:
		return received
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for event (%s)", timeout)
		return fbevent.DatabaseEvent{}
	}
}

func normalizeIntegrationEventCount(eventCount int) int {
	if eventCount <= 0 {
		return 1
	}
	return eventCount
}

func emitOrdersIntegration(
	ctx context.Context,
	conn *fbx.Conn,
	eventName string,
	total int64,
	batchSize int64,
	delay time.Duration,
) error {
	remaining := total
	for remaining > 0 {
		n := batchSize
		if remaining < n {
			n = remaining
		}

		if err := postEventCountIntegration(ctx, conn, eventName, int(n)); err != nil {
			return err
		}
		remaining -= n

		if remaining > 0 && delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

func postEventCountIntegration(ctx context.Context, conn *fbx.Conn, eventName string, count int) error {
	if count <= 0 {
		return nil
	}

	escaped := strings.ReplaceAll(eventName, "'", "''")
	const maxPerStatement = 64
	remaining := count

	for remaining > 0 {
		n := maxPerStatement
		if remaining < n {
			n = remaining
		}

		var sb strings.Builder
		sb.WriteString("execute block as begin ")
		for i := 0; i < n; i++ {
			sb.WriteString("post_event '")
			sb.WriteString(escaped)
			sb.WriteString("'; ")
		}
		sb.WriteString("end")

		if _, err := conn.Exec(ctx, sb.String()); err != nil {
			return err
		}
		remaining -= n
	}

	return nil
}

func readAsyncErrIntegration(ch <-chan error) error {
	select {
	case err := <-ch:
		return err
	default:
		return nil
	}
}

func primeEventCounterIntegration(
	ctx context.Context,
	conn *fbx.Conn,
	eventName string,
	counter *atomic.Int64,
	timeout time.Duration,
	asyncErrs <-chan error,
	manager *fbevent.Manager,
) error {
	start := counter.Load()
	deadline := time.Now().Add(timeout)

	for counter.Load() <= start {
		if err := readAsyncErrIntegration(asyncErrs); err != nil {
			return err
		}
		if err := manager.LastError(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("failed to prime event counter for %q (stayed at %d)", eventName, start)
		}

		if err := postEventCountIntegration(ctx, conn, eventName, 1); err != nil {
			return err
		}

		waitUntil := time.Now().Add(350 * time.Millisecond)
		for counter.Load() <= start && time.Now().Before(waitUntil) {
			if err := readAsyncErrIntegration(asyncErrs); err != nil {
				return err
			}
			if err := manager.LastError(); err != nil {
				return err
			}

			select {
			case <-time.After(25 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

func waitForCounterAtLeastIntegration(
	ctx context.Context,
	counter *atomic.Int64,
	target int64,
	timeout time.Duration,
	asyncErrs <-chan error,
	manager *fbevent.Manager,
	label string,
) error {
	if counter.Load() >= target {
		return nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if err := readAsyncErrIntegration(asyncErrs); err != nil {
			return err
		}
		if err := manager.LastError(); err != nil {
			return fmt.Errorf("manager async error while waiting for %s: %w", label, err)
		}
		if counter.Load() >= target {
			return nil
		}

		select {
		case <-ticker.C:
		case <-timer.C:
			return fmt.Errorf("wait timeout for %s (current=%d target=%d)", label, counter.Load(), target)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func skipIfAuxEventPortUnavailable(t testing.TB, err error) bool {
	t.Helper()
	if err == nil {
		return false
	}

	var fbErr *fbconn.FbError
	if !errors.As(err, &fbErr) {
		return false
	}

	for _, gdsCode := range fbErr.GdsCodes {
		switch gdsCode {
		case fbproto.Isc_net_event_connect_err, fbproto.Isc_net_event_listen_err, fbproto.Isc_net_event_connect_timeout:
			t.Skipf("skipping due to unavailable auxiliary event port (gds code %d): %v", gdsCode, err)
			return true
		}
	}
	return false
}
