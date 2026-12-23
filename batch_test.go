package fbx_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/firebirdsql/fbx"
	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbxtest"
	"github.com/stretchr/testify/require"
)

func TestPreparedBatchFixedChar(t *testing.T) {
	for _, tc := range []struct {
		charset string
		length  string
		full    string
	}{
		{"UTF8", "3", "😀😁😂"},
		{"ASCII", "5", "abcde"},
	} {
		t.Run(tc.charset, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			config := defaultConnTestRunner.CreateConfig(ctx, t)
			config.Encoding = tc.charset
			conn := mustConnect(t, config)
			defer closeConn(t, conn)
			skipIfBatchUnsupported(ctx, t, conn)
			table := "batch_fixed_char_" + strings.ToLower(tc.charset)
			_, err := conn.Exec(ctx, "recreate table "+table+" (v char("+tc.length+") character set "+tc.charset+", b char(5) character set OCTETS, id integer primary key)")
			require.NoError(t, err)
			defer func() {
				require.NoError(t, conn.DeallocateAll(context.Background()))
				_, err := conn.Exec(context.Background(), "drop table "+table)
				require.NoError(t, err)
			}()
			query := "insert into " + table + " (v, b, id) values (?, ?, ?)"
			batch, err := conn.PrepareBatch(ctx, query)
			require.NoError(t, err)
			defer func() { require.NoError(t, batch.Close(context.Background())) }()

			require.ErrorContains(t, batch.Add("abc", []byte{1, 2, 3, 4, 5, 6}, 0), "exceeds declared length")
			require.Zero(t, batch.PendingBytes())
			values := [][]any{
				{"abc", []byte{1, 0, 2}, 1},
				{"", []byte{}, 2},
				{nil, nil, 3},
				{tc.full, []byte{1, 2, 3, 4, 5}, 4},
			}
			for _, row := range values {
				require.NoError(t, batch.Add(row...))
			}
			require.NoError(t, batch.Flush(ctx))
			result, err := batch.Exec(ctx)
			require.NoError(t, err)
			require.EqualValues(t, len(values), result.Affected)

			ordinary := []any{"xy", []byte{0xff}, 5}
			_, err = conn.Exec(ctx, query, ordinary...)
			require.NoError(t, err)
			for _, row := range append(values, ordinary) {
				var text *string
				var binary []byte
				var id int
				err := conn.QueryRow(ctx, "select trim(v), b, id from "+table+" where id = ?", row[2]).Scan(&text, &binary, &id)
				require.NoError(t, err)
				require.Equal(t, row[2], id)
				if row[0] == nil {
					require.Nil(t, text)
					require.Nil(t, binary)
				} else {
					require.NotNil(t, text)
					require.Equal(t, row[0], *text)
					wantBinary := make([]byte, 5)
					copy(wantBinary, row[1].([]byte))
					require.Equal(t, wantBinary, binary)
				}
			}
		})
	}
}

