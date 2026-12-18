package fbx

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/internal/operationerror"
)

// BatchRows contains parameter sets for one batch execution through [Conn.Exec]
// or [Tx.Exec]. Pass it as a single argument, without expanding it. Each row
// must contain one value per SQL parameter. An empty batch affects no rows.
//
// Exec uses the default [BatchOptions]. All encoded rows must fit in the server
// batch buffer; executions are not split into chunks. BLOB and ARRAY parameters
// are not supported. Use [PreparedBatch] for configurable, reusable batches.
//
// In autocommit mode, [Conn.Exec] can return a cleanup error after committing
// the batch. With [Tx.Exec], a cleanup failure that closes the connection
// also prevents further use of the transaction.
type BatchRows [][]any

func (c *Conn) execBatchRows(ctx context.Context, tx *dbTx, sql string, mode QueryExecMode, rows BatchRows) (status fbconn.QueryStatus, err error) {
	if err := ctx.Err(); err != nil {
		return status, err
	}
	b := PreparedBatch{conn: c, tx: tx, batchCfg: defaultPreparedBatchConfig()}
	var temporary bool
	// database/sql calls Conn.Exec even inside sql.Tx. Never finish that
	// transaction, or an implicit transaction managed with Autocommit disabled.
	releaseInternalTx := tx == nil && c.config.Autocommit && !c.fbConn.ActiveExplicitTx()
	defer func() {
		cleanupErr := b.releaseWireResources(ctx)
		if cleanupErr == nil && temporary {
			cleanupErr = b.releaseStoredStatement(ctx)
		}
		// Prepare may have started a transaction even if encoding failed or
		// the batch was empty. Execute already finishes it on its normal path.
		if releaseInternalTx && !c.IsClosed() {
			rbErr := c.Rollback(ctx)
			if rbErr != nil && !errors.Is(rbErr, fbconn.ErrTransactionClosed) {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("rollback internal tx: %w", rbErr))
			}
		}
		err = c.finishExecCleanup(ctx, err, cleanupErr)
		if err != nil && b.st != nil && c.statementCache != nil {
			c.statementCache.Invalidate(b.st.Description.SQL)
		}
	}()

	b.st, temporary, err = c.resolveStatement(ctx, tx, sql, mode)
	if err != nil {
		return status, err
	}
	if err := validateBatchStatement(b.st.Description); err != nil {
		return status, err
	}
	statementType := b.st.Description.GetQueryType()
	status = fbconn.NewQueryStatus(statementType, 0)
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return status, err
		}
		if err := b.Add(row...); err != nil {
			return status, fmt.Errorf("batch row %d: %w", i, err)
		}
	}
	result, err := b.Exec(ctx)
	return fbconn.NewQueryStatus(statementType, result.Affected), err
}

// BatchOptions configures batches created with [Conn.PrepareBatchWithOptions]
// or [Tx.PrepareBatchWithOptions].
//
// Zero values keep the driver defaults.
type BatchOptions struct {
	// BufferBytes requests the server-side batch buffer size in bytes.
	// Zero uses the server default. Positive values up to math.MaxInt32 are
	// accepted, but the server may cap the requested size. Negative values are invalid.
	BufferBytes int

	// ContinueOnError requests Firebird multi-error mode. When enabled, the
	// server continues executing rows after per-row errors and reports all row
	// errors it can return in the batch completion response.
	//
	// This affects error reporting only, not transaction atomicity: in
	// autocommit mode a batch with any per-row error is still rolled back as a
	// whole (see [PreparedBatch.Exec]). Use an explicit transaction if you want
	// to inspect the result and decide whether to commit rows that were applied
	// successfully.
	ContinueOnError bool

	// DetailedErrors requests the number of detailed per-row errors returned by
	// the server.
	//
	// Zero keeps the driver default: one detailed error in stop-on-first-error
	// mode, or the server default when ContinueOnError is enabled.
	// Positive values up to math.MaxInt32 are accepted, but the server may cap
	// the requested limit. Negative values are invalid.
	DetailedErrors int
}

