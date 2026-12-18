package fbx_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/firebirdsql/fbx"
	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTransactionSuccessfulCommit(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	//create temporary table foo(
	createSql := `
    recreate table ` + t.Name() + `(
      id integer,
      unique (id)
    );
  `

	if _, err := conn.Exec(context.Background(), createSql); err != nil {
		t.Fatalf("Failed to create table: %v", err)
	}

	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatalf("conn.Begin failed: %v", err)
	}

	_, err = tx.Exec(context.Background(), "insert into "+t.Name()+" (id) values (1)")
	if err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	err = tx.Commit(context.Background())
	if err != nil {
		t.Fatalf("tx.Commit failed: %v", err)
	}

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	if err != nil {
		t.Fatalf("QueryRow Scan failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("Did not receive correct number of rows: %v", n)
	}
}

// Original test TestTxCommitWhenTxBroken. Firebird do not broke transaction after unsuccessful query
func TestTxCommitAfterQueryError(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)
	createSql := `
    recreate table ` + t.Name() + `(
      id integer,
      unique (id)
    );
  `

	if _, err := conn.Exec(context.Background(), createSql); err != nil {
		t.Fatalf("Failed to create table: %v", err)
	}

	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatalf("conn.Begin failed: %v", err)
	}

	if _, err := tx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (1)"); err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	if _, err := tx.Exec(context.Background(), "syntax error"); err == nil {
		t.Fatal("Unexpected success")
	}

	err = tx.Commit(context.Background())
	assert.NoError(t, err)
	//if err != fbx.ErrTxCommitRollback {
	//	t.Fatalf("Expected error %v, got %v", fbx.ErrTxCommitRollback, err)
	//}

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	if err != nil {
		t.Fatalf("QueryRow Scan failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("Did not receive correct number of rows: %v", n)
	}
}

func TestTxCommitWhenDeferredConstraintFailure(t *testing.T) {
	t.Skipf("not supported by server")
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	createSql := `
    recreate table  ` + t.Name() + ` (
      id integer,
      unique (id) initially deferred
    );
  `

	if _, err := conn.Exec(context.Background(), createSql); err != nil {
		t.Fatalf("Failed to create table: %v", err)
	}

	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatalf("conn.Begin failed: %v", err)
	}

	if _, err := tx.Exec(context.Background(), "insert into  "+t.Name()+" (id) values (1)"); err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	if _, err := tx.Exec(context.Background(), "insert into "+t.Name()+" (id) values (1)"); err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	err = tx.Commit(context.Background())
	if fbErr, ok := err.(*fbconn.FbError); !ok || fbErr.Code != "23505" {
		t.Fatalf("Expected unique constraint violation 23505, got %#v", err)
	}

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	if err != nil {
		t.Fatalf("QueryRow Scan failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("Did not receive correct number of rows: %v", n)
	}
}

func TestTxCommitSerializationFailure(t *testing.T) {
	t.Skip("transaction will wait indefinitely")
	//t.Parallel()

	c1 := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, c1)

	c2 := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, c2)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := c1.Exec(ctx, `recreate table `+t.Name()+`(num integer)`)
	if err != nil {
		t.Fatalf("Unable to create temporary table: %v", err)
	}
	defer func() {
		_, _ = c1.Exec(ctx, `drop table `+t.Name())
	}()

	tx1, err := c1.BeginTx(ctx, fbx.TxOptions{IsoLevel: fbx.Serializable})
	if err != nil {
		t.Fatalf("Begin failed: %v", err)
	}
	defer func() {
		_ = tx1.Rollback(ctx)
	}()

	tx2, err := c2.BeginTx(ctx, fbx.TxOptions{IsoLevel: fbx.Serializable})
	if err != nil {
		t.Fatalf("Begin failed: %v", err)
	}
	defer func() {
		_ = tx2.Rollback(ctx)
	}()

	_, err = tx1.Exec(ctx, `insert into `+t.Name()+`(num) select cast(sum(num) as int) from `+t.Name())
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}

	_, err = tx2.Exec(ctx, `insert into `+t.Name()+`(num) select cast(sum(num) as int) from `+t.Name())
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}

	err = tx1.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	err = tx2.Commit(ctx)
	if fbErr, ok := err.(*fbconn.FbError); !ok || fbErr.Code != "40001" {
		t.Fatalf("Expected serialization error 40001, got %#v", err)
	}

	ensureConnValid(t, c1)
	ensureConnValid(t, c2)
}

