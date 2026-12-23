package fbx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dropTestTable(t testing.TB, conn *Conn, table string) {
	t.Helper()
	// The operation under test may have timed out and closed its connection.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if conn.IsClosed() {
		fresh, err := ConnectConfig(ctx, conn.Config())
		require.NoError(t, err)
		defer func() { _ = fresh.Close(ctx) }()
		conn = fresh
	}
	_, err := conn.Exec(ctx, "drop table "+table)
	assert.NoError(t, err)
}

// Fail the next protocol operation after a successful implicit commit. The
// failure happens before cleanup can send anything, but the INSERT is committed.
type cleanupFailureHandler struct {
	*fbconn.DeadlineContextWatcherHandler
	conn           *fbconn.FbConn
	armed          bool
	sawTransaction bool
	fired          bool
}

func (h *cleanupFailureHandler) HandleBeforeRequest() error {
	if !h.armed || h.fired {
		return nil
	}
	if h.conn.ActiveTx() {
		h.sawTransaction = true
		return nil
	}
	if !h.sawTransaction {
		return nil
	}
	h.fired = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = h.conn.Close(ctx)
	// This returns the actual retryable conn-lock error without touching the
	// socket. It models cleanup failing before its own command is sent.
	return h.conn.Ping(context.Background())
}

func TestExecCleanupFailureDoesNotAuthorizeRetry(t *testing.T) {
	testCommittedOperationCleanup(t, false)
}

type cancelAfterNetworkFailure struct {
	*fbconn.DeadlineContextWatcherHandler
	conn   *fbconn.FbConn
	cancel context.CancelFunc
}

func (*cancelAfterNetworkFailure) HandleWatch(context.Context) {}

func (h *cancelAfterNetworkFailure) HandleUnwatch() {
	if h.conn.IsClosed() {
		h.cancel()
	}
}

func TestBatchInsertNetworkTimeoutBeforeCleanupCancel(t *testing.T) {
	cfg := mustParseConfig(t, os.Getenv("FBX_TEST_DATABASE"))
	observer := mustConnect(t, cfg)
	t.Cleanup(func() { _ = observer.Close(context.Background()) })
	skipIfBatchUnsupported(t.Context(), t, observer)
	table := createBatchInsertTestTable(t, observer)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg.BuildContextWatcherHandler = func(c *fbconn.FbConn) ctxwatch.Handler {
		return &cancelAfterNetworkFailure{&fbconn.DeadlineContextWatcherHandler{Conn: c.Conn()}, c, cancel}
	}
	conn := mustConnect(t, cfg)
	defer func() { _ = conn.Close(t.Context()) }()
	source := BatchInsertSlice(1, func(int) ([]any, error) {
		return []any{1}, conn.FbConn().Conn().SetWriteDeadline(time.Now())
	})
	_, err := conn.BatchInsert(ctx, Identifier{table}, []string{"ID"}, source)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NotErrorIs(t, err, context.Canceled)
	require.True(t, fbconn.Timeout(err))
	require.False(t, fbconn.SafeToRetry(err))
}

func TestQueryCleanupFailureDoesNotAuthorizeRetry(t *testing.T) {
	testCommittedOperationCleanup(t, true)
}

func testCommittedOperationCleanup(t *testing.T, query bool) {
	t.Helper()
	url := os.Getenv("FBX_TEST_DATABASE")
	if url == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	config, err := ParseConfig(url)
	require.NoError(t, err)
	config.Autocommit = true
	config.DefaultQueryExecMode = QueryExecModeExec
	admin, err := ConnectConfig(ctx, config)
	require.NoError(t, err)
	defer func() { _ = admin.Close(context.Background()) }()
	table := fmt.Sprintf("fbx_rev_%d", time.Now().UnixNano()%1000000000000)
	_, err = admin.Exec(ctx, "create table "+table+" (id integer)")
	require.NoError(t, err)
	defer dropTestTable(t, admin, table)
	var handler *cleanupFailureHandler
	config.BuildContextWatcherHandler = func(conn *fbconn.FbConn) ctxwatch.Handler {
		handler = &cleanupFailureHandler{
			DeadlineContextWatcherHandler: &fbconn.DeadlineContextWatcherHandler{Conn: conn.Conn()},
			conn:                          conn,
		}
		return handler
	}
	conn, err := ConnectConfig(ctx, config)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	handler.armed = true
	if query {
		rows, queryErr := conn.Query(ctx, "insert into "+table+" (id) values (1) returning id")
		require.NoError(t, queryErr)
		require.True(t, rows.Next())
		var id int
		require.NoError(t, rows.Scan(&id))
		require.Equal(t, 1, id)
		rows.Close()
		err = rows.Err()
	} else {
		_, err = conn.Exec(ctx, "insert into "+table+" (id) values (1)")
	}
	require.Error(t, err)
	require.True(t, handler.fired, "the injected failure must occur after the transaction ended")
	assert.False(t, fbconn.SafeToRetry(err), "cleanup's retryable error must not authorize another INSERT")
	assert.True(t, conn.IsClosed())
	var count int
	require.NoError(t, admin.QueryRow(ctx, "select cast(count(*) as integer) from "+table).Scan(&count))
	assert.Equal(t, 1, count, "the INSERT was committed before cleanup failed")
	t.Logf("committed rows=%d; retry=%t; error=%v", count, fbconn.SafeToRetry(err), err)
}