// BatchResult describes the server completion data returned by [PreparedBatch.Exec].
//
// When execution returns a [BatchExecutionError], BatchResult still describes
// what the server processed before the error response. In autocommit mode those
// successful rows are rolled back by the driver when any per-row error is
// reported.
// If execution fails without server completion data, the result is the zero value.
type BatchResult struct {
	// Affected is the number of table rows affected by this execution, excluding
	// failed batch elements. It is -1 when completion data does not provide all
	// update counts, and 0 for an empty batch or when no rows were affected.
	Affected int64

	// UpdateCounts holds per-row update counts in submission order, when
	// RecordCounts is enabled (the default). A value of -1 indicates a failed
	// element (see BatchExecutionError.Errors); -2 indicates success without
	// a known update count.
	//
	// Length: with BatchOptions.ContinueOnError there is one entry per
	// submitted row; in the default stop-on-first-error mode the slice may
	// be shorter (only rows processed before the failure are reported).
	//
	// Nil when the server returned no per-row counts.
	UpdateCounts []int64
}

// ErrBatchRowFailed marks a per-row batch failure that the server reported
// without a detailed status vector. It is wrapped into BatchError.Err when
// MultiError mode is in effect and the server exceeds the DetailedErrors
// budget — Firebird then sends only the row number for the remaining errors.
// Use errors.Is to detect such rows from a [BatchExecutionError].
var ErrBatchRowFailed = errors.New("batch row failed")

// BatchError describes a single row error returned by batch execution.
type BatchError struct {
	// Row is the zero-based row index in submission order.
	Row int

	// Err is the detailed row error returned by the server, or an error wrapping
	// [ErrBatchRowFailed] when only simplified row information was returned.
	Err error
}

// BatchExecutionError reports one or more row errors returned by batch execution.
type BatchExecutionError struct {
	// Errors contains the row errors reported by the server.
	Errors []BatchError
}

func (e *BatchExecutionError) Error() string {
	if e == nil || len(e.Errors) == 0 {
		return "batch failed"
	}

	first := e.Errors[0]
	msg := fmt.Sprintf("batch failed at row %d", first.Row)
	if first.Err != nil {
		msg = fmt.Sprintf("%s: %v", msg, first.Err)
	}
	if len(e.Errors) > 1 {
		remaining := len(e.Errors) - 1
		if remaining == 1 {
			msg = fmt.Sprintf("%s; 1 more batch error", msg)
		} else {
			msg = fmt.Sprintf("%s; %d more batch errors", msg, remaining)
		}
	}
	return msg
}

func (e *BatchExecutionError) Unwrap() []error {
	if e == nil || len(e.Errors) == 0 {
		return nil
	}

	errs := make([]error, 0, len(e.Errors))
	for _, batchErr := range e.Errors {
		if batchErr.Err != nil {
			errs = append(errs, batchErr.Err)
		}
	}
	return errs
}

// BatchInfo describes server batch buffers and the BLOB stream format.
type BatchInfo = fbconn.BatchInfo

// PreparedBatch stores encoded rows for one Firebird batch DML statement.
//
// Create a connection-scoped batch with [Conn.PrepareBatch] or
// [Conn.PrepareBatchWithOptions]. Create a transaction-scoped batch with
// [Tx.PrepareBatch] or [Tx.PrepareBatchWithOptions].
//
// [PreparedBatch.Add] encodes one row into the local buffer. [PreparedBatch.Flush]
// sends locally buffered rows to the server-side batch buffer without executing
// them. [PreparedBatch.Exec] flushes remaining rows, executes the server-side
// batch, and returns a [BatchResult].
//
// Connection-scoped batches use the connection's internal transaction. In
// autocommit mode [PreparedBatch.Exec] is atomic: if the server reports any
// per-row error, the driver rolls back the internal transaction and no rows from
// that execution are committed. Transaction-scoped batches never commit or roll
// back the user's transaction; call [Tx.Commit] or [Tx.Rollback] yourself after
// inspecting the result and error.
//
// The statement, its metadata, and the server batch are retained until
// [PreparedBatch.Close], including between executions and after [PreparedBatch.Cancel].
// Always call [PreparedBatch.Close] when the batch is no longer needed.
// [PreparedBatch.Cancel] can be used before [PreparedBatch.Exec] to discard both
// local rows and rows already flushed to the server while keeping the
// PreparedBatch reusable.
// PreparedBatch is not safe for concurrent use.
type PreparedBatch struct {
	conn *Conn
	tx   *dbTx

	st *fbconn.Statement

	lb *fbconn.Batch

	encodedRows    [][]byte           // Encoded rows waiting to be sent to the server.
	pendingBytes   int                // Total bytes in encodedRows, excluding rows already sent.
	batchCfg       fbconn.BatchConfig // Options used whenever a server batch is created.
	cleanupPending bool               // Blocks use until Cancel confirms that the server queue is empty.
	closing        bool               // Close has started; only another Close is allowed.
	closed         bool               // Whether this PreparedBatch has been permanently closed.

	eqb ExtendedQueryBuilder
}

