package fbconn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func retryTestTransaction(t *testing.T) (*FbConn, *FBTransaction, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	conn := newDetachTestConn(client)
	conn.config.Autocommit = true
	tx := &FBTransaction{Connection: conn, Handle: 42}
	conn.activeTransactions = map[*FBTransaction]struct{}{tx: {}}
	conn.internalTransaction = tx
	require.NoError(t, server.SetDeadline(time.Now().Add(3*time.Second)))
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = conn.Close(ctx)
		_ = server.Close()
		select {
		case <-conn.CleanupDone():
		case <-time.After(3 * time.Second):
			t.Error("transport cleanup did not finish")
		}
	})
	return conn, tx, server
}

func retryTestRequest(r *fbproto.XDRReader, opcode int) error {
	got, err := r.ReadInt32()
	if err != nil {
		return err
	}
	handle, err := r.ReadInt32()
	if err != nil {
		return err
	}
	if got != opcode || handle != 42 {
		return fmt.Errorf("got opcode=%d handle=%d, want opcode=%d handle=42", got, handle, opcode)
	}
	return nil
}

func retryTestResponse(w *fbproto.XDRWriter, code int) error {
	for _, value := range []int{fbproto.Op_response, 0, 0, 0, 0, fbproto.Isc_arg_gds, code, fbproto.Isc_arg_end} {
		if err := w.WriteInt32(value); err != nil {
			return err
		}
	}
	return nil
}