func TestCanceledRowsCloseDoesNotCommitReturningInsert(t *testing.T) {
	dsn := os.Getenv("FBX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	config := mustParseConfig(t, dsn)
	config.Autocommit = true
	config.DefaultQueryExecMode = QueryExecModeExec
	observer := mustConnect(t, config)
	defer func() { _ = observer.Close(ctx) }()
	table := fmt.Sprintf("FBX_CANCEL_%x", time.Now().UnixNano())
	_, err := observer.Exec(ctx, "create table "+table+" (id integer primary key)")
	require.NoError(t, err)
	defer dropTestTable(t, observer, table)

	// Let Close finish receiving the affected-row count even after cancel.
	// This exercises cancellation at the subsequent implicit commit.
	config = config.Copy()
	config.BuildContextWatcherHandler = func(conn *fbconn.FbConn) ctxwatch.Handler {
		return &fbconn.DeadlineContextWatcherHandler{Conn: conn.Conn(), DeadlineDelay: 5 * time.Second}
	}
	conn := mustConnect(t, config)
	defer func() { _ = conn.Close(ctx) }()
	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := conn.Query(queryCtx, "insert into "+table+" (id) values (1) returning id")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var id int
	require.NoError(t, rows.Scan(&id))
	require.Equal(t, 1, id)

	cancel()
	rows.Close()
	assert.ErrorIs(t, rows.Err(), context.Canceled)
	assert.False(t, fbconn.SafeToRetry(rows.Err()))
	assert.True(t, conn.IsClosed())

	// Inserting the same key proves that Firebird rolled back the first INSERT.
	_, err = observer.Exec(ctx, "insert into "+table+" (id) values (1)")
	require.NoError(t, err)
}

func TestBeginFuncCanceledCommitDoesNotAuthorizeCallbackRetry(t *testing.T) {
	if os.Getenv("FBX_TEST_DATABASE") == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	config, err := ParseConfig(os.Getenv("FBX_TEST_DATABASE"))
	require.NoError(t, err)
	config.Autocommit = true
	config.DefaultQueryExecMode = QueryExecModeExec
	conn, err := ConnectConfig(ctx, config)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	table := fmt.Sprintf("fbx_rev_%d", time.Now().UnixNano()%1000000000000)
	_, err = conn.Exec(ctx, "create table "+table+" (id integer)")
	require.NoError(t, err)
	defer dropTestTable(t, conn, table)
	callCtx, stop := context.WithCancel(ctx)
	defer stop()
	err = BeginFunc(callCtx, conn, func(tx Tx) error {
		_, execErr := tx.Exec(callCtx, "insert into "+table+" (id) values (1)")
		if execErr == nil {
			stop()
		}
		return execErr
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, fbconn.SafeToRetry(err), "commit's pre-send error cannot authorize another callback")
	require.False(t, conn.IsClosed(), "rollback uses its own context after the call is canceled")
	require.False(t, conn.FbConn().ActiveTx())
	_, err = conn.Exec(ctx, "insert into "+table+" (id) values (2)")
	require.NoError(t, err)
	var previousRows, nextRows int
	require.NoError(t, conn.QueryRow(ctx, "select cast(count(*) as integer) from "+table+" where id=1").Scan(&previousRows))
	require.NoError(t, conn.QueryRow(ctx, "select cast(count(*) as integer) from "+table+" where id=2").Scan(&nextRows))
	assert.Zero(t, previousRows)
	assert.Equal(t, 1, nextRows)
}

type cleanupTraceFunc func([]byte)

func (f cleanupTraceFunc) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

// Forward three bytes of the selected packet to Firebird. Its remaining bytes
// block on a net.Pipe that observes the same socket deadline as the real connection.
type partialStatementWrite struct {
	net.Conn
	pipe      net.Conn
	onPartial func()
	holdNext  bool
}

func (c *partialStatementWrite) SetDeadline(d time.Time) error {
	if err := c.pipe.SetWriteDeadline(d); err != nil {
		return err
	}
	return c.Conn.SetDeadline(d)
}

func (c *partialStatementWrite) Write(p []byte) (int, error) {
	if !c.holdNext {
		return c.Conn.Write(p)
	}
	c.holdNext = false
	n, err := c.Conn.Write(p[:3])
	if err != nil {
		return n, err
	}
	c.onPartial()
	blocked, err := c.pipe.Write(p[n:])
	return n + blocked, err
}

func connectWithPartialStatementWrite(t *testing.T, config *ConnConfig) (*Conn, *partialStatementWrite) {
	t.Helper()
	pipe, peer := net.Pipe()
	t.Cleanup(func() {
		_ = pipe.Close()
		_ = peer.Close()
	})
	wire := &partialStatementWrite{pipe: pipe}
	cfg := config.Copy()
	cfg.WireCompression = false
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		wire.Conn = raw
		return wire, nil
	}
	return mustConnect(t, cfg), wire
}

func TestExecBlobReaderErrorDuringCancelBlob(t *testing.T) {
	dsn := os.Getenv("FBX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	config := mustParseConfig(t, dsn)
	config.DefaultQueryExecMode = QueryExecModeCacheStatement
	conn, wire := connectWithPartialStatementWrite(t, config)
	defer func() { _ = conn.Close(t.Context()) }()

	// No automatic rollback or statement cleanup can add the cancellation error.
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := conn.FbConn().Client()
	client.Trace(cleanupTraceFunc(func(p []byte) {
		if strings.HasPrefix(string(p), "C\tCancelBlob") {
			wire.holdNext = true
		}
	}), fbproto.TracerOptions{SuppressTimestamps: true})
	defer client.Untrace()
	var guard *time.Timer
	wire.onPartial = func() {
		cancel()
		guard = time.AfterFunc(4*time.Second, func() { _ = wire.pipe.Close() })
	}

	readErr := errors.New("cannot read BLOB source")
	const sql = "select octet_length(cast(? as blob sub_type binary)) from rdb$database"
	_, err = tx.Exec(ctx, sql, iotest.ErrReader(readErr))
	require.NotNil(t, guard, "CancelBlob must reach the socket")
	require.True(t, guard.Stop(), "Exec kept waiting for CancelBlob after cancellation")
	require.ErrorIs(t, err, readErr)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, fbconn.Timeout(err))
	require.False(t, fbconn.SafeToRetry(err))
	require.True(t, conn.IsClosed())
}

func TestPrepareArrayHelperCleanupFailure(t *testing.T) {
	dsn := os.Getenv("FBX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	config := mustParseConfig(t, dsn)
	for _, tc := range []struct {
		name        string
		freeNumber  int
		socketError bool
	}{
		{name: "cancel while freeing element metadata", freeNumber: 1},
		{name: "cancel while freeing dimensions", freeNumber: 2},
		{name: "broken transport while freeing dimensions", freeNumber: 2, socketError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn, wire := connectWithPartialStatementWrite(t, config)
			defer func() { _ = conn.Close(t.Context()) }()

			var frees int
			client := conn.FbConn().Client()
			client.Trace(cleanupTraceFunc(func(p []byte) {
				if string(p) == "C\tFreeStatement\n" {
					frees++
					wire.holdNext = frees == tc.freeNumber
				}
			}), fbproto.TracerOptions{SuppressTimestamps: true})
			defer client.Untrace()
			var guard *time.Timer
			wire.onPartial = func() {
				if tc.socketError {
					_ = wire.pipe.Close()
					return
				}
				cancel()
				guard = time.AfterFunc(4*time.Second, func() { _ = wire.pipe.Close() })
			}

			stmt, err := conn.FbConn().Prepare(ctx, "select language_req from job")
			if tc.socketError {
				require.ErrorIs(t, err, io.ErrClosedPipe)
			} else {
				require.NotNil(t, guard)
				require.True(t, guard.Stop(), "Prepare kept waiting for FreeStatement after cancellation")
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Nil(t, stmt)
			require.True(t, conn.IsClosed())
			require.Equal(t, tc.freeNumber, frees)
		})
	}
}

func TestPrepareArrayCanceledBeforeFreeingMetadata(t *testing.T) {
	dsn := os.Getenv("FBX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	conn := mustConnect(t, mustParseConfig(t, dsn))
	defer func() { _ = conn.Close(t.Context()) }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var awaitingInfo, canceled, freeSent bool
	client := conn.FbConn().Client()
	client.Trace(cleanupTraceFunc(func(p []byte) {
		line := string(p)
		switch {
		case strings.HasPrefix(line, "C\tInfoSQL ") && strings.Contains(line, "maxBuf=64 lenItems=1"):
			awaitingInfo = true
		case awaitingInfo && strings.HasPrefix(line, "S\tResponse failure=false"):
			awaitingInfo = false
			canceled = true
			cancel()
		case line == "C\tFreeStatement\n":
			freeSent = true
		}
	}), fbproto.TracerOptions{SuppressTimestamps: true})
	defer client.Untrace()

	stmt, err := conn.FbConn().Prepare(ctx, "select language_req from job")
	require.True(t, canceled)
	require.False(t, freeSent)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, stmt)
	require.True(t, conn.IsClosed())
}

func TestExecCanceledWhileFreeingTemporaryStatement(t *testing.T) {
	dsn := os.Getenv("FBX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	config := mustParseConfig(t, dsn)
	config.Autocommit = true
	config.DefaultQueryExecMode = QueryExecModeExec
	observer := mustConnect(t, config)
	defer func() { _ = observer.Close(ctx) }()
	table := fmt.Sprintf("FBX_DROP_%x", time.Now().UnixNano())
	_, err := observer.Exec(ctx, "create table "+table+" (id integer primary key)")
	require.NoError(t, err)
	defer dropTestTable(t, observer, table)
	insert := "insert into " + table + " (id) values (?)"

	for _, tc := range []struct {
		name       string
		id         byte
		explicit   bool
		execParams bool
		batch      bool
	}{
		{name: "Conn.Exec", id: 1},
		{name: "Tx.Exec", id: 3, explicit: true},
		{name: "FbConn.ExecParams", id: 4, execParams: true},
		{name: "Conn.Exec_BatchRows", id: 5, batch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, wire := connectWithPartialStatementWrite(t, config)
			defer func() { _ = conn.Close(ctx) }()
			if tc.batch {
				skipIfBatchUnsupported(ctx, t, conn)
			}
			exec := conn.Exec
			if tc.explicit {
				tx, err := conn.Begin(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				_, err = tx.Exec(ctx, insert, 2)
				require.NoError(t, err)
				exec = tx.Exec
			}
			var commits int
			conn.FbConn().Client().Trace(cleanupTraceFunc(func(p []byte) {
				switch string(p) {
				case "C\tFreeStatement\n":
					wire.holdNext = true
				case "C\tCommit\n":
					commits++
				}
			}), fbproto.TracerOptions{SuppressTimestamps: true})

			var reqCtx context.Context
			var cancel context.CancelFunc
			wantErr := context.Canceled
			if tc.explicit {
				wantErr = context.DeadlineExceeded
				reqCtx, cancel = context.WithTimeout(ctx, 2*time.Second)
			} else {
				reqCtx, cancel = context.WithCancel(ctx)
			}
			defer cancel()
			var release *time.Timer
			wire.onPartial = func() {
				require.NoError(t, reqCtx.Err(), "FreeStatement must start while the request is live")
				if !tc.explicit {
					cancel()
				}
				// Bound a broken implementation that keeps waiting for the peer.
				release = time.AfterFunc(4*time.Second, func() { _ = wire.pipe.Close() })
			}
			var err error
			switch {
			case tc.execParams:
				// INTEGER parameters are already encoded at the FbConn API.
				_, err = conn.FbConn().ExecParams(reqCtx, insert, [][]byte{{0, 0, 0, tc.id}}).Close()
			case tc.batch:
				_, err = exec(reqCtx, insert, BatchRows{{int(tc.id)}})
			default:
				_, err = exec(reqCtx, insert, int(tc.id))
			}
			require.NotNil(t, release, "FreeStatement must reach the socket")
			require.True(t, release.Stop(), "Exec kept waiting for the remainder of FreeStatement")
			require.ErrorIs(t, err, wantErr)
			require.False(t, fbconn.SafeToRetry(err))
			require.True(t, conn.IsClosed())
			if tc.explicit {
				_, err = observer.Exec(ctx, insert, 2)
				require.NoError(t, err)
			}
			if tc.explicit || tc.execParams {
				// An owned ResultReader frees its statement before autocommit.
				require.Zero(t, commits)
				_, err = observer.Exec(ctx, insert, int(tc.id))
				require.NoError(t, err)
			} else {
				require.Equal(t, 1, commits)
				var count int
				require.NoError(t, observer.QueryRow(ctx, "select cast(count(*) as int) from "+table+" where id=?", int(tc.id)).Scan(&count))
				require.Equal(t, 1, count)
			}
		})
	}
}
