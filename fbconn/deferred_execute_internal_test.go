package fbconn

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

type deferredExecuteScriptConn struct {
	noopConn
	responses *bytes.Reader
	writes    int
}

func (c *deferredExecuteScriptConn) Read(p []byte) (int, error) {
	return c.responses.Read(p)
}

func (c *deferredExecuteScriptConn) Write(p []byte) (int, error) {
	c.writes++
	return len(p), nil
}

func TestDeferredExecuteFollowsPrepareResponse(t *testing.T) {
	for _, tc := range []struct {
		name          string
		prepareFlags  int
		statementType int
		wantDeferred  bool
	}{
		{"select_with_flag", fbproto.StmtDeferExecute, fbproto.Isc_info_sql_stmt_select, true},
		{"select_without_flag", 0, fbproto.Isc_info_sql_stmt_select, false},
		{"select_for_update", fbproto.StmtDeferExecute, fbproto.Isc_info_sql_stmt_select_for_upd, true},
		{"update_without_flag", 0, fbproto.Isc_info_sql_stmt_update, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var responses bytes.Buffer
			x := fbproto.NewXDRWriter(&responses)
			writeResponse := func(object int, data []byte) {
				require.NoError(t, x.WriteInt32(fbproto.Op_response))
				require.NoError(t, x.WriteInt32(object))
				require.NoError(t, x.WriteInt64(0))
				require.NoError(t, x.WriteBuffer(data))
				require.NoError(t, x.WriteInt32(fbproto.Isc_arg_end))
			}
			writeResponse(1, nil) // Allocate.
			writeResponse(tc.prepareFlags, nil)
			info := tagLengthValue(fbproto.Isc_info_sql_stmt_type, tc.statementType)
			writeResponse(0, append(info, fbproto.Isc_info_end))
			writeResponse(0, nil) // Execute.
			hasCursor := tc.statementType != fbproto.Isc_info_sql_stmt_update
			if hasCursor {
				require.NoError(t, x.WriteInt32(fbproto.Op_fetch_response))
				require.NoError(t, x.WriteInt32(100)) // End of an empty cursor.
				require.NoError(t, x.WriteInt32(0))
			}
			writeResponse(0, []byte{fbproto.Isc_info_end}) // Records on Close.

			wire := &deferredExecuteScriptConn{responses: bytes.NewReader(responses.Bytes())}
			conn := newCancelOperationTestFbConn(wire)
			encoding, err := fbproto.NewEncoding("UTF8")
			require.NoError(t, err)
			conn.Encoding = encoding
			conn.protocolVersion = fbproto.PROTOCOL_VERSION13
			conn.activeStatements = make(map[*Statement]struct{})
			conn.contextHandler = &DeadlineContextWatcherHandler{Conn: wire}
			conn.contextWatcher = ctxwatch.NewContextWatcher(conn.contextHandler)
			t.Cleanup(func() {
				conn.asyncClose()
				waitCleanupDone(t, conn)
			})
			ctx := context.Background()
			tx := &FBTransaction{Connection: conn, Handle: 1}
			st, err := conn.PrepareTx(ctx, tx, "test statement")
			require.NoError(t, err)

			wire.writes = 0
			rr := st.Exec(ctx, nil)
			wantWrites := 1
			if tc.wantDeferred {
				wantWrites = 0
			}
			require.Equal(t, wantWrites, wire.writes, "Prepare must determine whether Execute is buffered")
			require.False(t, rr.NextRow())
			if hasCursor {
				wantWrites++
			}
			require.Equal(t, wantWrites, wire.writes, "deferred Execute must share the first Fetch write")
			_, err = rr.Close()
			require.NoError(t, err)
			require.Zero(t, wire.responses.Len(), "all responses must be consumed")
			require.False(t, conn.IsClosed())
		})
	}
}

type deferredExecuteWriteConn struct {
	net.Conn
	writeStarted   chan struct{}
	once           sync.Once
	deadlineResets atomic.Int32
}

func (c *deferredExecuteWriteConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.writeStarted) })
	return c.Conn.Write(p)
}

func (c *deferredExecuteWriteConn) SetDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		c.deadlineResets.Add(1)
	}
	return c.Conn.SetDeadline(deadline)
}

type deferredExecuteCancelHandler struct {
	*CancelRequestContextWatcherHandler
	canceled chan struct{}
}

func (h *deferredExecuteCancelHandler) HandleCancel(ctx context.Context) {
	h.CancelRequestContextWatcherHandler.HandleCancel(ctx)
	close(h.canceled)
}

func useDeferredExecuteCancelRequestHandler(conn *FbConn) <-chan struct{} {
	handler := &deferredExecuteCancelHandler{
		CancelRequestContextWatcherHandler: &CancelRequestContextWatcherHandler{
			Conn:          conn,
			DeadlineDelay: 50 * time.Millisecond,
			// Keep cancel state operations out of the scripted query exchange.
			sendCancelOperationFunc: func(context.Context, int) error { return nil },
		},
		canceled: make(chan struct{}),
	}
	conn.contextHandler = handler
	conn.contextWatcher = ctxwatch.NewContextWatcher(handler)
	return handler.canceled
}

