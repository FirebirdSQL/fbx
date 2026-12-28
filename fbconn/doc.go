// Package fbconn is a low-level Firebird/RedDatabase database driver.
/*
fbconn provides lower level access to a Firebird connection than a database/sql or fbx connection. It operates at
nearly the same level is the C library libfbclient.

Establishing a Connection

Use Connect to establish a connection. It accepts a connection string in URL or keyword/value format and will read the
environment (see ParseConfig for supported environment variables and parameters)

Executing a Statement

Exec and ExecParams execute a single SQL statement and return a ResultReader that iterates over rows.
After iterating with [ResultReader.NextRow], call [ResultReader.Close] before reusing the connection.
[ResultReader.Read] reads the entire result into memory and closes the reader.

Prepared Statements

Use Prepare / PrepareTx to create a prepared statement and execute it using the returned Statement.

Context Support

By default, canceling the context of a prepared statement execution interrupts pending socket I/O.
If the driver loses the reply, it discards the connection. In an explicit transaction, earlier
uncommitted changes are then lost as well. Cancellation before sending the command on a ready
connection leaves it usable.

Applications can set [Config.BuildContextWatcherHandler] to use [CancelRequestContextWatcherHandler]
to request server-side cancellation and allow time for a confirmed response.

The CancelRequest method may be used to request the server cancel an in-progress query without forcing the
client to abort.

Transaction and Error State

Commit and rollback require the expected server confirmation before their handles
are removed from the connection. A confirmed server rejection keeps a low-level
transaction active. Transport errors or unexpected transaction responses close
the connection; closing it does not establish whether commit succeeded.

[SafeToRetry] describes the complete failed call. Errors after SQL may have been
sent, including commit and resource cleanup errors, cannot authorize repeating
that SQL. Implicit commit and rollback use the operation's context, including
rollback after a statement error. A caller using context.Background() sets no
deadline for that exchange. An unresolved implicit transaction makes the
connection unusable.

Low-level event operations such as QueueEvent and CancelEvent use the context provided by the caller while waiting for
the connection to become available and while waiting for the server response. Passing context.Background() means there
is no driver-side timeout for those operations. Applications that need bounded waiting should pass a context with
cancellation or deadline.
*/
package fbconn