// Add appends one encoded row to the local batch buffer.
//
// Add does not send batch data to the server and does not execute the batch.
// Call [PreparedBatch.Flush] when [PreparedBatch.PendingBytes] reaches a useful
// threshold, or [PreparedBatch.Exec] to send and execute all queued rows.
func (b *PreparedBatch) Add(args ...any) error {
	if err := b.checkReady(); err != nil {
		return err
	}
	if b.st == nil || b.st.Description == nil {
		return fmt.Errorf("prepared batch metadata is not initialized")
	}
	sd := b.st.Description
	if len(args) != len(sd.Parameters) {
		return fmt.Errorf("expected %d arguments, got %d", len(sd.Parameters), len(args))
	}
	for i, param := range sd.Parameters {
		if param.IsBlob() || isBlobArgument(args[i]) {
			return fmt.Errorf("batch does not support blob parameters (arg %d)", i)
		}
	}

	if err := b.eqb.Build(context.Background(), b.conn, b.tx, b.conn.typeMap, sd, args); err != nil {
		b.eqb = ExtendedQueryBuilder{}
		return err
	}

	row, err := sd.EncodeBatchRow(b.eqb.ParamValues)
	if err != nil {
		b.eqb = ExtendedQueryBuilder{}
		return err
	}

	b.eqb.reset()

	b.encodedRows = append(b.encodedRows, row)
	b.pendingBytes += len(row)

	return nil
}

// PendingBytes returns the size of locally queued encoded rows that have not
// been sent to the server yet.
func (b *PreparedBatch) PendingBytes() int {
	if b == nil {
		return 0
	}
	return b.pendingBytes
}

// Info returns the current server buffer sizes and BLOB format parameters.
// It requires protocol version 17 or later (Firebird 4.0.1+).
// Info creates the server batch if necessary, but does not flush local rows,
// execute the batch, or finish a transaction. Local rows are counted separately
// by PendingBytes; their encoded size can differ from their server storage size.
func (b *PreparedBatch) Info(ctx context.Context) (BatchInfo, error) {
	if err := b.checkReady(); err != nil {
		return BatchInfo{}, err
	}
	if b.st == nil {
		return BatchInfo{}, fmt.Errorf("prepared batch statement is not initialized")
	}
	if b.lb == nil {
		b.lb = b.st.NewBatch(b.batchCfg)
	}
	return b.lb.Info(ctx)
}

func validateBatchStatement(sd *fbconn.StatementDescription) error {
	if sd == nil {
		return fmt.Errorf("prepared batch metadata is not initialized")
	}
	if len(sd.Parameters) == 0 {
		return fmt.Errorf("statement used in batch must have parameters")
	}
	for i, param := range sd.Parameters {
		if param.IsBlob() {
			return fmt.Errorf("batch does not support blob parameters (arg %d)", i)
		}
		if param.IsArray() {
			return fmt.Errorf("batch does not support array parameters (arg %d)", i)
		}
	}
	if sd.HaveCursorResult() || sd.HaveSingletonResult() {
		return fmt.Errorf("batch supports only insert, update, and delete statements without result sets")
	}

	switch sd.GetQueryType() {
	case fbconn.StatementInsert, fbconn.StatementUpdate, fbconn.StatementDelete:
		return nil
	default:
		return fmt.Errorf("batch supports only insert, update, and delete statements without result sets")
	}
}

func defaultPreparedBatchConfig() fbconn.BatchConfig {
	return fbconn.BatchConfig{
		RecordCounts: true,
		DetailedErrs: 1,
		BufferBytes:  -1,
	}
}