func TestExecBatchRows(t *testing.T) {
	ctx := context.Background()
	fbxtest.RunWithQueryExecModes(ctx, t, defaultConnTestRunner, nil, func(ctx context.Context, t testing.TB, conn *fbx.Conn) {
		skipIfBatchUnsupported(ctx, t, conn)
		table := batchTestTableName(t, "fbx_exec_rows")
		_, err := conn.Exec(ctx, "recreate table "+table+" (id integer primary key, note varchar(30))")
		require.NoError(t, err)
		query := "insert into " + table + " (id, note) values (?, ?)"

		status, err := conn.Exec(ctx, query, fbx.BatchRows{{1, "one"}, {2, "two"}})
		require.NoError(t, err)
		require.True(t, status.Insert())
		require.EqualValues(t, 2, status.RowsAffected())
		require.False(t, conn.FbConn().ActiveTx())

		_, err = conn.Exec(ctx, query, 3, "ordinary")
		require.NoError(t, err)
		_, err = conn.Prepare(ctx, "exec_rows", query)
		require.NoError(t, err)
		_, err = conn.Exec(ctx, "exec_rows", fbx.BatchRows{})
		require.NoError(t, err)
		require.True(t, conn.FbConn().ActiveBoundTx())
		_, err = conn.Exec(ctx, "exec_rows", fbx.BatchRows{{4}})
		require.ErrorContains(t, err, "batch row 0")
		require.True(t, conn.FbConn().ActiveBoundTx())
		status, err = conn.Exec(ctx, "exec_rows", fbx.BatchRows{{4, "named"}})
		require.NoError(t, err)
		require.EqualValues(t, 1, status.RowsAffected())
		require.False(t, conn.FbConn().ActiveTx())
		require.NoError(t, conn.Deallocate(ctx, "exec_rows"))

		status, err = conn.Exec(ctx, query, fbx.BatchRows(nil))
		require.NoError(t, err)
		require.Zero(t, status.RowsAffected())
		require.False(t, conn.FbConn().ActiveTx())
		_, err = conn.Exec(ctx, query, fbx.BatchRows{{5, "valid"}, {6}})
		require.ErrorContains(t, err, "batch row 1")
		require.False(t, conn.FbConn().ActiveTx())

		_, err = conn.Exec(ctx, query, fbx.BatchRows{{5, "rolled back"}, {1, "duplicate"}})
		var batchErr *fbx.BatchExecutionError
		require.ErrorAs(t, err, &batchErr)
		require.Equal(t, 1, batchErr.Errors[0].Row)
		require.False(t, fbconn.SafeToRetry(err))
		require.False(t, conn.FbConn().ActiveTx())
		var count int
		require.NoError(t, conn.QueryRow(ctx, "select count(*) from "+table).Scan(&count))
		require.Equal(t, 4, count)

		_, err = conn.Query(ctx, query, fbx.BatchRows{{5, "invalid API"}})
		require.ErrorContains(t, err, "BatchRows must be executed with Exec")
		require.False(t, conn.FbConn().ActiveTx())

		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, query, fbx.BatchRows{{5, "first"}})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, query, fbx.BatchRows{{6, "second"}})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, query, fbx.BatchRows{{1, "duplicate"}})
		require.ErrorAs(t, err, &batchErr)
		require.NoError(t, tx.QueryRow(ctx, "select count(*) from "+table).Scan(&count))
		require.Equal(t, 6, count)
		require.NoError(t, tx.Rollback(ctx))
		require.NoError(t, conn.QueryRow(ctx, "select count(*) from "+table).Scan(&count))
		require.Equal(t, 4, count)
	})
}

func TestTxPrepareBatchUpdateDeleteCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	checkConn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, checkConn)

	table := batchTestTableName(t, "fbx_txpb_commit")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	pbUpdate, err := tx.PrepareBatch(ctx, "update "+table+" set note = ? where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbUpdate.Close(ctx))
	}()

	require.NoError(t, pbUpdate.Add("one-tx", 1))
	require.NoError(t, pbUpdate.Add("two-tx", 2))

	updateResult, err := pbUpdate.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, updateResult.Affected)

	pbDelete, err := tx.PrepareBatch(ctx, "delete from "+table+" where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbDelete.Close(ctx))
	}()

	require.NoError(t, pbDelete.Add(3))
	require.NoError(t, pbDelete.Add(4))

	deleteResult, err := pbDelete.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, deleteResult.Affected)

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))

	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-tx"},
		{ID: 2, Note: "two-tx"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))
}

func TestTxPrepareBatchUpdateDeleteRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	checkConn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, checkConn)

	table := batchTestTableName(t, "fbx_txpb_rollback")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	pbUpdate, err := tx.PrepareBatch(ctx, "update "+table+" set note = ? where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbUpdate.Close(ctx))
	}()

	require.NoError(t, pbUpdate.Add("one-rb", 1))
	require.NoError(t, pbUpdate.Add("two-rb", 2))

	updateResult, err := pbUpdate.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, updateResult.Affected)

	pbDelete, err := tx.PrepareBatch(ctx, "delete from "+table+" where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbDelete.Close(ctx))
	}()

	require.NoError(t, pbDelete.Add(3))
	require.NoError(t, pbDelete.Add(4))

	deleteResult, err := pbDelete.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, deleteResult.Affected)

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))

	require.NoError(t, tx.Rollback(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))
}

func TestPreparedBatchMethodsAfterClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_closed")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)

	require.NoError(t, pb.Close(ctx))
	require.NoError(t, pb.Close(ctx))

	require.ErrorContains(t, pb.Add(1, "one"), "prepared batch is closed")
	require.ErrorContains(t, pb.Flush(ctx), "prepared batch is closed")

	_, err = pb.Exec(ctx)
	require.ErrorContains(t, err, "prepared batch is closed")
}

