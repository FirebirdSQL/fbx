// Package fbx is a driver and toolkit for working with Firebird / RedDatabase.
/*
fbx provides direct connection and transaction APIs, prepared statements, scanning,
and batching.

Establishing a Connection

The primary way of establishing a connection is with [Connect]:

	conn, err := fbx.Connect(context.Background(), os.Getenv("DATABASE_URL"))

The connection string can be in URL or key/value format. A config can also be
created with [ParseConfig] and then passed to [ConnectConfig].

# Batching

fbx exposes Firebird native batch DML for INSERT, UPDATE, and DELETE statements
with parameters and without result sets. Blob and array parameters are rejected
by the batch API.

Pass one [BatchRows] argument to [Conn.Exec] or [Tx.Exec] to execute a complete
batch with default options. This also works through database/sql ExecContext,
including prepared statements.

	_, err := conn.Exec(ctx, "insert into t(id, note) values (?, ?)",
		BatchRows{{1, "one"}, {2, "two"}})

Each call sends and executes the whole set, then releases its server batch.
No rows remain queued for another call. Encoded rows must fit in the server
batch buffer; the driver does not split executions into chunks. For larger
loads, submit portions in an explicit transaction and commit or roll back
the transaction yourself. Batches use the same transaction rules described below.

Use [Conn.PrepareBatch] or [Tx.PrepareBatch] to create a batch object, or their
PrepareBatchWithOptions variants to configure it. Rows are added with
[PreparedBatch.Add]. [PreparedBatch.Flush] sends rows to the server-side batch
buffer without executing them, and [PreparedBatch.Exec] flushes any remaining
rows and executes the batch. [PreparedBatch.PendingBytes] can be used to decide
when to flush queued rows.

[PreparedBatch.Info] queries the server's buffer capacity and current data sizes
(protocol 17 or later). It does not flush or execute rows. These sizes describe
server storage and can differ from the local encoded size in PendingBytes.

	pb, err := conn.PrepareBatch(context.Background(), "insert into t(id, note) values (?, ?)")
	if err != nil {
		return err
	}
	defer pb.Close(context.Background())

	for _, row := range rows {
		if err := pb.Add(row.ID, row.Note); err != nil {
			return err
		}
		if pb.PendingBytes() >= 128*1024 {
			if err := pb.Flush(context.Background()); err != nil {
				return err
			}
		}
	}

	res, err := pb.Exec(context.Background())
	if err != nil {
		return err
	}
	_ = res

Always call [PreparedBatch.Close] when the batch is no longer needed.
[PreparedBatch.Cancel] can be used before [PreparedBatch.Exec] to discard both
locally queued rows and rows already flushed to the server while keeping the
batch reusable.

# Batch Results and Errors

[PreparedBatch.Exec] returns a [BatchResult]. If the server reports per-row
errors, the error can be inspected as a [BatchExecutionError].
BatchOptions.ContinueOnError asks the server to continue after row errors and
report more of them; it does not change transaction atomicity.

In autocommit mode, a connection-scoped batch is atomic: if any per-row error is
reported, fbx rolls back the implicit internal transaction and no rows from that
execution are committed. Inside an explicit [Tx], [PreparedBatch.Exec] does not
commit or roll back; the caller decides what to do after inspecting the result
and error.

# Transactions

Transactions are started by calling [Conn.Begin].

	tx, err := conn.Begin(context.Background())
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())

	_, err = tx.Exec(context.Background(), "insert into t(id) values (?)", 1)
	if err != nil {
		return err
	}

	err = tx.Commit(context.Background())
	if err != nil {
		return err
	}

A native transaction remains active after a confirmed server rejection of commit
on a usable connection, so it can still be rolled back. A transport error while
waiting for commit leaves its outcome unknown and closes the connection.

# Errors and Retries

[fbconn.SafeToRetry] applies to the complete call, including SQL execution,
commit, and resource cleanup. Once SQL may have been sent, a later error does not
authorize repeating the call. A false result means that safe retry is not
guaranteed; it does not mean that the SQL succeeded.

A non-nil error does not prove that changes were rolled back. A lost commit
response leaves the outcome unknown. An error freeing a statement after a
confirmed commit does not undo the saved changes. Cleanup errors preserve the
original error and cannot turn an unsafe retry into a safe one.

With autocommit enabled, Exec and Query use the operation's context for
implicit commit and rollback. Query keeps this context through Rows.Close.
Check Rows.Err for a commit error. If a statement or its commit fails, the
driver can roll back while the context is active. If the internal transaction
cannot be resolved, the driver discards the connection. The caller decides
when to commit or roll back an explicit transaction.
*/
package fbx