func newDeferredExecutePipe(t *testing.T) (*FbConn, *Statement, net.Conn, *deferredExecuteWriteConn) {
	t.Helper()
	client, server := net.Pipe()
	wire := &deferredExecuteWriteConn{Conn: client, writeStarted: make(chan struct{})}
	conn := newCancelOperationTestFbConn(wire)
	conn.config = &Config{Autocommit: true}
	conn.contextHandler = &DeadlineContextWatcherHandler{Conn: wire}
	conn.contextWatcher = ctxwatch.NewContextWatcher(conn.contextHandler)
	tx := &FBTransaction{Connection: conn, Handle: 1}
	conn.internalTransaction = tx
	conn.activeTransactions = map[*FBTransaction]struct{}{tx: {}}
	st := &Statement{
		conn:         conn,
		transaction:  tx,
		deferExecute: true,
		Description: &StatementDescription{
			StatementHandle: 1,
			StatementInfo: &StatementInfo{
				StatementType: fbproto.Isc_info_sql_stmt_select,
			},
		},
	}
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		conn.contextWatcher.Unwatch()
		conn.asyncClose()
		waitCleanupDone(t, conn)
	})
	return conn, st, server, wire
}

func TestDeferredExecuteCancelRequestInterruptsLargeWrite(t *testing.T) {
	conn, st, _, wire := newDeferredExecutePipe(t)
	useDeferredExecuteCancelRequestHandler(conn)
	const parameterSize = 8192
	st.Description.StatementInfo.ParametersDescriptors = []fbproto.FieldDescriptor{
		{Type: fbproto.SQL_TYPE_TEXT, Length: parameterSize},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *ResultReader, 1)
	go func() {
		done <- st.ExecTx(ctx, st.transaction, [][]byte{make([]byte, parameterSize)})
	}()
	select {
	case <-wire.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("Execute did not overflow the writer buffer")
	}
	cancel()
	select {
	case rr := <-done:
		_, err := rr.Close()
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, SafeToRetry(err))
		require.True(t, conn.IsClosed(), "a partially written Execute cannot be reused")
		waitCleanupDone(t, conn)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the blocked Execute write")
	}
}

func TestDeferredExecuteCancelRequestDrainsExecuteAfterCanceledFetch(t *testing.T) {
	conn, st, server, _ := newDeferredExecutePipe(t)
	canceled := useDeferredExecuteCancelRequestHandler(conn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rr := st.Exec(ctx, nil)
	cancel()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("context cancellation was not observed")
	}
	require.False(t, rr.NextRow())

	require.NoError(t, server.SetDeadline(time.Now().Add(2*time.Second)))
	closeDone := make(chan error, 1)
	go func() {
		_, err := rr.Close()
		closeDone <- err
	}()
	require.NoError(t, respondToDeferredRequest(server, fbproto.Op_execute, 24))
	var next [1]byte
	_, err := server.Read(next[:])
	require.ErrorIs(t, err, io.EOF, "no rollback is sent after the deferred Execute drains")
	err = <-closeDone
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, Timeout(err))
	require.False(t, SafeToRetry(err))
	require.True(t, conn.IsClosed())
}

func TestDeferredExecuteDefaultWatcherCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bytesRead int
		wantErr   error
	}{
		{name: "before_close", wantErr: context.Canceled},
		{name: "writing_execute", bytesRead: 4, wantErr: context.Canceled},
		{name: "reading_execute", bytesRead: 24, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, st, peer, wire := newDeferredExecutePipe(t)
				conn.explicitTransaction = true
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				rr := st.ExecTx(ctx, st.transaction, nil)
				require.True(t, rr.deferredExecute)

				if tc.bytesRead == 0 {
					cancel()
				}
				var closeErr error
				go func() { _, closeErr = rr.Close() }()
				defer func() {
					_ = peer.Close()
					synctest.Wait()
				}()
				if tc.bytesRead > 0 {
					packet := make([]byte, tc.bytesRead)
					_, err := io.ReadFull(peer, packet)
					require.NoError(t, err)
					require.EqualValues(t, fbproto.Op_execute, binary.BigEndian.Uint32(packet))
					synctest.Wait()
					if tc.wantErr == context.DeadlineExceeded {
						time.Sleep(time.Second)
					} else {
						cancel()
					}
				}

				synctest.Wait()
				require.ErrorIs(t, closeErr, tc.wantErr, "Close must return while the peer is still blocked")
				require.Equal(t, tc.wantErr == context.DeadlineExceeded, Timeout(closeErr))
				require.False(t, SafeToRetry(closeErr))
				require.True(t, conn.IsClosed(), "the explicit transaction has an unresolved Execute")
				if tc.bytesRead == 0 {
					select {
					case <-wire.writeStarted:
						t.Fatal("Close attempted a write after cancellation")
					default:
					}
				}
				trailing, err := io.ReadAll(peer)
				require.NoError(t, err)
				require.Empty(t, trailing)
			})
		})
	}
}