func TestTxPrepareBatchRejectDoesNotAbortExplicitTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_txpb_reject")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	_, err = tx.PrepareBatch(ctx, "select cast(? as integer) from rdb$database")
	require.ErrorContains(t, err, "batch supports only insert, update, and delete statements without result sets")

	_, err = tx.Exec(ctx, "insert into "+table+" (id, note) values (?, ?)", 1, "ok")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "ok"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestTxBatchMethodsReturnErrTxClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	_, err = tx.PrepareBatch(ctx, "insert into rdb$database(dummy) values (?)")
	require.ErrorIs(t, err, fbx.ErrTxClosed)

	_, err = tx.PrepareBatchWithOptions(ctx, "insert into rdb$database(dummy) values (?)", fbx.BatchOptions{})
	require.ErrorIs(t, err, fbx.ErrTxClosed)
}

func TestPreparedBatchExecWithoutRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_empty")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 0, result.Affected)
	require.Empty(t, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPreparedBatchPendingBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_pending")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.Equal(t, 0, pb.PendingBytes())

	require.NoError(t, pb.Add(1, "one"))
	firstSize := pb.PendingBytes()
	require.Greater(t, firstSize, 0)

	require.NoError(t, pb.Add(2, "two"))
	require.Greater(t, pb.PendingBytes(), firstSize)

	require.NoError(t, pb.Flush(ctx))
	require.Equal(t, 0, pb.PendingBytes())

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Affected)
	require.Equal(t, 0, pb.PendingBytes())
}

func TestPreparedBatchPendingBytesClearPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_pending_clear")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add(1, "drop me"))
	require.Greater(t, pb.PendingBytes(), 0)

	pb.ClearPending()
	require.Equal(t, 0, pb.PendingBytes())

	require.NoError(t, pb.Add(10, "kept"))
	require.Greater(t, pb.PendingBytes(), 0)

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Affected)
	require.Equal(t, 0, pb.PendingBytes())
	require.Equal(t, []batchDMLRow{
		{ID: 10, Note: "kept"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPrepareBatchWithOptionsDefaultBehavior(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_opts_default")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatchWithOptions(ctx, "insert into "+table+" (id, note) values (?, ?)", fbx.BatchOptions{})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add(1, "one"))
	require.NoError(t, pb.Add(2, "two"))

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Affected)
	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPrepareBatchWithOptionsBufferBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_opts")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	pb, err := conn.PrepareBatchWithOptions(ctx, "update "+table+" set note = ? where id = ?", fbx.BatchOptions{
		BufferBytes: 4096,
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add("one-buffered", 1))

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Affected)
	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-buffered"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

// A Flush of an existing batch reads two responses: the data message and its sync.
// Cancel after both have been read so the connection is still synchronized.
type cancelOnBatchFlushSync struct {
	cancel    context.CancelFunc
	responses int
}

func (w *cancelOnBatchFlushSync) Write(line []byte) (int, error) {
	if bytes.HasPrefix(line, []byte("S\tResponse ")) {
		w.responses++
		if w.responses == 2 {
			w.cancel()
		}
	}
	return len(line), nil
}

func TestPrepareBatchWithOptionsBufferBytesOverflow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	cfg := defaultConnTestRunner.CreateConfig(ctx, t)
	cfg.DefaultQueryExecMode = fbx.QueryExecModeExec
	inspect := mustConnect(t, cfg)
	defer closeConn(t, inspect)
	skipIfBatchUnsupported(ctx, t, inspect)

	for _, tc := range []struct {
		name            string
		cancelAfterSync bool
	}{
		{name: "live_context"},
		{name: "cancel_after_sync", cancelAfterSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := fmt.Sprintf("fbx_batch_overflow_%x", time.Now().UnixNano())
			_, err := inspect.Exec(ctx, "create table "+table+" (id integer primary key, note varchar(512))")
			require.NoError(t, err)
			defer mustExec(t, inspect, "drop table "+table)

			conn := mustConnect(t, cfg)
			defer closeConn(t, conn)
			pb, err := conn.PrepareBatchWithOptions(ctx, "insert into "+table+" (id, note) values (?, ?)", fbx.BatchOptions{BufferBytes: 4096})
			require.NoError(t, err)
			defer func() { require.NoError(t, pb.Close(context.Background())) }()

			require.NoError(t, pb.Add(0, "already flushed"))
			require.NoError(t, pb.Flush(ctx))
			for id := 1; id <= 32; id++ {
				require.NoError(t, pb.Add(id, strings.Repeat("a", 256)))
			}
			require.Positive(t, pb.PendingBytes())

			requestCtx, cancelRequest := context.WithCancel(ctx)
			defer cancelRequest()
			if tc.cancelAfterSync {
				conn.FbConn().Client().Trace(&cancelOnBatchFlushSync{cancel: cancelRequest}, fbproto.TracerOptions{SuppressTimestamps: true})
			}
			result, err := pb.Exec(requestCtx)
			conn.FbConn().Client().Untrace()
			require.ErrorContains(t, err, "Internal buffer overflow")
			require.False(t, fbconn.SafeToRetry(err))
			require.Zero(t, result.Affected)
			require.Zero(t, pb.PendingBytes())
			require.Empty(t, loadBatchDMLRows(t, ctx, inspect, table))

			if tc.cancelAfterSync {
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorContains(t, pb.Add(99, "blocked until reset"), "pending cleanup")
				_, err = pb.Exec(ctx)
				require.ErrorContains(t, err, "pending cleanup")
				require.NoError(t, pb.Cancel(ctx))
			}
			result, err = pb.Exec(ctx)
			require.NoError(t, err)
			require.Zero(t, result.Affected, "reset must also discard rows from earlier Flush calls")
			require.NoError(t, pb.Add(10, "after reset"))
			result, err = pb.Exec(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, result.Affected)
			require.Equal(t, []batchDMLRow{{ID: 10, Note: "after reset"}}, loadBatchDMLRows(t, ctx, inspect, table))
		})
	}
}