func TestTransactionSuccessfulRollback(t *testing.T) {
	//t.Parallel()

	ctx := context.Background()
	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	createSql := `
	    recreate table ` + "tx_success_rollback_test" + `(
	      id integer,
	      unique (id)
	    );
	  `

	if _, err := conn.Exec(ctx, createSql); err != nil {
		t.Fatalf("Failed to create table: %v", err)
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("conn.Begin failed: %v", err)
	}

	_, err = tx.Exec(ctx, "insert into "+"tx_success_rollback_test"+"(id) values (1)")
	if err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	err = tx.Rollback(ctx)
	if err != nil {
		t.Fatalf("tx.Rollback failed: %v", err)
	}

	var n int64
	err = conn.QueryRow(ctx, "select count(*) from "+"tx_success_rollback_test").Scan(&n)
	if err != nil {
		t.Fatalf("QueryRow Scan failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("Did not receive correct number of rows: %v", n)
	}
}

func TestTransactionRollbackFailsClosesConnection(t *testing.T) {
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	ctx, cancel := context.WithCancel(context.Background())

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)

	cancel()

	err = tx.Rollback(ctx)
	require.Error(t, err)

	require.True(t, conn.IsClosed())
}

func TestBeginIsoLevels(t *testing.T) {
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	serverMajorVersion := getServerMajorVersionForConn(context.Background(), t, conn)
	readCommittedIsoLevel := 4
	if serverMajorVersion <= 3 {
		readCommittedIsoLevel = 2
	}

	isoLevels := []fbx.TxIsoLevel{fbx.Serializable, fbx.RepeatableRead, fbx.ReadCommitted}
	for _, iso := range isoLevels {
		tx, err := conn.BeginTx(context.Background(), fbx.TxOptions{IsoLevel: iso})
		if err != nil {
			t.Fatalf("conn.Begin failed: %v", err)
		}

		var level int
		err = tx.QueryRow(context.Background(), "select mon$isolation_mode from mon$transactions where mon$transaction_id = current_transaction").Scan(&level)
		assert.NoError(t, err)

		levels := map[fbx.TxIsoLevel]int{
			fbx.Serializable:   0,
			fbx.RepeatableRead: 1,
			fbx.ReadCommitted:  readCommittedIsoLevel,
		}

		if level != levels[iso] {
			t.Errorf("Expected to be in isolation level %v but was %v", levels[iso], level)
		}

		err = tx.Rollback(context.Background())
		if err != nil {
			t.Fatalf("tx.Rollback failed: %v", err)
		}
	}
}