func normalizeBatchOptions(opts BatchOptions) (fbconn.BatchConfig, error) {
	if opts.BufferBytes < 0 || opts.BufferBytes > math.MaxInt32 {
		return fbconn.BatchConfig{}, fmt.Errorf("batch buffer size must be between 0 and %d (got %d)", math.MaxInt32, opts.BufferBytes)
	}
	if opts.DetailedErrors < 0 || opts.DetailedErrors > math.MaxInt32 {
		return fbconn.BatchConfig{}, fmt.Errorf("batch detailed error limit must be between 0 and %d (got %d)", math.MaxInt32, opts.DetailedErrors)
	}
	cfg := defaultPreparedBatchConfig()
	if opts.BufferBytes > 0 {
		cfg.BufferBytes = opts.BufferBytes
	}
	if opts.ContinueOnError {
		cfg.MultiError = true
		cfg.DetailedErrs = -1
	}
	if opts.DetailedErrors > 0 {
		cfg.DetailedErrs = opts.DetailedErrors
	}
	return cfg, nil
}

func (b *PreparedBatch) checkOpen() error {
	if b == nil {
		return fmt.Errorf("prepared batch is nil")
	}
	if b.closed {
		return fmt.Errorf("prepared batch is closed")
	}
	if b.closing {
		return fmt.Errorf("prepared batch is closing; retry Close to release resources")
	}
	if b.conn != nil && b.conn.IsClosed() {
		return fmt.Errorf("prepared batch connection is closed")
	}
	return nil
}

func (b *PreparedBatch) checkReady() error {
	if err := b.checkOpen(); err != nil {
		return err
	}
	if b.cleanupPending {
		return fmt.Errorf("prepared batch has pending cleanup; retry Cancel or Close")
	}
	if b.tx != nil && b.tx.closed {
		return ErrTxClosed
	}
	return nil
}

// Flush sends locally queued rows to the server-side batch buffer without
// executing the batch.
//
// Rows sent by Flush stay pending on the server until [PreparedBatch.Exec],
// [PreparedBatch.Cancel], or [PreparedBatch.Close]. Flush is a no-op when there
// are no locally queued rows.
//
// An error before sending rows preserves the queue. If rows may have been sent,
// Flush clears the local queue and uses ctx to discard all rows queued on the
// server. After a successful reset, re-add the entire set. If the reset fails
// and the connection is still open, call Cancel or Close with a fresh context.
func (b *PreparedBatch) Flush(ctx context.Context) error {
	if err := b.checkReady(); err != nil {
		return err
	}
	if len(b.encodedRows) == 0 {
		return nil
	}

	if b.st == nil {
		return fmt.Errorf("prepared batch statement is not initialized")
	}
	if b.lb == nil {
		b.lb = b.st.NewBatch(b.batchCfg)
	}

	if err := b.lb.Send(ctx, b.encodedRows); err != nil {
		return b.resetAfterError(ctx, err)
	}
	b.ClearPending()
	return nil
}

// Exec flushes queued rows, executes the batch, and returns the result.
//
// Exec returns a [BatchExecutionError] when the server reports per-row errors.
// The returned [BatchResult] still contains server completion data such as
// update counts.
//
// In autocommit mode on a connection-scoped batch, Exec is atomic: any per-row
// error rolls back the internal transaction and no rows from that execution are
// committed. In an explicit transaction, Exec leaves commit and rollback
// decisions to the caller.
//
// A completed execution consumes all queued rows, including rows the server
// skipped after an error. The server batch remains open for the next set.
// An error before sending the execution command preserves the queue. An
// execution error without a completion attempts to reset it as described in
// [PreparedBatch.Flush]; it never repeats the execution automatically.
func (b *PreparedBatch) Exec(ctx context.Context) (BatchResult, error) {
	if err := b.Flush(ctx); err != nil {
		return BatchResult{}, err
	}
	if !b.lb.HasPending() {
		return BatchResult{}, nil
	}

	var fbTx *fbconn.FBTransaction
	if b.tx != nil {
		fbTx = b.tx.tx
	}
	completion, err := b.lb.Execute(ctx, fbTx)
	if err != nil {
		err = b.resetAfterError(ctx, err)
	}
	return finalizePreparedBatchExec(completion, err)
}

func (b *PreparedBatch) resetAfterError(ctx context.Context, operationErr error) error {
	if !b.lb.NeedsReset() {
		return operationErr
	}
	b.cleanupPending = true
	b.ClearPending()
	if b.conn.IsClosed() {
		return operationErr
	}
	return operationerror.Join(operationErr, b.Cancel(ctx))
}