func TestTxPrepareBatchWithOptionsBufferBytesCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	checkConn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, checkConn)

	table := batchTestTableName(t, "fbx_txpb_opts")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	pb, err := tx.PrepareBatchWithOptions(ctx, "insert into "+table+" (id, note) values (?, ?)", fbx.BatchOptions{
		BufferBytes: 2048,
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add(1, "inside tx / one"))
	require.NoError(t, pb.Add(2, "inside tx / two"))

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Affected)

	require.Empty(t, loadBatchDMLRows(t, ctx, checkConn, table))
	require.NoError(t, tx.Commit(ctx))
	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "inside tx / one"},
		{ID: 2, Note: "inside tx / two"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))
}

func TestTxPrepareBatchClosedTxErrorType(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(ctx))

	_, err = tx.PrepareBatch(ctx, "update rdb$database set rdb$description = ?")
	require.ErrorIs(t, err, fbx.ErrTxClosed)
}

func TestPreparedBatchReuseUpdateDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_reuse_ud")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	pbUpdate, err := conn.PrepareBatch(ctx, "update "+table+" set note = ? where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbUpdate.Close(ctx))
	}()

	require.NoError(t, pbUpdate.Add("one-reuse", 1))
	updateResult, err := pbUpdate.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, updateResult.Affected)

	require.NoError(t, pbUpdate.Add("two-reuse", 2))
	updateResult, err = pbUpdate.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, updateResult.Affected)

	pbDelete, err := conn.PrepareBatch(ctx, "delete from "+table+" where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbDelete.Close(ctx))
	}()

	require.NoError(t, pbDelete.Add(3))
	deleteResult, err := pbDelete.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleteResult.Affected)

	require.NoError(t, pbDelete.Add(4))
	deleteResult, err = pbDelete.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleteResult.Affected)

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-reuse"},
		{ID: 2, Note: "two-reuse"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPreparedBatchFlushUpdateDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	checkConn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, checkConn)

	table := batchTestTableName(t, "fbx_pb_flush_ud")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	pbUpdate, err := conn.PrepareBatch(ctx, "update "+table+" set note = ? where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbUpdate.Close(ctx))
	}()

	require.NoError(t, pbUpdate.Add("one-flush", 1))
	require.NoError(t, pbUpdate.Flush(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))

	updateResult, err := pbUpdate.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, updateResult.Affected)

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-flush"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	pbDelete, err := tx.PrepareBatch(ctx, "delete from "+table+" where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbDelete.Close(ctx))
	}()

	require.NoError(t, pbDelete.Add(4))
	require.NoError(t, pbDelete.Flush(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-flush"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))

	deleteResult, err := pbDelete.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleteResult.Affected)

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-flush"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))

	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-flush"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
	}, loadBatchDMLRows(t, ctx, checkConn, table))
}