func TestDeferredExecuteErrorWhileDrainingFetch(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, st, peer, wire := newDeferredExecutePipe(t)
				conn.explicitTransaction = true
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				rr := st.ExecTx(ctx, st.transaction, nil)
				require.True(t, rr.deferredExecute)
				executeLen := conn.writer.Buffered()
				done := make(chan error, 1)
				go func() { done <- rr.Read().Err }()

				packet := make([]byte, conn.writer.Size())
				n, err := peer.Read(packet)
				require.NoError(t, err)
				require.GreaterOrEqual(t, n, executeLen+4)
				require.EqualValues(t, fbproto.Op_execute, binary.BigEndian.Uint32(packet))
				require.EqualValues(t, fbproto.Op_fetch, binary.BigEndian.Uint32(packet[executeLen:]))
				require.NoError(t, retryTestResponse(fbproto.NewXDRWriter(peer), fbproto.Isc_bad_skip_param))
				synctest.Wait()
				require.Empty(t, done, "Read must wait for the Fetch response")

				switch cause {
				case context.Canceled:
					cancel()
				case context.DeadlineExceeded:
					time.Sleep(time.Second)
				case os.ErrDeadlineExceeded:
					require.NoError(t, wire.SetReadDeadline(time.Now()))
				}
				synctest.Wait()
				require.Len(t, done, 1, "Read must return without the Fetch response")
				err = <-done
				var fbErr *FbError
				require.ErrorAs(t, err, &fbErr)
				require.Equal(t, "42000", fbErr.Code)
				require.Contains(t, fbErr.GdsCodes, fbproto.Isc_bad_skip_param)
				require.ErrorIs(t, err, cause)
				require.Equal(t, cause != context.Canceled, Timeout(err))
				require.False(t, SafeToRetry(err))
				require.True(t, conn.IsClosed())
			})
		})
	}
}

func TestDeferredExecuteCallerErrorDisallowsRetry(t *testing.T) {
	conn, st, server, _ := newDeferredExecutePipe(t)
	useDeferredExecuteCancelRequestHandler(conn)
	rr := st.Exec(context.Background(), nil)
	callerErr := &fbconnError{msg: "caller error", safeToRetry: true}
	rr.SetCallerErr(callerErr)

	serverDone := make(chan error, 1)
	go func() {
		err := respondToDeferredRequest(server, fbproto.Op_execute, 24)
		if err == nil {
			err = respondToDeferredRequest(server, fbproto.Op_rollback, 8)
		}
		serverDone <- err
	}()
	_, err := rr.Close()
	require.ErrorIs(t, err, callerErr)
	require.False(t, SafeToRetry(err), "a buffered Execute may already have reached the server")
	require.False(t, conn.ActiveTx(), "Close must roll back the implicit transaction")
	require.False(t, conn.IsClosed())
	require.False(t, conn.IsBusy())
	select {
	case err := <-serverDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("server did not receive the rollback")
	}
}

func respondToDeferredRequest(server net.Conn, want uint32, size int) error {
	packet := make([]byte, size)
	if _, err := io.ReadFull(server, packet); err != nil {
		return err
	}
	if op := binary.BigEndian.Uint32(packet); op != want {
		return fmt.Errorf("received operation %d, expected %d", op, want)
	}
	return writeProbeResponse(fbproto.NewXDRWriter(server), 0)
}

func TestDeferredExecuteInternalReadAfterCancel(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancelRequest bool
		readExecute   bool
	}{
		{name: "default"},
		{name: "cancel_request/blocked_flush", cancelRequest: true},
		{name: "cancel_request/blocked_response", cancelRequest: true, readExecute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, st, server, wire := newDeferredExecutePipe(t)
				if tc.cancelRequest {
					useDeferredExecuteCancelRequestHandler(conn)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// Prepare owns the connection lock and watcher during metadata reads.
				require.NoError(t, conn.lock())
				defer conn.unlock()
				conn.contextWatcher.Watch(ctx)
				defer conn.contextWatcher.Unwatch()
				rr := st.internalExecTx(ctx, st.transaction, &ResultReader{fbConn: conn, ctx: ctx}, nil)
				cancel()
				synctest.Wait()
				if tc.readExecute {
					go func() { _, _ = io.Copy(io.Discard, server) }()
				}

				start := time.Now()
				result := rr.readWithoutCommit()
				require.ErrorIs(t, result.Err, context.Canceled)
				require.False(t, SafeToRetry(result.Err))
				require.True(t, conn.IsClosed())
				if tc.cancelRequest {
					require.Equal(t, cleanupGracePeriod, time.Since(start))
				} else {
					require.Zero(t, time.Since(start))
					require.Zero(t, wire.deadlineResets.Load(), "the outer Prepare still owns the watcher")
				}
				select {
				case <-wire.writeStarted:
					require.True(t, tc.cancelRequest, "default watcher flushed canceled Execute")
				default:
					require.False(t, tc.cancelRequest, "CancelRequest cleanup skipped the flush")
				}
			})
		})
	}
}