func TestInterruptedSQLRequestWrite(t *testing.T) {
	const sql = "update t set v = v + 1"
	for _, op := range []struct {
		name   string
		opcode int
		run    func(*FbConn, *FBTransaction, context.Context) error
	}{
		{"ExecImmediateTx", fbproto.Op_exec_immediate, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			return conn.ExecImmediateTx(ctx, tx, sql)
		}},
		{"ExecParamsTx_prepare", fbproto.Op_allocate_statement, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			return conn.ExecParamsTx(ctx, tx, sql, nil).Read().Err
		}},
		{"FreeStatement/prepare", fbproto.Op_free_statement, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			if err := conn.lock(); err != nil {
				return err
			}
			defer conn.unlock()
			conn.contextWatcher.Watch(ctx)
			defer conn.contextWatcher.Unwatch()
			return conn.freeStatementHandleLocked(ctx, 42)
		}},
		{"FreeStatement/deallocate", fbproto.Op_free_statement, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			st := &Statement{conn: conn, Description: &StatementDescription{StatementHandle: 42}}
			return st.Deallocate(ctx)
		}},
		{"ExecImmediate_start_transaction", fbproto.Op_transaction, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			return conn.ExecImmediate(ctx, sql)
		}},
		{"CreateBlob", fbproto.Op_create_blob, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			_, _, err := conn.CreateBlob(ctx, tx, nil)
			return err
		}},
		{"GetSegmentInto", fbproto.Op_get_segment, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			_, _, err := (&remoteBlob{conn: conn}).GetSegmentInto(ctx, make([]byte, 1))
			return err
		}},
		{"Seek", fbproto.Op_seek_blob, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			_, err := (&remoteBlob{conn: conn}).Seek(ctx, 0, io.SeekStart)
			return err
		}},
		{"PutSegment", fbproto.Op_put_segment, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			return (&remoteBlob{conn: conn}).PutSegment(ctx, []byte("data"))
		}},
		{"PutSegments", fbproto.Op_put_segment, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			_, err := (&remoteBlob{conn: conn}).PutSegments(ctx, [][]byte{make([]byte, conn.writer.Size())})
			return err
		}},
		{"CloseBlob", fbproto.Op_close_blob, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			return (&remoteBlob{conn: conn}).Close(ctx)
		}},
		{"CancelBlob", fbproto.Op_cancel_blob, func(conn *FbConn, _ *FBTransaction, ctx context.Context) error {
			return (&remoteBlob{conn: conn}).Cancel(ctx)
		}},
		// Small requests block in Flush. Filling the buffer forces a write inside WriteMessage.
		{"GetSlice/flush", fbproto.Op_get_slice, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			_, err := conn.getArray(ctx, tx, 1, fbproto.Isc_blr_long, 4, 4, nil)
			return err
		}},
		{"GetSlice/write", fbproto.Op_get_slice, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			sdl := make([]byte, conn.writer.Size())
			_, err := conn.getArray(ctx, tx, 1, fbproto.Isc_blr_long, 4, 4, sdl)
			return err
		}},
		{"PutSlice/flush", fbproto.Op_put_slice, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			_, err := conn.putArray(ctx, tx, []byte{0, 0, 0, 1}, 4, nil)
			return err
		}},
		{"PutSlice/write", fbproto.Op_put_slice, func(conn *FbConn, tx *FBTransaction, ctx context.Context) error {
			data := make([]byte, conn.writer.Size())
			_, err := conn.putArray(ctx, tx, data, len(data), nil)
			return err
		}},
	} {
		if op.opcode == fbproto.Op_free_statement {
			t.Run(op.name+"/retryable transport error", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				writeErr := &fbconnError{err: os.ErrDeadlineExceeded, safeToRetry: true}
				conn := newDetachTestConn(&prepareCleanupTestConn{cancelOnWrite: cancel, writeErr: writeErr})

				err := op.run(conn, nil, ctx)
				require.ErrorIs(t, err, writeErr)
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, Timeout(err))
				require.False(t, SafeToRetry(err))
				require.True(t, conn.IsClosed())
				waitCleanupDone(t, conn)
			})
		}
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded} {
			t.Run(op.name+"/"+cause.Error(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client, peer := net.Pipe()
					defer func() { _ = peer.Close() }()
					conn := newDetachTestConn(client)
					encoding, err := fbproto.NewEncoding("UTF8")
					require.NoError(t, err)
					conn.Encoding = encoding
					tx := &FBTransaction{Connection: conn, Handle: 42}
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					if op.opcode == fbproto.Op_get_slice || op.opcode == fbproto.Op_put_slice {
						conn.contextWatcher.Watch(ctx)
						defer conn.contextWatcher.Unwatch()
					}
					done := make(chan error, 1)
					go func() { done <- op.run(conn, tx, ctx) }()

					opcode, err := fbproto.NewXDRReader(peer).ReadInt32()
					require.NoError(t, err)
					require.Equal(t, op.opcode, opcode)
					if conn.writeMu.TryLock() {
						conn.writeMu.Unlock()
						t.Error("connection write lock released before the request was complete")
					}
					switch cause {
					case context.Canceled:
						cancel()
					case context.DeadlineExceeded:
						time.Sleep(time.Second)
					case os.ErrDeadlineExceeded:
						require.NoError(t, client.SetWriteDeadline(time.Now()))
					}
					synctest.Wait()
					select {
					case err := <-done:
						require.ErrorIs(t, err, cause)
						if op.opcode == fbproto.Op_free_statement {
							require.ErrorIs(t, err, os.ErrDeadlineExceeded)
						}
						require.Equal(t, cause != context.Canceled, Timeout(err))
						require.False(t, SafeToRetry(err))
						require.True(t, conn.IsClosed())
						if cause == os.ErrDeadlineExceeded {
							require.NoError(t, ctx.Err())
						}
					default:
						t.Fatal("still waiting for the peer after the interrupted write")
					}
				})
			})
		}
	}
}