func TestPreparedBatchFlushCloseKeepsConnectionUsable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_flush_close")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)

	require.NoError(t, pb.Add(1, "flushed"))
	require.NoError(t, pb.Flush(ctx))
	require.NoError(t, pb.Close(ctx))

	ensureConnValid(t, conn)
	require.Empty(t, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPreparedBatchPartialFailureUpdateDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	updateTable := batchTestTableName(t, "fbx_pb_pf_upd")
	deleteParentTable := batchTestTableName(t, "fbx_pb_pf_parent")
	deleteChildTable := batchTestTableName(t, "fbx_pb_pf_child")

	_, err := conn.Exec(ctx, "recreate table "+updateTable+" (id integer not null primary key, note varchar(50) unique)")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, updateTable)

	pbUpdate, err := conn.PrepareBatch(ctx, "update "+updateTable+" set note = ? where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbUpdate.Close(ctx))
	}()

	require.NoError(t, pbUpdate.Add("same-note", 1))
	require.NoError(t, pbUpdate.Add("same-note", 2))

	updateResult, err := pbUpdate.Exec(ctx)
	require.ErrorContains(t, err, "batch failed at row 1")
	require.EqualValues(t, 1, updateResult.Affected)
	require.NotEmpty(t, updateResult.UpdateCounts, "default batch mode should still report per-row counts up to the failure")
	require.Greater(t, updateResult.UpdateCounts[0], int64(0), "row 0 succeeded — count must be positive")
	var updateSum int64
	for _, n := range updateResult.UpdateCounts {
		if n > 0 {
			updateSum += n
		}
	}
	require.Equal(t, updateResult.Affected, updateSum, "Affected must equal sum of positive UpdateCounts")
	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, conn, updateTable))

	_, err = conn.Exec(ctx, "recreate table "+deleteChildTable+" (id integer not null primary key, parent_id integer not null)")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "recreate table "+deleteParentTable+" (id integer not null primary key)")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "recreate table "+deleteChildTable+" (id integer not null primary key, parent_id integer not null references "+deleteParentTable+"(id))")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "insert into "+deleteParentTable+" (id) values (?)", 1)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "insert into "+deleteParentTable+" (id) values (?)", 2)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "insert into "+deleteChildTable+" (id, parent_id) values (?, ?)", 1, 2)
	require.NoError(t, err)

	pbDelete, err := conn.PrepareBatch(ctx, "delete from "+deleteParentTable+" where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbDelete.Close(ctx))
	}()

	require.NoError(t, pbDelete.Add(1))
	require.NoError(t, pbDelete.Add(2))

	deleteResult, err := pbDelete.Exec(ctx)
	require.ErrorContains(t, err, "batch failed at row 1")
	require.EqualValues(t, 1, deleteResult.Affected)

	var remainingIDs []int32
	rows, err := conn.Query(ctx, "select id from "+deleteParentTable+" order by id")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id int32
		require.NoError(t, rows.Scan(&id))
		remainingIDs = append(remainingIDs, id)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []int32{1, 2}, remainingIDs)
}