func (b *PreparedBatch) releaseWireResources(ctx context.Context) error {
	var batchErr error
	if b.lb != nil {
		batchErr = b.lb.Close(ctx)
		if batchErr != nil && b.conn != nil && !b.conn.IsClosed() {
			return batchErr
		}
		b.lb = nil
	}
	if batchErr == nil {
		b.cleanupPending = false
	}
	return batchErr
}

func (b *PreparedBatch) releaseStoredStatement(ctx context.Context) error {
	if b.st == nil {
		return nil
	}
	err := b.st.Deallocate(ctx)
	if err == nil || b.conn == nil || b.conn.IsClosed() {
		b.st = nil
	}
	return err
}

// ClearPending discards rows that are still buffered locally and have not been
// transmitted to the server yet. Rows already sent by a prior
// [PreparedBatch.Flush] remain in the server-side batch buffer and will still be
// applied on the next [PreparedBatch.Exec]; use [PreparedBatch.Cancel] to
// discard those too.
//
// ClearPending performs no wire I/O and never returns an error.
func (b *PreparedBatch) ClearPending() {
	if b == nil {
		return
	}
	clear(b.encodedRows)
	b.encodedRows = b.encodedRows[:0]
	b.pendingBytes = 0
}

// Cancel drops both local and server rows, retaining the statement and server
// batch for reuse. Cancel does not finish any transaction or undo rows already
// applied by [PreparedBatch.Exec].
//
// If cancellation is not confirmed, Add, Flush, Exec, and Info remain blocked until
// Cancel succeeds. Retry with a fresh context or call Close to release resources.
func (b *PreparedBatch) Cancel(ctx context.Context) error {
	if err := b.checkOpen(); err != nil {
		return err
	}
	b.ClearPending()
	b.cleanupPending = true
	if err := b.lb.Cancel(ctx); err != nil {
		return err
	}
	b.cleanupPending = false
	return nil
}

// Close releases every resource owned by the batch and marks it unusable.
// Idempotent. Must be called even after [PreparedBatch.Exec] returns an error,
// otherwise the prepared statement stays allocated. Close does not commit or
// roll back a user-managed transaction.
// Once Close starts, the batch cannot be reused. On context cancellation, retry
// Close with a fresh context to free the remaining server-side resources.
func (b *PreparedBatch) Close(ctx context.Context) error {
	if b == nil || b.closed {
		return nil
	}
	b.closing = true
	b.ClearPending()

	wasOpen := b.lb != nil && b.conn != nil && !b.conn.IsClosed()
	err := b.releaseWireResources(ctx)
	if err == nil {
		err = errors.Join(err, b.releaseStoredStatement(ctx))
		// The watcher may have closed the connection after BatchRelease.
		// Don't attribute an earlier connection failure to this Close.
		if wasOpen && errors.Is(err, fbconn.ErrConnClosed) {
			err = operationerror.WithContext(err, ctx.Err())
		}
	}
	if err == nil || b.conn == nil || b.conn.IsClosed() {
		b.closed = true
	}
	return err
}

func batchCompletionError(completion *fbconn.BatchCompletion) error {
	if completion == nil || len(completion.Errors) == 0 {
		return nil
	}

	batchErr := &BatchExecutionError{
		Errors: make([]BatchError, len(completion.Errors)),
	}
	for i, completionErr := range completion.Errors {
		err := completionErr.Err
		if err == nil {
			// Simplified errors (no detailed status vector) — synthesize a
			// sentinel so errors.Is can recognize them and so Unwrap does
			// not silently drop these rows.
			err = fmt.Errorf("%w at row %d", ErrBatchRowFailed, completionErr.Row)
		}
		batchErr.Errors[i] = BatchError{
			Row: completionErr.Row,
			Err: err,
		}
	}
	return batchErr
}

func finalizePreparedBatchExec(completion *fbconn.BatchCompletion, execErr error) (BatchResult, error) {
	result := BatchResult{}
	if completion != nil {
		execErr = operationerror.WithRetry(execErr, false)
		result.Affected = completion.Affected()
		if len(completion.UpdateCounts) > 0 {
			result.UpdateCounts = append(make([]int64, 0, len(completion.UpdateCounts)), completion.UpdateCounts...)
		}
	}

	if batchErr := batchCompletionError(completion); batchErr != nil {
		execErr = operationerror.Join(batchErr, execErr)
	}
	return result, execErr
}