func TestExecCanceledAfterTransactionStart(t *testing.T) {
	var begin bytes.Buffer
	require.NoError(t, (&fbproto.OpTransaction{}).Write(fbproto.NewXDRWriter(&begin)))
	for _, mode := range []string{"new_autocommit", "previous_tx_closed", "existing_implicit", "explicit", "autocommit_off"} {
		for _, method := range []string{"ExecImmediate", "ExecParams", "Prepare", "Statement.Exec", "PrepareBatchStatement", "Batch.Execute", "OpenBlob", "CreateBlob"} {
			t.Run(mode+"/"+method, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var replies bytes.Buffer
				w := fbproto.NewXDRWriter(&replies)
				require.NoError(t, writeProbeResponse(w, 42)) // BeginTx succeeds.
				require.NoError(t, writeProbeResponse(w, 0))  // Later rollback by the caller.
				transport := &prepareCleanupTestConn{}
				conn := newDetachTestConn(transport)
				conn.config.Autocommit = mode != "autocommit_off"
				conn.activeTransactions = make(map[*FBTransaction]struct{})
				// Deliver the complete BeginTx reply even as the request is canceled.
				conn.client = fbproto.NewClient(&batchCancelReader{Reader: &replies, cancel: cancel}, conn.writer, nil)

				switch mode {
				case "previous_tx_closed":
					conn.internalTransaction = &FBTransaction{Connection: conn, Handle: 41, Closed: true}
				case "existing_implicit":
					_, _, err := conn.ensureInternalTransaction(t.Context(), nil, false)
					require.NoError(t, err)
				case "explicit":
					_, err := conn.StartTransaction(t.Context())
					require.NoError(t, err)
				}
				const sql = "update t set v = v + 1"
				var err error
				switch method {
				case "ExecImmediate":
					err = conn.ExecImmediate(ctx, sql)
				case "ExecParams":
					_, err = conn.ExecParams(ctx, sql, nil).Close()
				case "Prepare":
					var st *Statement
					st, err = conn.Prepare(ctx, sql)
					require.Nil(t, st)
				case "PrepareBatchStatement":
					_, err = conn.PrepareBatchStatement(ctx, sql)
				case "Batch.Execute":
					b := &Batch{st: &Statement{conn: conn}, state: batchStateCreated, bufferState: batchBufferPending}
					var completion *BatchCompletion
					completion, err = b.Execute(ctx, nil)
					require.Nil(t, completion)
					require.True(t, b.HasPending())
					require.False(t, b.NeedsReset())
				case "OpenBlob":
					_, err = conn.OpenBlob(ctx, nil, 1, nil, false)
				case "CreateBlob":
					_, _, err = conn.CreateBlob(ctx, nil, nil)
				case "Statement.Exec":
					st := &Statement{
						conn:        conn,
						Description: &StatementDescription{StatementInfo: &StatementInfo{}},
					}
					_, err = st.Exec(ctx, nil).Close()
				}
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, Timeout(err))
				require.Equal(t, 1, strings.Count(err.Error(), context.Canceled.Error()))
				require.True(t, SafeToRetry(err))
				require.Equal(t, begin.Bytes(), transport.written.Bytes(), "only BeginTx may be sent")

				if mode == "new_autocommit" || mode == "previous_tx_closed" {
					require.True(t, conn.IsClosed())
					waitCleanupDone(t, conn)
				} else {
					require.False(t, conn.IsClosed())
					require.True(t, conn.ActiveBoundTx())
					require.Equal(t, 42, conn.internalTransaction.Handle)
					require.NoError(t, conn.internalTransaction.Rollback(t.Context()))
				}
			})
		}
	}
}