func TestPreparedBatchContinueOnErrorReportsAllRowErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_multi_err")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50) unique)")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	pb, err := conn.PrepareBatchWithOptions(ctx, "update "+table+" set note = ? where id = ?", fbx.BatchOptions{
		ContinueOnError: true,
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add("same-note", 1))
	require.NoError(t, pb.Add("same-note", 2))
	require.NoError(t, pb.Add("third-note", 3))
	require.NoError(t, pb.Add("third-note", 4))

	result, err := pb.Exec(ctx)
	require.Error(t, err)
	require.EqualValues(t, 2, result.Affected)

	require.Len(t, result.UpdateCounts, 4, "server must report one count per submitted row")
	require.Greater(t, result.UpdateCounts[0], int64(0), "row 0 succeeded — count must be positive")
	require.LessOrEqual(t, result.UpdateCounts[1], int64(0), "row 1 failed — count must be sentinel/zero")
	require.Greater(t, result.UpdateCounts[2], int64(0), "row 2 succeeded — count must be positive")
	require.LessOrEqual(t, result.UpdateCounts[3], int64(0), "row 3 failed — count must be sentinel/zero")

	var sum int64
	for _, n := range result.UpdateCounts {
		if n > 0 {
			sum += n
		}
	}
	require.Equal(t, result.Affected, sum, "Affected must equal sum of positive UpdateCounts")

	var batchErr *fbx.BatchExecutionError
	require.ErrorAs(t, err, &batchErr)
	require.Len(t, batchErr.Errors, 2)
	require.Equal(t, 1, batchErr.Errors[0].Row)
	require.Error(t, batchErr.Errors[0].Err)
	require.Equal(t, 3, batchErr.Errors[1].Row)
	require.Error(t, batchErr.Errors[1].Err)

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestTxNestedPrepareBatchCommitAndRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_nested_pb")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)
	seedBatchDMLRows(t, ctx, conn, table)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	nestedUpdate, err := tx.Begin(ctx)
	require.NoError(t, err)

	pbUpdate, err := nestedUpdate.PrepareBatch(ctx, "update "+table+" set note = ? where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbUpdate.Close(ctx))
	}()

	require.NoError(t, pbUpdate.Add("one-nested", 1))
	updateResult, err := pbUpdate.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, updateResult.Affected)
	require.NoError(t, nestedUpdate.Commit(ctx))

	nestedDelete, err := tx.Begin(ctx)
	require.NoError(t, err)

	pbDelete, err := nestedDelete.PrepareBatch(ctx, "delete from "+table+" where id = ?")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pbDelete.Close(ctx))
	}()

	require.NoError(t, pbDelete.Add(4))
	deleteResult, err := pbDelete.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleteResult.Affected)
	require.NoError(t, nestedDelete.Rollback(ctx))

	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "one-nested"},
		{ID: 2, Note: "two"},
		{ID: 3, Note: "three"},
		{ID: 4, Note: "four"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPreparedBatchCancelDiscardsFlushedRowsAndAllowsReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_cancel")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add(1, "first"))
	require.NoError(t, pb.Add(2, "second"))
	require.NoError(t, pb.Flush(ctx))

	canceledCtx, cancelRequest := context.WithCancel(ctx)
	cancelRequest()
	require.ErrorIs(t, pb.Cancel(canceledCtx), context.Canceled)
	require.ErrorContains(t, pb.Add(3, "blocked"), "pending cleanup")
	require.ErrorContains(t, pb.Flush(ctx), "pending cleanup")
	_, err = pb.Exec(ctx)
	require.ErrorContains(t, err, "pending cleanup")
	require.NoError(t, pb.Cancel(ctx))

	// Exec after Cancel sees no queued rows and is a no-op.
	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 0, result.Affected)
	require.Empty(t, loadBatchDMLRows(t, ctx, conn, table))

	// The batch is reusable after Cancel: a new row can be added and executed.
	require.NoError(t, pb.Add(10, "post-cancel"))
	result, err = pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Affected)
	require.Equal(t, []batchDMLRow{
		{ID: 10, Note: "post-cancel"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPreparedBatchCancelWithoutFlushOnlyClearsLocalQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_pb_cancel_local")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add(1, "local-only"))
	require.Greater(t, pb.PendingBytes(), 0)

	require.NoError(t, pb.Cancel(ctx))
	require.Zero(t, pb.PendingBytes())

	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 0, result.Affected)
	require.Empty(t, loadBatchDMLRows(t, ctx, conn, table))
}

func TestTxPreparedBatchCancelDiscardsFlushedRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_txpb_cancel")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	pb, err := tx.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() { require.NoError(t, pb.Close(ctx)) }()

	require.NoError(t, pb.Add(1, "first"))
	require.NoError(t, pb.Add(2, "second"))
	require.NoError(t, pb.Flush(ctx))

	require.NoError(t, pb.Cancel(ctx))

	// After cancel within tx, a new row can be added and executed.
	require.NoError(t, pb.Add(10, "post-cancel"))
	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Affected)

	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 10, Note: "post-cancel"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestTxPrepareBatchReturningRejectDoesNotAbortExplicitTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	table := batchTestTableName(t, "fbx_txpb_returning")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50))")
	require.NoError(t, err)

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	_, err = tx.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?) returning id")
	require.ErrorContains(t, err, "batch supports only insert, update, and delete statements without result sets")

	_, err = tx.Exec(ctx, "insert into "+table+" (id, note) values (?, ?)", 1, "ok")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	require.Equal(t, []batchDMLRow{
		{ID: 1, Note: "ok"},
	}, loadBatchDMLRows(t, ctx, conn, table))
}