func TestBeginFunc(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	createSql := `
    recreate table ` + t.Name() + `(
      id integer,
      unique (id)
    );
  `

	_, err := conn.Exec(context.Background(), createSql)
	require.NoError(t, err)

	err = fbx.BeginFunc(context.Background(), conn, func(tx fbx.Tx) error {
		_, err := tx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (1)")
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

func TestBeginFuncRollbackOnError(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	createSql := `
    recreate table ` + t.Name() + `(
      id integer,
      unique (id)
    );
  `

	_, err := conn.Exec(context.Background(), createSql)
	require.NoError(t, err)

	err = fbx.BeginFunc(context.Background(), conn, func(tx fbx.Tx) error {
		_, err := tx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (1)")
		require.NoError(t, err)
		return errors.New("some error")
	})
	require.EqualError(t, err, "some error")

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	require.NoError(t, err)
	require.EqualValues(t, 0, n)
}

func TestBeginReadOnly(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	tx, err := conn.BeginTx(context.Background(), fbx.TxOptions{AccessMode: fbx.ReadOnly})
	if err != nil {
		t.Fatalf("conn.Begin failed: %v", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	_, err = conn.Exec(context.Background(), "recreate table "+t.Name()+"(id int primary key)")
	if fbErr, ok := err.(*fbconn.FbError); !ok || fbErr.Code != "25006" {
		t.Errorf("Expected error SQLSTATE 25006, but got %#v", err)
	}
}

func TestBeginLockTimeout(t *testing.T) {
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	tx, err := conn.BeginTx(context.Background(), fbx.TxOptions{LockTimeout: 7 * time.Second})
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var lockTimeout int
	err = tx.QueryRow(
		context.Background(),
		"select mon$lock_timeout from mon$transactions where mon$transaction_id = current_transaction",
	).Scan(&lockTimeout)
	require.NoError(t, err)
	require.Equal(t, 7, lockTimeout)
}

func TestBeginLockTimeoutPreservesDefaultTxMode(t *testing.T) {
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	defaultTx, err := conn.BeginTx(context.Background(), fbx.TxOptions{})
	require.NoError(t, err)
	defer func() {
		_ = defaultTx.Rollback(context.Background())
	}()

	var defaultIso int
	var defaultReadOnly int
	err = defaultTx.QueryRow(
		context.Background(),
		"select mon$isolation_mode, mon$read_only from mon$transactions where mon$transaction_id = current_transaction",
	).Scan(&defaultIso, &defaultReadOnly)
	require.NoError(t, err)

	require.NoError(t, defaultTx.Rollback(context.Background()))

	tx, err := conn.BeginTx(context.Background(), fbx.TxOptions{LockTimeout: 7 * time.Second})
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var iso int
	var readOnly int
	var lockTimeout int
	err = tx.QueryRow(
		context.Background(),
		"select mon$isolation_mode, mon$read_only, mon$lock_timeout from mon$transactions where mon$transaction_id = current_transaction",
	).Scan(&iso, &readOnly, &lockTimeout)
	require.NoError(t, err)

	require.Equal(t, defaultIso, iso, "lock timeout only must not force isolation mode")
	require.Equal(t, defaultReadOnly, readOnly, "lock timeout only must not force access mode")
	require.Equal(t, 7, lockTimeout)
}

func TestBeginCustomTPB(t *testing.T) {
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	customTPB := fbproto.NewTPBWriterV3()
	customTPB.PutTag(fbproto.Isc_tpb_read)
	customTPB.PutTag(fbproto.Isc_tpb_concurrency)
	customTPB.PutTag(fbproto.Isc_tpb_wait)
	customTPB.PutInt32(fbproto.Isc_tpb_lock_timeout, 11)

	tx, err := conn.BeginTxTPB(context.Background(), customTPB.Bytes())
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var iso int
	var readOnly int
	var lockTimeout int
	err = tx.QueryRow(
		context.Background(),
		"select mon$isolation_mode, mon$read_only, mon$lock_timeout from mon$transactions where mon$transaction_id = current_transaction",
	).Scan(&iso, &readOnly, &lockTimeout)
	require.NoError(t, err)
	require.Equal(t, 1, iso)
	require.Equal(t, 1, readOnly)
	require.Equal(t, 11, lockTimeout)
}

func TestBeginInvalidTPBKeepsConnectionOpen(t *testing.T) {
	t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	_, err := conn.BeginTxTPB(context.Background(), []byte{fbproto.Isc_tpb_version3, 0xff})
	require.Error(t, err)

	var fbErr *fbconn.FbError
	require.ErrorAs(t, err, &fbErr)
	require.False(t, fbconn.IsConnectionFatal(fbErr))
	require.False(t, conn.IsClosed())
	require.NoError(t, conn.Ping(context.Background()))
}

func TestTxNestedTransactionCommit(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	createSql := `
    recreate table ` + t.Name() + `(
      id integer,
      unique (id)
    );
  `

	if _, err := conn.Exec(context.Background(), createSql); err != nil {
		t.Fatalf("Failed to create table: %v", err)
	}

	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	_, err = tx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (1)")
	if err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	nestedTx, err := tx.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	_, err = nestedTx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (2)")
	if err != nil {
		t.Fatalf("nestedTx.Exec failed: %v", err)
	}

	doubleNestedTx, err := nestedTx.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	_, err = doubleNestedTx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (3)")
	if err != nil {
		t.Fatalf("doubleNestedTx.Exec failed: %v", err)
	}

	err = doubleNestedTx.Commit(context.Background())
	if err != nil {
		t.Fatalf("doubleNestedTx.Commit failed: %v", err)
	}

	err = nestedTx.Commit(context.Background())
	if err != nil {
		t.Fatalf("nestedTx.Commit failed: %v", err)
	}

	err = tx.Commit(context.Background())
	if err != nil {
		t.Fatalf("tx.Commit failed: %v", err)
	}

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	if err != nil {
		t.Fatalf("QueryRow Scan failed: %v", err)
	}
	if n != 3 {
		t.Fatalf("Did not receive correct number of rows: %v", n)
	}
}

func TestTxNestedTransactionRollback(t *testing.T) {
	//t.Parallel()

	conn := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, conn)

	createSql := `
    recreate table ` + t.Name() + `(
      id integer,
      unique (id)
    );
  `

	if _, err := conn.Exec(context.Background(), createSql); err != nil {
		t.Fatalf("Failed to create table: %v", err)
	}

	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	_, err = tx.Exec(context.Background(), "insert into  "+t.Name()+"(id) values (1)")
	if err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	nestedTx, err := tx.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	_, err = nestedTx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (2)")
	if err != nil {
		t.Fatalf("nestedTx.Exec failed: %v", err)
	}

	err = nestedTx.Rollback(context.Background())
	if err != nil {
		t.Fatalf("nestedTx.Rollback failed: %v", err)
	}

	_, err = tx.Exec(context.Background(), "insert into "+t.Name()+"(id) values (3)")
	if err != nil {
		t.Fatalf("tx.Exec failed: %v", err)
	}

	err = tx.Commit(context.Background())
	if err != nil {
		t.Fatalf("tx.Commit failed: %v", err)
	}

	var n int64
	err = conn.QueryRow(context.Background(), "select count(*) from "+t.Name()).Scan(&n)
	if err != nil {
		t.Fatalf("QueryRow Scan failed: %v", err)
	}
	if n != 2 {
		t.Fatalf("Did not receive correct number of rows: %v", n)
	}
}

func TestTxBeginFuncNestedTransactionCommit(t *testing.T) {
	//t.Parallel()

	db := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, db)
	ctx := context.Background()

	createSql := `
	    recreate table tx_beginfunc_nested_commit_test (
	      id integer,
	      unique (id)
	    );
	  `

	_, err := db.Exec(ctx, createSql)
	require.NoError(t, err)

	err = fbx.BeginFunc(ctx, db, func(db fbx.Tx) error {
		_, err := db.Exec(ctx, "insert into tx_beginfunc_nested_commit_test (id) values (1)")
		require.NoError(t, err)

		err = fbx.BeginFunc(ctx, db, func(db fbx.Tx) error {
			_, err := db.Exec(ctx, "insert into tx_beginfunc_nested_commit_test (id) values (2)")
			require.NoError(t, err)

			err = fbx.BeginFunc(ctx, db, func(db fbx.Tx) error {
				_, err := db.Exec(ctx, "insert into tx_beginfunc_nested_commit_test (id) values (3)")
				require.NoError(t, err)
				return nil
			})
			require.NoError(t, err)

			return nil
		})
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	var n int64
	err = db.QueryRow(ctx, "select count(*) from tx_beginfunc_nested_commit_test").Scan(&n)
	require.NoError(t, err)
	require.EqualValues(t, 3, n)
}

func TestTxBeginFuncNestedTransactionRollback(t *testing.T) {
	//t.Parallel()

	db := mustConnectString(t, os.Getenv("FBX_TEST_DATABASE"))
	defer closeConn(t, db)
	ctx := context.Background()

	createSql := `
	    recreate table tx_beginfunc_nested_rb_test (
	      id integer,
	      unique (id)
	    );
	  `

	_, err := db.Exec(ctx, createSql)
	require.NoError(t, err)

	err = fbx.BeginFunc(ctx, db, func(db fbx.Tx) error {
		_, err := db.Exec(ctx, "insert into tx_beginfunc_nested_rb_test (id) values (1)")
		require.NoError(t, err)

		err = fbx.BeginFunc(ctx, db, func(db fbx.Tx) error {
			_, err := db.Exec(ctx, "insert into tx_beginfunc_nested_rb_test (id) values (2)")
			require.NoError(t, err)
			return errors.New("do a rollback")
		})
		require.EqualError(t, err, "do a rollback")

		_, err = db.Exec(ctx, "insert into tx_beginfunc_nested_rb_test (id) values (3)")
		require.NoError(t, err)

		return nil
	})
	require.NoError(t, err)

	var n int64
	err = db.QueryRow(ctx, "select count(*) from tx_beginfunc_nested_rb_test").Scan(&n)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
}

func TestPreparedTxExecInterruptsBlockedUpdate(t *testing.T) {
	dsn := os.Getenv("FBX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("FBX_TEST_DATABASE is not configured")
	}
	cfg := mustParseConfig(t, dsn)
	cfg.Autocommit = true
	cfg.DefaultQueryExecMode = fbx.QueryExecModeExec
	observer := mustConnect(t, cfg)
	defer closeConn(t, observer)
	locker := mustConnect(t, cfg)
	defer closeConn(t, locker)

	table := fmt.Sprintf("FBX_CTX_%x", time.Now().UnixNano())
	mustExec(t, observer, "create table "+table+" (id integer primary key, v integer not null)")
	defer mustExec(t, observer, "drop table "+table)
	mustExec(t, observer, "insert into "+table+" select 1, 0 from rdb$database union all select 2, 0 from rdb$database")

	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"cancel", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			lock, err := locker.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = lock.Rollback(ctx) }()
			_, err = lock.Exec(ctx, "update "+table+" set v=1 where id=2")
			require.NoError(t, err)

			conn := mustConnect(t, cfg)
			defer closeConn(t, conn)
			tx, err := conn.Begin(ctx)
			require.NoError(t, err)
			_, err = tx.Prepare(ctx, "increment", "update "+table+" set v=v+1 where id=?")
			require.NoError(t, err)

			canceled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = tx.Exec(canceled, "increment", 1)
			require.ErrorIs(t, err, context.Canceled)

			firstCtx, finishFirst := context.WithCancel(ctx)
			_, err = tx.Exec(firstCtx, "increment", 1)
			finishFirst()
			require.NoError(t, err)
			var value int
			require.NoError(t, tx.QueryRow(ctx, "select v from "+table+" where id=1").Scan(&value))
			require.Equal(t, 1, value)

			if tc.wantErr == context.Canceled {
				commandCtx, cancelCommand := context.WithCancel(ctx)
				observed := make(chan error, 1)
				go func() {
					err := waitForActiveTxCommand(commandCtx, observer, conn.FbConn().AttachmentID())
					cancelCommand()
					observed <- err
				}()
				_, err = tx.Exec(commandCtx, "increment", 2)
				cancelCommand()
				require.NoError(t, <-observed, "the server must be executing the UPDATE before cancel")
			} else {
				commandCtx, cancelCommand := context.WithTimeout(ctx, time.Second)
				_, err = tx.Exec(commandCtx, "increment", 2)
				cancelCommand()
			}
			require.ErrorIs(t, err, tc.wantErr)
			require.False(t, fbconn.SafeToRetry(err))
			require.True(t, conn.IsClosed(), "the second row is still locked")
			require.Error(t, tx.Commit(ctx))
			require.NoError(t, lock.Rollback(ctx))
			status, err := observer.Exec(ctx, "update "+table+" set v=v where id=1 and v=0")
			require.NoError(t, err)
			require.EqualValues(t, 1, status.RowsAffected())
		})
	}
}

func waitForActiveTxCommand(ctx context.Context, observer *fbx.Conn, attachmentID uint64) error {
	const sql = "select count(*) from mon$statements where mon$attachment_id=? and mon$state=1"
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var active int
		err := observer.QueryRow(ctx, sql, int64(attachmentID)).Scan(&active)
		if err != nil || active > 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