func TestDeadlineBeforeCleanup(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	for _, step := range []string{"free statement", "rollback", "server error", "argument deadline", "result reader", "before SQL", "before commit"} {
		t.Run(step, func(t *testing.T) {
			transport := &prepareCleanupTestConn{}
			conn := newDetachTestConn(transport)
			conn.config.Autocommit = true
			tx := &FBTransaction{Connection: conn, Handle: 42}
			conn.internalTransaction = tx

			var err error
			switch step {
			case "free statement":
				err = conn.freeStatementHandleLocked(ctx, 1)
			case "rollback":
				err = conn.RollbackAutocommitTx(ctx, nil)
			case "server error":
				serverErr := &FbError{Code: "40001", Message: "deadlock"}
				err = conn.rollbackAfterOperationError(ctx, tx, true, serverErr)
				require.ErrorIs(t, err, serverErr)
			case "argument deadline":
				argErr := fmt.Errorf("encoding argument: %w", context.DeadlineExceeded)
				err = conn.RollbackAutocommitTx(ctx, argErr)
				require.ErrorIs(t, err, argErr)
			case "result reader":
				require.NoError(t, conn.lock())
				conn.contextWatcher.Watch(ctx)
				readErr := fmt.Errorf("reading result: %w", context.DeadlineExceeded)
				rr := &ResultReader{fbConn: conn, ctx: ctx, boundTransaction: tx, err: readErr}
				_, err = rr.Close()
				require.ErrorIs(t, err, readErr)
			case "before SQL":
				err = conn.rollbackAfterOperationError(ctx, tx, true, newContextAlreadyDoneError(ctx))
			case "before commit":
				err = conn.commitInternalTx(ctx, tx)
			}

			require.True(t, conn.IsClosed())
			waitCleanupDone(t, conn)
			require.Empty(t, transport.written.Bytes())
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.True(t, Timeout(err))
			require.Equal(t, step == "before SQL", SafeToRetry(err))
			require.Equal(t, 1, strings.Count(err.Error(), context.DeadlineExceeded.Error()))
		})
	}
}

func TestRollbackAutocommitTxPreservesHandlerDeadline(t *testing.T) {
	conn := newDetachTestConn(&prepareCleanupTestConn{})
	conn.config.Autocommit = true
	conn.internalTransaction = &FBTransaction{Connection: conn, Handle: 42}
	conn.contextHandler = &rejectingRequestStartHandler{err: context.DeadlineExceeded}
	cause := errors.New("encoding failed")

	err := conn.RollbackAutocommitTx(t.Context(), cause)
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, Timeout(err), "only the custom handler reported a deadline")
	waitCleanupDone(t, conn)
}

func TestInternalCommitLostReplyDisallowsRetry(t *testing.T) {
	conn, tx, server := retryTestTransaction(t)
	done := make(chan error, 1)
	go func() {
		err := retryTestRequest(fbproto.NewXDRReader(server), fbproto.Op_commit)
		_ = server.Close()
		done <- err
	}()
	err := conn.commitInternalTx(context.Background(), tx)
	require.Error(t, err)
	require.NoError(t, <-done)
	assert.True(t, conn.IsClosed())
	assert.False(t, SafeToRetry(err), "cleanup must not authorize repeating possibly committed SQL")
	var fbErr *FbError
	require.ErrorAs(t, err, &fbErr)
	assert.Equal(t, "08006", fbErr.Code)
	t.Logf("retry=%t; error=%v", SafeToRetry(err), err)
}

func TestResultReaderAutocommitCancellation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		opcode       int
		partialWrite bool
	}{
		{name: "before_commit"},
		{name: "writing_commit", opcode: fbproto.Op_commit, partialWrite: true},
		{name: "reading_commit", opcode: fbproto.Op_commit},
		{name: "writing_rollback", opcode: fbproto.Op_rollback, partialWrite: true},
		{name: "reading_rollback", opcode: fbproto.Op_rollback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, tx, peer := retryTestTransaction(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			require.NoError(t, conn.lock())
			conn.contextWatcher.Watch(ctx)
			// The DML response and affected-row count have both been received.
			reader := &ResultReader{
				fbConn:             conn,
				ctx:                ctx,
				boundTransaction:   tx,
				sqlMayHaveExecuted: true,
				rowsInfoPopulated:  true,
			}
			if tc.opcode == 0 {
				cancel()
			}
			var resultErr error
			done := make(chan struct{})
			go func() {
				resultErr = reader.Read().Err
				close(done)
			}()
			defer func() {
				_ = peer.Close()
				<-done
			}()

			r := fbproto.NewXDRReader(peer)
			if tc.opcode == fbproto.Op_rollback {
				require.NoError(t, retryTestRequest(r, fbproto.Op_commit))
				require.NoError(t, retryTestResponse(fbproto.NewXDRWriter(peer), fbproto.Isc_deadlock))
			}
			if tc.partialWrite {
				opcode, err := r.ReadInt32()
				require.NoError(t, err)
				require.Equal(t, tc.opcode, opcode)
			} else if tc.opcode != 0 {
				require.NoError(t, retryTestRequest(r, tc.opcode))
			}
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("canceled autocommit still waiting for the peer")
			}
			require.ErrorIs(t, resultErr, context.Canceled)
			require.False(t, SafeToRetry(resultErr), "the SQL preceding commit has already executed")
			require.True(t, conn.IsClosed())
			if tc.opcode == fbproto.Op_rollback {
				var fbErr *FbError
				require.ErrorAs(t, resultErr, &fbErr)
				require.Contains(t, fbErr.GdsCodes, fbproto.Isc_deadlock)
			}
			_, err := r.ReadInt32()
			require.ErrorIs(t, err, io.EOF, "no further bytes may be sent after cancellation")
		})
	}
}