func TestPreparedBatchAutocommitRollsBackOnRowError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	conn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)

	checkConn := mustConnectString(t, defaultConnTestRunner.CreateConfig(ctx, t).ConnString())
	defer closeConn(t, checkConn)

	table := batchTestTableName(t, "fbx_pb_partial")

	_, err := conn.Exec(ctx, "recreate table "+table+" (id integer not null primary key, note varchar(50) not null)")
	require.NoError(t, err)

	pb, err := conn.PrepareBatch(ctx, "insert into "+table+" (id, note) values (?, ?)")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, pb.Close(ctx))
	}()

	require.NoError(t, pb.Add(1, "one"))
	require.NoError(t, pb.Add(2, nil))
	require.NoError(t, pb.Add(3, "skipped after error"))

	_, err = pb.Exec(ctx)

	var batchErr *fbx.BatchExecutionError
	require.ErrorAs(t, err, &batchErr)

	require.Empty(t, loadBatchDMLRows(t, ctx, checkConn, table),
		"valid first row must not be committed when a later row fails")
	result, err := pb.Exec(ctx)
	require.NoError(t, err)
	require.Zero(t, result.Affected, "a completion must consume skipped rows too")
	require.NoError(t, pb.Add(4, "after error"))
	result, err = pb.Exec(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Affected)
	require.Equal(t, []batchDMLRow{{ID: 4, Note: "after error"}}, loadBatchDMLRows(t, ctx, checkConn, table))
}

func TestPreparedBatchCanceledWhileLockedWithCancelRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	config := defaultConnTestRunner.CreateConfig(ctx, t)
	config.BuildContextWatcherHandler = func(c *fbconn.FbConn) ctxwatch.Handler {
		return &fbconn.CancelRequestContextWatcherHandler{Conn: c}
	}
	conn := mustConnect(t, config)
	defer closeConn(t, conn)
	skipIfBatchUnsupported(ctx, t, conn)
	locker := mustConnectString(t, config.ConnString())
	defer closeConn(t, locker)
	table := batchTestTableName(t, "fbx_pb_cancel")
	_, err := locker.Exec(ctx, "recreate table "+table+" (id integer primary key, v integer)")
	require.NoError(t, err)
	defer func() {
		closeConn(t, conn)
		require.NoError(t, locker.DeallocateAll(context.Background()))
		mustExec(t, locker, "drop table "+table)
	}()
	for _, id := range []int{1, 2} {
		_, err = locker.Exec(ctx, "insert into "+table+" values (?, 0)", id)
		require.NoError(t, err)
	}
	tx, err := locker.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, "update "+table+" set v = 99 where id = 2")
	require.NoError(t, err)
	pb, err := conn.PrepareBatch(ctx, "update "+table+" set v = ? where id = ?")
	require.NoError(t, err)
	defer func() { _ = pb.Close(context.Background()) }()
	require.NoError(t, pb.Add(10, 1))
	require.NoError(t, pb.Add(20, 2))
	requestCtx, cancelRequest := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelRequest()

	result, err := pb.Exec(requestCtx)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, fbconn.SafeToRetry(err))
	var batchErr *fbx.BatchExecutionError
	require.ErrorAs(t, err, &batchErr)
	require.EqualValues(t, 1, result.Affected)
	require.True(t, conn.IsClosed(), "the canceled batch cannot finish its implicit transaction")
	require.NoError(t, tx.Rollback(ctx))
	// A second attachment can take the row lock and sees the original value.
	updated, err := locker.Exec(ctx, "update "+table+" set v = 30 where id = 1 and v = 0")
	require.NoError(t, err)
	require.EqualValues(t, 1, updated.RowsAffected())
}
