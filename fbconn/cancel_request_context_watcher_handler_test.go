package fbconn

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbconn/internal/bgreader"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

type noopConn struct {
	closed atomic.Bool
}

func (c *noopConn) Read(_ []byte) (int, error)         { return 0, io.EOF }
func (c *noopConn) Write(b []byte) (int, error)        { return len(b), nil }
func (c *noopConn) Close() error                       { c.closed.Store(true); return nil }
func (c *noopConn) LocalAddr() net.Addr                { return noopAddr("local") }
func (c *noopConn) RemoteAddr() net.Addr               { return noopAddr("remote") }
func (c *noopConn) SetDeadline(_ time.Time) error      { return nil }
func (c *noopConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *noopConn) SetWriteDeadline(_ time.Time) error { return nil }

type noopAddr string

func (a noopAddr) Network() string { return string(a) }
func (a noopAddr) String() string  { return string(a) }

func newWatcherHandlerForWindowTests() (*CancelRequestContextWatcherHandler, *FbConn) {
	done := make(chan struct{})
	close(done)

	fbConn := &FbConn{
		conn:        &noopConn{},
		status:      connStatusIdle,
		cleanupDone: make(chan struct{}),
	}

	h := &CancelRequestContextWatcherHandler{
		Conn:                           fbConn,
		CancelResetTimeout:             10 * time.Millisecond,
		cancelFinishedChan:             done,
		handleUnwatchAfterCancelCalled: func() {},
	}

	return h, fbConn
}

func waitCleanupDone(t *testing.T, fbConn *FbConn) {
	t.Helper()
	select {
	case <-fbConn.CleanupDone():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for connection cleanup")
	}
}

func TestCancelRequestContextWatcherHandlerUnwatchDisableTimeoutClosesConn(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	h.requestCancelEnabled.Store(true)

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(ctx context.Context, _ int) error {
		calls.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}

	h.HandleUnwatch()

	require.True(t, fbConn.IsClosed())
	waitCleanupDone(t, fbConn)
	require.EqualValues(t, 1, calls.Load())
	require.Error(t, fbConn.lock())
}

func TestCancelRequestContextWatcherHandlerUnwatchDisableErrorClosesConnAndPreventsReuse(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	disableErr := errors.New("disable failed")
	h.requestCancelEnabled.Store(true)

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(_ context.Context, kind int) error {
		calls.Add(1)
		switch kind {
		case fbproto.Fb_cancel_disable:
			return disableErr
		default:
			return nil
		}
	}

	h.HandleUnwatch()

	require.True(t, fbConn.IsClosed())
	waitCleanupDone(t, fbConn)
	require.EqualValues(t, 1, calls.Load())
	require.Error(t, fbConn.lock())
}

func TestCancelRequestContextWatcherHandlerWatchEnableErrorClosesConnAndPreventsReuse(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	enableErr := errors.New("enable failed")

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(_ context.Context, kind int) error {
		calls.Add(1)
		switch kind {
		case fbproto.Fb_cancel_enable:
			return enableErr
		default:
			return nil
		}
	}

	h.HandleWatch(context.Background())

	require.True(t, fbConn.IsClosed())
	waitCleanupDone(t, fbConn)
	require.EqualValues(t, 1, calls.Load())
	require.Error(t, fbConn.lock())
}

func TestCancelRequestSkipsExpiredSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, conn := newWatcherHandlerForWindowTests()
		h.DeadlineDelay = time.Second
		h.CancelRequestDelay = 2 * time.Second
		h.sendCancelOperationFunc = func(context.Context, int) error {
			t.Error("attempted op_cancel after its deadline")
			return context.DeadlineExceeded
		}

		h.HandleCancel(t.Context())
		<-h.cancelFinishedChan
		h.HandleUnwatchAfterCancel()
		require.False(t, conn.IsClosed())
	})
}