func TestInternalCommitRefusalRollsBack(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback_fails=%t", rollbackFails), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, tx, peer := retryTestTransaction(t)
				require.NoError(t, peer.SetDeadline(time.Now().Add(time.Minute)))
				result := make(chan error, 1)
				go func() { result <- conn.commitInternalTx(context.Background(), tx) }()

				r, w := fbproto.NewXDRReader(peer), fbproto.NewXDRWriter(peer)
				require.NoError(t, retryTestRequest(r, fbproto.Op_commit))
				require.NoError(t, retryTestResponse(w, fbproto.Isc_deadlock))
				require.NoError(t, retryTestRequest(r, fbproto.Op_rollback))
				time.Sleep(10 * time.Second) // Virtual time, longer than the old cleanup timeout.
				code := 0
				if rollbackFails {
					code = fbproto.Isc_lock_conflict
				}
				require.NoError(t, retryTestResponse(w, code))

				err := <-result
				var fbErr *FbError
				require.ErrorAs(t, err, &fbErr)
				require.Contains(t, fbErr.GdsCodes, fbproto.Isc_deadlock)
				require.False(t, SafeToRetry(err))
				require.Equal(t, rollbackFails, conn.IsClosed())
				if rollbackFails {
					require.Contains(t, err.Error(), "rollback internal tx")
				} else {
					require.False(t, conn.ActiveTx())
				}
			})
		})
	}
}

func TestResultReaderReleasesStatementWithBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, tx, peer := retryTestTransaction(t)
		require.NoError(t, peer.SetDeadline(time.Now().Add(time.Minute)))
		require.NoError(t, conn.lock())
		rr := &ResultReader{
			fbConn:           conn,
			ctx:              context.Background(),
			boundTransaction: tx,
			ownsStatement:    &Statement{conn: conn, Description: &StatementDescription{StatementHandle: 42}},
		}
		done := make(chan error, 1)
		go func() {
			_, err := rr.Close()
			done <- err
		}()

		r, w := fbproto.NewXDRReader(peer), fbproto.NewXDRWriter(peer)
		require.NoError(t, retryTestRequest(r, fbproto.Op_free_statement))
		time.Sleep(10 * time.Second) // Hold the final word of the write past the old timeout in virtual time.
		option, err := r.ReadInt32()
		require.NoError(t, err)
		require.Equal(t, fbproto.DSQL_drop, option)
		require.NoError(t, retryTestRequest(r, fbproto.Op_commit))
		require.NoError(t, retryTestResponse(w, 0)) // Deferred FreeStatement response.
		require.NoError(t, retryTestResponse(w, 0)) // Commit response.
		require.NoError(t, <-done)
		require.False(t, conn.ActiveTx())
	})
}

func TestResultReaderCancelDuringRollbackAfterStatementError(t *testing.T) {
	conn, tx, peer := retryTestTransaction(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, conn.lock())
	conn.contextWatcher.Watch(ctx)
	sqlErr := &FbError{GdsCodes: []int{fbproto.Isc_unique_key_violation}}
	reader := ResultReader{
		fbConn:             conn,
		ctx:                ctx,
		boundTransaction:   tx,
		sqlMayHaveExecuted: true,
		err:                sqlErr,
	}
	result := make(chan error, 1)
	go func() {
		_, err := reader.Close()
		result <- err
	}()
	require.NoError(t, retryTestRequest(fbproto.NewXDRReader(peer), fbproto.Op_rollback))
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, sqlErr)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, SafeToRetry(err))
		require.True(t, conn.IsClosed())
	case <-time.After(2 * time.Second):
		t.Fatal("canceled rollback is still waiting for the server response")
	}
}