func TestCancelRequestPartialWrite(t *testing.T) {
	for _, op := range []string{"Ping", "Ping without reply", "Commit", "DropDatabase"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, tx, server := retryTestTransaction(t)
				h := &CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: time.Second}
				conn.contextHandler = h
				conn.contextWatcher = ctxwatch.NewContextWatcher(h)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var run func(context.Context) error
				want := []int{fbproto.Op_cancel, fbproto.Fb_cancel_enable}
				switch op {
				case "Ping", "Ping without reply":
					run = conn.Ping
					want = append(want, fbproto.Op_ping)
				case "Commit":
					run = tx.Commit
					want = append(want, fbproto.Op_commit, tx.Handle)
				case "DropDatabase":
					run = conn.DropDatabase
					want = append(want, fbproto.Op_drop_database, 0)
				}
				done := make(chan error, 1)
				go func() { done <- run(ctx) }()
				r := fbproto.NewXDRReader(server)
				for _, code := range want {
					got, err := r.ReadInt32()
					require.NoError(t, err)
					require.Equal(t, code, got)
				}
				cancel()
				// Accept only the opcode. The cancel kind is still blocked in Flush.
				got, err := r.ReadInt32()
				require.NoError(t, err)
				require.Equal(t, fbproto.Op_cancel, got)
				if op == "Ping without reply" {
					// The write fails before the request's read deadline.
					require.NoError(t, conn.conn.SetWriteDeadline(time.Now()))
				} else {
					require.NoError(t, writeProbeResponse(fbproto.NewXDRWriter(server), 0))
					if op == "DropDatabase" {
						// Race transport cleanup with the failed cancel write.
						require.NoError(t, server.Close())
					}
				}

				err = <-done
				switch op {
				case "Ping":
					require.ErrorIs(t, err, ErrConnClosed)
					require.False(t, SafeToRetry(err))
				case "Ping without reply":
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, Timeout(err))
				default:
					require.NoError(t, err, "preserve the confirmed result")
				}
				require.True(t, conn.IsClosed())
				require.False(t, h.pendingCancelReset.Load())
				require.ErrorIs(t, conn.Ping(context.Background()), ErrConnClosed)
			})
		})
	}
}

func TestCancelRequestContextWatcherHandlerDoesNotCancelBufferedExecute(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	h.requestCancelEnabled.Store(true)
	fbConn.deferredExecutePending.Store(true)

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(_ context.Context, _ int) error {
		calls.Add(1)
		return nil
	}

	h.HandleCancel(context.Background())
	h.HandleUnwatchAfterCancel()

	require.Zero(t, calls.Load())
	require.False(t, fbConn.deferredExecutePending.Load())
	require.False(t, fbConn.IsClosed())
	require.True(t, h.pendingCancelReset.Load())
}

func TestCancelRequestContextWatcherHandlerDoesNotDisableBeforeBufferedExecuteResponse(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	h.requestCancelEnabled.Store(true)
	fbConn.deferredExecutePending.Store(true)

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(_ context.Context, _ int) error {
		calls.Add(1)
		return nil
	}

	h.HandleUnwatch()

	require.Zero(t, calls.Load())
	require.True(t, h.pendingCancelReset.Load())
	require.False(t, fbConn.IsClosed())
}

func TestCancelRequestContextWatcherHandlerHandleCancelZeroDelayStillSendsCancelWithFastUnwatch(t *testing.T) {
	const iterations = 100

	for i := 0; i < iterations; i++ {
		h, _ := newWatcherHandlerForWindowTests()
		h.CancelRequestDelay = 0
		h.DeadlineDelay = 50 * time.Millisecond

		var calls atomic.Int32
		h.sendCancelOperationFunc = func(_ context.Context, kind int) error {
			require.Equal(t, fbproto.Fb_cancel_raise, kind)
			calls.Add(1)
			return nil
		}

		h.HandleCancel(context.Background())
		h.HandleUnwatchAfterCancel()

		require.EqualValuesf(t, 1, calls.Load(), "iteration=%d", i)
	}
}

func TestCancelRequestContextWatcherHandlerHandleCancelRespectsGraceWindow(t *testing.T) {
	h, _ := newWatcherHandlerForWindowTests()
	h.CancelRequestDelay = 20 * time.Millisecond
	h.DeadlineDelay = 200 * time.Millisecond

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(_ context.Context, kind int) error {
		require.Equal(t, fbproto.Fb_cancel_raise, kind)
		calls.Add(1)
		return nil
	}

	h.HandleCancel(context.Background())
	h.HandleUnwatchAfterCancel()

	require.EqualValues(t, 0, calls.Load())
}