type cancelBeforeRollback struct {
	DeadlineContextWatcherHandler
	cancel context.CancelFunc
}

func (h *cancelBeforeRollback) HandleBeforeRequest() error {
	h.cancel()
	return nil
}

func TestPutSegmentsErrorWhileDrainingResponses(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, peer := net.Pipe()
				defer func() { _ = peer.Close() }()
				conn := newDetachTestConn(client)
				blob := &remoteBlob{conn: conn}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				segments := [][]byte{{1, 2}, {3}, {4}}
				var written int
				done := make(chan error, 1)
				go func() {
					var err error
					written, err = blob.PutSegments(ctx, segments)
					done <- err
				}()

				// Accept the batch, confirm the first segment and reject the second.
				_, err := peer.Read(make([]byte, conn.writer.Size()))
				require.NoError(t, err)
				w := fbproto.NewXDRWriter(peer)
				require.NoError(t, writeProbeResponse(w, 0))
				require.NoError(t, retryTestResponse(w, fbproto.Isc_deadlock))
				synctest.Wait()
				require.Empty(t, done, "PutSegments must wait for the third response")

				switch cause {
				case context.Canceled:
					cancel()
				case context.DeadlineExceeded:
					time.Sleep(time.Second)
				case os.ErrDeadlineExceeded:
					require.NoError(t, client.SetReadDeadline(time.Now()))
				}
				synctest.Wait()
				require.Len(t, done, 1)
				err = <-done
				var fbErr *FbError
				require.ErrorAs(t, err, &fbErr)
				require.Equal(t, "40001", fbErr.Code)
				require.Contains(t, fbErr.GdsCodes, fbproto.Isc_deadlock)
				require.ErrorIs(t, err, cause)
				require.Equal(t, cause != context.Canceled, Timeout(err))
				require.False(t, SafeToRetry(err))
				require.Equal(t, len(segments[0]), written)
				require.True(t, conn.IsClosed())
			})
		})
	}
}

func TestBlobErrorWithCanceledRollbackIsNotRetryable(t *testing.T) {
	for _, method := range []string{"OpenBlob", "CreateBlob"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var responses bytes.Buffer
			require.NoError(t, retryTestResponse(fbproto.NewXDRWriter(&responses), fbproto.Isc_deadlock))
			transport := &prepareCleanupTestConn{}
			conn := newDetachTestConn(transport)
			conn.client = fbproto.NewClient(&responses, conn.writer, nil)
			conn.internalTransaction = &FBTransaction{Connection: conn, Handle: 42}
			conn.config.Autocommit = true
			var blobBytes int
			conn.config.OnFbError = func(c *FbConn, _ *FbError) bool {
				blobBytes = transport.written.Len()
				c.contextHandler = &cancelBeforeRollback{cancel: cancel}
				return true
			}

			var err error
			if method == "OpenBlob" {
				_, err = conn.OpenBlob(ctx, nil, 1, nil, false)
			} else {
				_, _, err = conn.CreateBlob(ctx, nil, nil)
			}
			var fbErr *FbError
			require.ErrorAs(t, err, &fbErr)
			require.Contains(t, fbErr.GdsCodes, fbproto.Isc_deadlock)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, blobBytes, transport.written.Len(), "rollback was not sent")
			require.True(t, conn.IsClosed())
			waitCleanupDone(t, conn)
			require.False(t, SafeToRetry(err))
		})
	}
}

func TestTransactionEndRejectsUnexpectedReply(t *testing.T) {
	for _, end := range []struct {
		name   string
		opcode int
		call   func(*FBTransaction, context.Context) error
	}{
		{"commit", fbproto.Op_commit, (*FBTransaction).Commit},
		{"rollback", fbproto.Op_rollback, (*FBTransaction).Rollback},
	} {
		t.Run(end.name, func(t *testing.T) {
			conn, tx, server := retryTestTransaction(t)
			done := make(chan error, 1)
			go func() {
				if err := retryTestRequest(fbproto.NewXDRReader(server), end.opcode); err != nil {
					done <- err
					return
				}
				w := fbproto.NewXDRWriter(server)
				for _, value := range []int{fbproto.Op_accept, 13, 1, 0} {
					if err := w.WriteInt32(value); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			err := end.call(tx, context.Background())
			assert.Error(t, err, "an unrelated protocol message is not confirmation")
			assert.True(t, conn.IsClosed(), "unexpected response makes protocol state unusable")
			require.NoError(t, <-done)
		})
	}
}

var errLostCommitReply = errors.New("retryTest: discard the commit response")

type retryTestDropReadConn struct {
	net.Conn
	drop atomic.Bool
}

func (c *retryTestDropReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.drop.Swap(false) {
		_ = c.Close()
		return 0, errLostCommitReply
	}
	return n, err
}

func retryTestConnect(t *testing.T, ctx context.Context, config *Config) *FbConn {
	t.Helper()
	conn, err := ConnectConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cleanupCtx)
	})
	return conn
}

func retryTestDatabase(t *testing.T) (context.Context, *Config, *FbConn, string) {
	t.Helper()
	url := os.Getenv("FBX_TEST_DATABASE")
	if url == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	config, err := ParseConfig(url)
	require.NoError(t, err)
	config.Autocommit = true
	admin := retryTestConnect(t, ctx, config)
	t.Logf("server=%v", admin.ServerVersion())
	table := fmt.Sprintf("fbx_rev_%d", time.Now().UnixNano()%1000000000000)
	require.NoError(t, admin.ExecImmediate(ctx, "create table "+table+" (id integer)"))
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := admin.ExecImmediate(cleanupCtx, "drop table "+table); err != nil {
			t.Errorf("remove regression table: %v", err)
		}
	})
	return ctx, config, admin, table
}

func retryTestCount(t *testing.T, ctx context.Context, conn *FbConn, table string, id int) uint32 {
	t.Helper()
	result := conn.ExecParams(ctx, fmt.Sprintf("select cast(count(*) as integer) from %s where id=%d", table, id), nil).Read()
	require.NoError(t, result.Err)
	require.Len(t, result.Rows, 1)
	require.Len(t, result.Rows[0][0], 4)
	return binary.BigEndian.Uint32(result.Rows[0][0])
}

func TestAutocommitCanceledBeforeCommitDoesNotLeakRows(t *testing.T) {
	ctx, config, admin, table := retryTestDatabase(t)
	config.Autocommit = false
	conn := retryTestConnect(t, ctx, config)
	require.NoError(t, conn.ExecImmediate(ctx, "insert into "+table+" (id) values (1)"))
	conn.config.Autocommit = true
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err := conn.commitInternalTx(canceled, conn.internalTransaction)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, SafeToRetry(err))
	require.True(t, conn.IsClosed())
	config.Autocommit = true
	nextConn := retryTestConnect(t, ctx, config)
	require.NoError(t, nextConn.ExecImmediate(ctx, "insert into "+table+" (id) values (2)"))
	previousRows := retryTestCount(t, ctx, admin, table, 1)
	nextRows := retryTestCount(t, ctx, admin, table, 2)
	t.Logf("rows from failed call=%d; rows from next call=%d", previousRows, nextRows)
	assert.Equal(t, uint32(0), previousRows, "the next query committed changes from the failed call")
	assert.Equal(t, uint32(1), nextRows)
}