func TestCancelRequestContextWatcherHandlerDelayedCancelNotCanceledByUnwatchAfterSendStarts(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	h.CancelRequestDelay = 5 * time.Millisecond
	h.DeadlineDelay = 5 * time.Second

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	h.sendCancelOperationFunc = func(ctx context.Context, kind int) error {
		require.Equal(t, fbproto.Fb_cancel_raise, kind)
		calls.Add(1)
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}

	h.HandleCancel(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for cancel request to start")
	}

	unwatchDone := make(chan struct{})
	go func() {
		h.HandleUnwatchAfterCancel()
		close(unwatchDone)
	}()

	select {
	case <-unwatchDone:
		t.Fatal("unwatch canceled an already-started cancel request")
	case <-time.After(20 * time.Millisecond):
	}

	close(release)
	select {
	case <-unwatchDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for unwatch after cancel")
	}

	require.EqualValues(t, 1, calls.Load())
	require.False(t, fbConn.IsClosed())
}

func TestCancelRequestContextWatcherHandlerHandleCancelZeroDelayUsesFallbackDeadline(t *testing.T) {
	h, _ := newWatcherHandlerForWindowTests()
	h.CancelRequestDelay = 0
	h.DeadlineDelay = 0

	h.sendCancelOperationFunc = func(ctx context.Context, kind int) error {
		require.Equal(t, fbproto.Fb_cancel_raise, kind)

		deadline, ok := ctx.Deadline()
		require.True(t, ok)

		remaining := time.Until(deadline)
		require.Greater(t, remaining, 10*time.Millisecond)
		require.Less(t, remaining, 500*time.Millisecond)
		return nil
	}

	h.HandleCancel(context.Background())
	h.HandleUnwatchAfterCancel()
}

func TestCancelRequestContextWatcherHandlerHandleCancelZeroDelayWaitsForWriteCompletionAndStillSends(t *testing.T) {
	h, _ := newWatcherHandlerForWindowTests()
	h.CancelRequestDelay = 0
	h.DeadlineDelay = 200 * time.Millisecond
	h.Conn.writeInProgress.Store(true)

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(ctx context.Context, kind int) error {
		require.Equal(t, fbproto.Fb_cancel_raise, kind)
		calls.Add(1)
		return nil
	}

	go func() {
		time.Sleep(20 * time.Millisecond)
		h.Conn.writeInProgress.Store(false)
	}()

	start := time.Now()
	h.HandleCancel(context.Background())
	h.HandleUnwatchAfterCancel()

	require.EqualValues(t, 1, calls.Load())
	require.GreaterOrEqual(t, time.Since(start), 10*time.Millisecond)
	require.Less(t, time.Since(start), 180*time.Millisecond)
}

func TestCancelRequestContextWatcherHandlerHandleUnwatchAfterCancelDefersCancelStateResetWhenConnOpen(t *testing.T) {
	h, _ := newWatcherHandlerForWindowTests()
	h.requestCancelEnabled.Store(true)

	h.HandleUnwatchAfterCancel()

	require.True(t, h.pendingCancelReset.Load())
}

func TestCancelRequestContextWatcherHandlerHandleUnwatchAfterCancelSkipsResetWhenConnClosed(t *testing.T) {
	h, fbConn := newWatcherHandlerForWindowTests()
	h.requestCancelEnabled.Store(true)
	fbConn.asyncClose()
	waitCleanupDone(t, fbConn)

	var calls atomic.Int32
	h.sendCancelOperationFunc = func(_ context.Context, _ int) error {
		calls.Add(1)
		return nil
	}

	h.HandleUnwatchAfterCancel()

	require.EqualValues(t, 0, calls.Load())
	require.False(t, h.pendingCancelReset.Load())
}

func TestExecTxDefersPendingCancelResetUntilLiveRequest(t *testing.T) {
	transport := &prepareCleanupTestConn{}
	conn := newDetachTestConn(transport)
	var replies bytes.Buffer
	conn.client = fbproto.NewClient(&replies, conn.writer, nil)
	t.Cleanup(func() {
		conn.asyncClose()
		waitCleanupDone(t, conn)
	})
	h := &CancelRequestContextWatcherHandler{Conn: conn}
	h.pendingCancelReset.Store(true)
	conn.contextHandler = h
	tx := &FBTransaction{Connection: conn, Handle: 1}
	st := &Statement{conn: conn, Description: &StatementDescription{
		StatementHandle: 2,
		StatementInfo:   &StatementInfo{StatementType: StatementUpdate},
	}}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, ctx := range []context.Context{canceled, expired} {
		_, err := st.ExecTx(ctx, tx, nil).Close()
		require.ErrorIs(t, err, ctx.Err())
		require.Equal(t, ctx.Err() == context.DeadlineExceeded, Timeout(err))
		require.True(t, SafeToRetry(err))
		require.Zero(t, transport.written.Len(), "neither reset nor Execute should be sent")
		require.True(t, h.pendingCancelReset.Load())
	}

	w := fbproto.NewXDRWriter(&replies)
	require.NoError(t, writeProbeResponse(w, 0))
	require.NoError(t, writeProbeResponseData(w, 0, []byte{fbproto.Isc_info_end}))
	rr := st.ExecTx(context.Background(), tx, nil)
	var want bytes.Buffer
	out := fbproto.NewXDRWriter(&want)
	for _, msg := range []fbproto.ClientMessage{
		&fbproto.OpCancel{Kind: fbproto.Fb_cancel_disable},
		&fbproto.OpCancel{Kind: fbproto.Fb_cancel_enable},
		&fbproto.OpExecute{Kind: fbproto.Op_execute, StatementHandle: 2, TransactionHandle: 1},
	} {
		require.NoError(t, msg.Write(out))
	}
	require.Equal(t, want.Bytes(), transport.written.Bytes())
	require.False(t, h.pendingCancelReset.Load())
	_, err := rr.Close()
	require.NoError(t, err)
}