func TestAutocommitLostCommitReplyDoesNotDuplicateRows(t *testing.T) {
	ctx, config, admin, table := retryTestDatabase(t)
	config.Autocommit = false
	dial := config.DialFunc
	var transport *retryTestDropReadConn
	config.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		transport = &retryTestDropReadConn{Conn: conn}
		return transport, nil
	}
	conn := retryTestConnect(t, ctx, config)
	require.NoError(t, conn.ExecImmediate(ctx, "insert into "+table+" (id) values (1)"))
	conn.config.Autocommit = true
	transport.drop.Store(true)
	err := conn.commitInternalTx(ctx, conn.internalTransaction)
	require.ErrorIs(t, err, errLostCommitReply)
	require.True(t, conn.IsClosed())
	assert.False(t, SafeToRetry(err))
	if SafeToRetry(err) {
		// Model an application honoring the public retry indicator. This is
		// the same decision that stdlib turns into driver.ErrBadConn.
		retryConfig := config.Copy()
		retryConfig.DialFunc = dial
		retryConfig.Autocommit = true
		retryConn := retryTestConnect(t, ctx, retryConfig)
		require.NoError(t, retryConn.ExecImmediate(ctx, "insert into "+table+" (id) values (1)"))
	}
	rows := retryTestCount(t, ctx, admin, table, 1)
	t.Logf("rows after honoring SafeToRetry=%d", rows)
	assert.Equal(t, uint32(1), rows, "SQL was repeated after its commit had already succeeded")
}

func TestNetworkTimeoutBeforeCleanupCancel(t *testing.T) {
	for _, op := range []string{"StartTransaction", "Commit", "Rollback", "Prepare", "ExecImmediateTx", "Statement.Exec", "Batch.Send", "CreateBlob", "Blob.Info"} {
		for _, phase := range []string{"write", "read"} {
			t.Run(op+"/"+phase, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ioErr := &fbconnError{err: os.ErrDeadlineExceeded, safeToRetry: true}
				b, wire := newBatchProtocolTest(t, iotest.ErrReader(ioErr))
				conn := b.st.conn
				conn.eventChannel = newEventChannel(&serviceContextCloseConn{Conn: &noopConn{}, interrupt: cancel})
				if phase == "write" {
					wire.writeErr = ioErr
				}

				tx := &FBTransaction{Connection: conn, Handle: 42}
				var err error
				switch op {
				case "StartTransaction":
					_, err = conn.StartTransaction(ctx)
				case "Commit":
					err = tx.Commit(ctx)
				case "Rollback":
					err = tx.Rollback(ctx)
				case "Prepare":
					conn.internalTransaction = tx
					conn.Encoding = conn.client.Encoding
					_, err = conn.Prepare(ctx, "update t set v = ?")
				case "ExecImmediateTx":
					var commands []int
					conn.Encoding = conn.client.Encoding
					conn.contextHandler = &CancelRequestContextWatcherHandler{Conn: conn, sendCancelOperationFunc: func(_ context.Context, kind int) error {
						commands = append(commands, kind)
						return nil
					}}
					conn.contextWatcher = ctxwatch.NewContextWatcher(conn.contextHandler)
					err = conn.ExecImmediateTx(ctx, tx, "update t set v = 1")
					require.Equal(t, []int{fbproto.Fb_cancel_enable, fbproto.Fb_cancel_disable}, commands)
				case "Statement.Exec":
					b.st.transaction = tx
					b.st.Description.StatementInfo.StatementType = fbproto.Isc_info_sql_stmt_update
					_, err = b.st.Exec(ctx, [][]byte{{0, 0, 0, 1}}).Close()
				case "Batch.Send":
					err = b.Send(ctx, [][]byte{{0, 0, 0, 1}})
					require.True(t, b.HasPending())
					require.True(t, b.NeedsReset())
				case "CreateBlob":
					_, _, err = conn.CreateBlob(ctx, tx, nil)
				case "Blob.Info":
					_, err = (&remoteBlob{conn: conn}).Info(ctx, nil, 32)
				}
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.ErrorIs(t, err, ioErr)
				require.NotErrorIs(t, err, context.Canceled)
				require.True(t, Timeout(err))
				require.False(t, SafeToRetry(err))
				require.True(t, conn.IsClosed())
			})
		}
	}
}