type rejectingRequestStartHandler struct {
	*CancelRequestContextWatcherHandler
	err error
}

func (h *rejectingRequestStartHandler) HandleBeforeRequest() error { return h.err }

func TestPingWithCanceledContextPreservesRequestStartHandlerError(t *testing.T) {
	h, conn := newWatcherHandlerForWindowTests()
	h.pendingCancelReset.Store(true)
	rejected := errors.New("request rejected")
	conn.contextHandler = &rejectingRequestStartHandler{h, rejected}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, conn.Ping(ctx), rejected)
	require.True(t, conn.IsClosed())
	waitCleanupDone(t, conn)
}

type blockFirstWriteConn struct {
	noopConn
	writeStarted chan struct{}
	releaseWrite chan struct{}
	blockOnce    sync.Once
}

func (c *blockFirstWriteConn) Write(b []byte) (int, error) {
	c.blockOnce.Do(func() {
		close(c.writeStarted)
		<-c.releaseWrite
	})
	return len(b), nil
}

func newCancelOperationTestFbConn(conn net.Conn) *FbConn {
	fbConn := &FbConn{
		conn:        conn,
		writer:      bufio.NewWriter(conn),
		status:      connStatusIdle,
		cleanupDone: make(chan struct{}),
	}
	fbConn.bgReader = bgreader.New(conn)
	fbConn.bgReaderStarted = make(chan struct{})
	fbConn.slowWriteTimer = time.AfterFunc(time.Duration(math.MaxInt64), func() {
		fbConn.bgReader.Start()
		fbConn.bgReaderStarted <- struct{}{}
	})
	fbConn.slowWriteTimer.Stop()
	fbConn.client = fbproto.NewClient(fbConn.bgReader, fbConn.writer, nil)
	return fbConn
}

func TestSendCancelOperationWriteErrorDoesNotCloseConn(t *testing.T) {
	writeErr := errors.New("write failed")
	fbConn := newCancelOperationTestFbConn(&prepareCleanupTestConn{writeErr: writeErr})

	err := fbConn.sendCancelOperation(context.Background(), fbproto.Fb_cancel_raise)

	require.ErrorIs(t, err, writeErr)
	require.False(t, fbConn.IsClosed())
}

func TestSendCancelOperationConcurrentFlushDoesNotPanic(t *testing.T) {
	conn := &blockFirstWriteConn{
		writeStarted: make(chan struct{}),
		releaseWrite: make(chan struct{}),
	}

	fbConn := newCancelOperationTestFbConn(conn)

	type callResult struct {
		err error
		pan any
	}
	runCancel := func() <-chan callResult {
		done := make(chan callResult, 1)
		go func() {
			res := callResult{}
			defer func() {
				if r := recover(); r != nil {
					res.pan = r
				}
				done <- res
			}()
			res.err = fbConn.sendCancelOperation(context.Background(), fbproto.Fb_cancel_raise)
		}()
		return done
	}

	first := runCancel()
	select {
	case <-conn.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first flush write to start")
	}

	second := runCancel()
	close(conn.releaseWrite)

	var r1, r2 callResult
	select {
	case r1 = <-first:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first cancel request")
	}
	select {
	case r2 = <-second:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second cancel request")
	}

	require.Nil(t, r1.pan)
	require.Nil(t, r2.pan)
	require.NoError(t, r1.err)
	require.NoError(t, r2.err)
}
