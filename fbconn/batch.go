package fbconn

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/internal/operationerror"
)

// BatchConfig configures a server batch created by [Statement.NewBatch].
type BatchConfig struct {
	// MultiError continues execution after per-message errors.
	MultiError bool
	// RecordCounts requests affected row counts for each message.
	RecordCounts bool
	// DetailedErrs requests a detailed error limit: -1 uses the server default,
	// 0 disables details. Values up to math.MaxInt32 are accepted; the server may cap them.
	DetailedErrs int
	// BufferBytes requests a server buffer size: -1 uses the server default,
	// 0 requests the server maximum. Positive values up to math.MaxInt32 may be capped by the server.
	BufferBytes int
	// BlobPolicy is one of fbproto.BatchBlobNone, BatchBlobIDEngine,
	// BatchBlobIDUser, or BatchBlobStream. Zero preserves BatchBlobNone.
	BlobPolicy byte
}

func (cfg BatchConfig) validate() error {
	if cfg.BufferBytes < -1 || cfg.BufferBytes > math.MaxInt32 {
		return fmt.Errorf("batch buffer size must be between -1 and %d (got %d)", math.MaxInt32, cfg.BufferBytes)
	}
	if cfg.DetailedErrs < -1 || cfg.DetailedErrs > math.MaxInt32 {
		return fmt.Errorf("batch detailed error limit must be between -1 and %d (got %d)", math.MaxInt32, cfg.DetailedErrs)
	}
	if cfg.BlobPolicy > fbproto.BatchBlobStream {
		return fmt.Errorf("invalid batch blob policy %d", cfg.BlobPolicy)
	}
	return nil
}

func (cfg BatchConfig) writeParameterBuffer(pb *fbproto.BatchPBWriter) {
	if cfg.MultiError {
		pb.PutInt32(fbproto.BatchTagMultiError, 1)
	}
	if cfg.RecordCounts {
		pb.PutInt32(fbproto.BatchTagRecordCounts, 1)
	}
	if cfg.DetailedErrs >= 0 {
		pb.PutInt32(fbproto.BatchTagDetailedErrors, int32(cfg.DetailedErrs))
	}
	if cfg.BufferBytes >= 0 {
		pb.PutInt32(fbproto.BatchTagBufferBytes, int32(cfg.BufferBytes))
	}
	pb.PutByte(fbproto.BatchTagBlobPolicy, cfg.BlobPolicy)
}

func (cfg BatchConfig) parameterBuffer() []byte {
	pb := fbproto.NewBatchPBWriter()
	cfg.writeParameterBuffer(pb)
	return pb.Bytes()
}

type BatchError struct {
	Row int
	Err error
}

// BatchInfo describes the current server buffers and BLOB format of a batch.
// Byte counts describe server storage, not the encoded wire data or client memory.
type BatchInfo struct {
	BufferBytes     int // Actual capacity of each server buffer (parameter data and BLOB data).
	DataBytes       int // Parameter data currently buffered on the server, including alignment.
	BlobBytes       int // BLOB data currently buffered on the server.
	BlobAlignment   int // Required alignment of BLOB entries in a batch stream, in bytes.
	BlobHeaderBytes int // Size of a BLOB entry header in a batch stream, in bytes.
}

var errBatchExecutionFailed = errors.New("batch execution failed")

type BatchCompletion struct {
	// TotalRecords is the number of processed batch messages, not affected table rows.
	TotalRecords uint32
	UpdateCounts []int64
	Errors       []BatchError
}

func (c *BatchCompletion) HasErrors() bool {
	return c != nil && len(c.Errors) > 0
}

// Affected returns the sum of known update counts, excluding failed messages.
// It returns -1 if counts are missing or unknown, and 0 for an empty or nil completion.
// The result describes this execution, regardless of a later commit or rollback.
func (c *BatchCompletion) Affected() int64 {
	if c == nil {
		return 0
	}
	if uint64(len(c.UpdateCounts)) != uint64(c.TotalRecords) {
		return -1
	}
	var affected int64
	for _, n := range c.UpdateCounts {
		if n >= 0 {
			affected += n
		} else if n != fbproto.BatchExecuteFailed {
			return -1
		}
	}
	return affected
}

type batchState int

const (
	batchStateInit batchState = iota
	batchStateCreated
	batchStateClosed
)

type batchBufferState int

const (
	batchBufferEmpty batchBufferState = iota
	batchBufferPending
	batchBufferNeedsReset
)

type Batch struct {
	st          *Statement
	state       batchState
	cfg         BatchConfig
	err         error
	bufferState batchBufferState // Server queue, independent of the batch's lifetime.
}

// HasPending reports whether the server queue contains rows or its contents
// are uncertain after an unsuccessful exchange.
func (b *Batch) HasPending() bool {
	return b != nil && b.bufferState != batchBufferEmpty
}

// NeedsReset reports an attempted send or execution without a confirmed outcome.
// Call Cancel before sending or executing more rows, or Close to release the batch.
func (b *Batch) NeedsReset() bool {
	return b != nil && b.bufferState == batchBufferNeedsReset
}

// PrepareBatchStatement prepares a connection-scoped statement for batching.
// In autocommit mode, a transaction started only for this preparation is rolled
// back before returning. An existing transaction is left to its owner.
func (fbConn *FbConn) PrepareBatchStatement(ctx context.Context, sql string) (*Statement, error) {
	tx, startedTx, err := fbConn.ensureInternalTransaction(ctx, nil, false)
	if err != nil {
		return nil, err
	}
	st, err := fbConn.prepareTx(ctx, tx, sql, statementScopeConnection)
	if startedTx {
		prepareErr := err
		err = fbConn.rollbackInternalTx(ctx, tx, prepareErr, "")
		if prepareErr == nil {
			// A cleanup failure cannot authorize repeating a successful prepare.
			err = operationerror.WithRetry(err, false)
		}
	}
	if err != nil {
		return nil, err
	}
	// Even a confirmed metadata rollback can leave the statement unusable.
	if fbConn.IsClosed() {
		return nil, fbConn.closedOperationError(ctx)
	}
	return st, nil
}

func (b *Batch) isClosed() bool {
	return b == nil || b.state == batchStateClosed
}

func (b *Batch) checkCreate() error {
	if b == nil {
		return fmt.Errorf("batch is nil")
	}
	if b.err != nil {
		return b.err
	}
	if b.state == batchStateClosed {
		return fmt.Errorf("batch is closed")
	}
	if b.NeedsReset() {
		return fmt.Errorf("batch requires Cancel after an unsuccessful exchange")
	}
	if b.state == batchStateCreated {
		return nil
	}
	if b.st == nil || b.st.conn == nil || b.st.Description == nil {
		return fmt.Errorf("batch statement is not initialized")
	}
	if b.st.conn.protocolVersion < fbproto.PROTOCOL_VERSION16 {
		return fmt.Errorf("batch is not supported by protocol version %d", b.st.conn.protocolVersion)
	}
	if len(b.st.Description.StatementInfo.ParametersDescriptors) == 0 {
		return fmt.Errorf("statement used in batch must have parameters")
	}
	return nil
}

func (b *Batch) createOnWire(ctx context.Context, parameterBuffer []byte) error {
	err := b.withConn(ctx, func() error {
		batchBLR, err := b.st.Description.StatementInfo.GetParametersBlr(nil)
		if err != nil {
			return err
		}

		if err := b.st.conn.withWriteLockAndFlush(func() error {
			if err := b.st.conn.client.WriteMessage(&fbproto.OpBatchCreate{
				StatementHandle: b.st.Description.StatementHandle,
				BatchBLR:        batchBLR,
				MessageLength:   fbproto.CalculateBatchMessageLength(b.st.Description.StatementInfo.ParametersDescriptors),
				ParameterBuffer: parameterBuffer,
			}); err != nil {
				return err
			}
			return b.st.conn.client.WriteMessage(&fbproto.OpPing{})
		}); err != nil {
			return b.st.conn.asyncCloseAfterWrite(ctx, err)
		}
		created, err := b.receiveTwoGenericResponses(ctx)
		if created {
			b.state = batchStateCreated
		}
		return err
	})
	if err == nil && b.st.conn.IsClosed() {
		return b.st.conn.closedOperationError(ctx)
	}
	return err
}

func (b *Batch) Create(ctx context.Context) error {
	if err := b.checkCreate(); err != nil {
		return err
	}
	if b.state == batchStateCreated {
		return nil
	}

	return b.createOnWire(ctx, b.cfg.parameterBuffer())
}

// Info reads server batch information, creating the batch if necessary.
// It requires protocol version 17 or later and does not send or execute rows.
func (b *Batch) Info(ctx context.Context) (BatchInfo, error) {
	if err := b.checkCreate(); err != nil {
		return BatchInfo{}, err
	}
	if b.st.conn.protocolVersion < fbproto.PROTOCOL_VERSION17 {
		return BatchInfo{}, fmt.Errorf("batch info is not supported by protocol version %d", b.st.conn.protocolVersion)
	}
	if err := b.Create(ctx); err != nil {
		return BatchInfo{}, err
	}
	var info BatchInfo
	err := b.withConn(ctx, func() error {
		msgBuilder := func() fbproto.ClientMessage {
			return &fbproto.OpInfoBatch{
				StatementHandle: b.st.Description.StatementHandle,
				Items: []byte{fbproto.BatchInfoBufferBytes, fbproto.BatchInfoDataBytes,
					fbproto.BatchInfoBlobsBytes, fbproto.BatchInfoBlobAlign, fbproto.BatchInfoBlobHeader},
				BufferLength: 64, // Five integer items and the end marker fit without continuation.
			}
		}
		var data []byte
		// Capture the complete response before parsing; a truncated payload is an error,
		// not a reason to retry this fixed-size information request.
		if err := b.st.conn.getServerInfo(ctx, msgBuilder, nil, func(buf []byte) error {
			data = buf
			return nil
		}); err != nil {
			return err
		}
		var err error
		info, err = parseBatchInfo(data)
		return err
	})
	if err != nil {
		return BatchInfo{}, err
	}
	return info, nil
}

func parseBatchInfo(data []byte) (BatchInfo, error) {
	var info BatchInfo
	fields := [...]*int{&info.BufferBytes, &info.DataBytes, &info.BlobBytes, &info.BlobAlignment, &info.BlobHeaderBytes}
	var seen [len(fields)]bool
	r := NewServerInfoBufferReader(data)
	for {
		item, err := r.ReadByte()
		if err != nil {
			return BatchInfo{}, fmt.Errorf("incomplete batch info: %w", err)
		}
		switch item {
		case fbproto.Isc_info_end:
			for i, present := range seen {
				// Firebird omits the BLOB byte count when the BLOB buffer is empty.
				if !present && i != fbproto.BatchInfoBlobsBytes-fbproto.BatchInfoBufferBytes {
					return BatchInfo{}, fmt.Errorf("missing batch info item %d", i+fbproto.BatchInfoBufferBytes)
				}
			}
			return info, nil
		case fbproto.Isc_info_truncated:
			return BatchInfo{}, fmt.Errorf("batch info is truncated")
		case fbproto.Isc_info_error:
			return BatchInfo{}, fmt.Errorf("server could not provide batch info")
		}
		if item < fbproto.BatchInfoBufferBytes || item > fbproto.BatchInfoBlobHeader {
			return BatchInfo{}, fmt.Errorf("unexpected batch info item %d", item)
		}
		value, err := r.ReadInt64Value()
		if err != nil {
			return BatchInfo{}, fmt.Errorf("batch info item %d: %w", item, err)
		}
		if value < 0 || value > math.MaxInt32 {
			return BatchInfo{}, fmt.Errorf("invalid batch info value %d for item %d", value, item)
		}
		index := item - fbproto.BatchInfoBufferBytes
		*fields[index] = int(value)
		seen[index] = true
	}
}

func (b *Batch) Send(ctx context.Context, rows [][]byte) error {
	if len(rows) == 0 {
		return nil
	}
	if err := b.Create(ctx); err != nil {
		return err
	}

	err := b.withConn(ctx, func() error {
		b.bufferState = batchBufferNeedsReset
		if err := b.st.conn.withWriteLockAndFlush(func() error {
			if err := b.st.conn.client.WriteMessage(&fbproto.OpBatchMsg{
				StatementHandle: b.st.Description.StatementHandle,
				Rows:            rows,
			}); err != nil {
				return err
			}
			return b.writeBatchSyncMessage()
		}); err != nil {
			return b.st.conn.asyncCloseAfterWrite(ctx, err)
		}
		_, err := b.receiveTwoGenericResponses(ctx)
		if err == nil {
			b.bufferState = batchBufferPending
		}
		return err
	})
	if err == nil && b.st.conn.IsClosed() {
		return b.st.conn.closedOperationError(ctx)
	}
	return err
}

func (b *Batch) writeBatchSyncMessage() error {
	if b.st.conn.protocolVersion >= fbproto.PROTOCOL_VERSION17 {
		return b.st.conn.client.WriteMessage(&fbproto.OpBatchSync{})
	}
	return b.st.conn.client.WriteMessage(&fbproto.OpPing{})
}

func (b *Batch) Execute(ctx context.Context, tx *FBTransaction) (*BatchCompletion, error) {
	if err := b.Create(ctx); err != nil {
		return nil, err
	}

	execTx, startedTx, err := b.resolveTx(ctx, tx)
	if err != nil {
		return nil, err
	}

	var completion *BatchCompletion
	err = b.withConn(ctx, func() error {
		b.bufferState = batchBufferNeedsReset
		if err := b.st.conn.withWriteLockAndFlush(func() error {
			return b.st.conn.client.WriteMessage(&fbproto.OpBatchExec{
				StatementHandle:   b.st.Description.StatementHandle,
				TransactionHandle: execTx.Handle,
			})
		}); err != nil {
			return b.st.conn.asyncCloseAfterWrite(ctx, err)
		}

		completion, err = b.receiveCompletion(ctx)
		if completion != nil {
			// A completion consumes the entire queue, including skipped rows.
			// A later rollback or commit failure does not restore that queue.
			b.bufferState = batchBufferEmpty
		}
		return err
	})
	if completion.HasErrors() && ctx.Err() != nil {
		err = operationerror.Join(errBatchExecutionFailed, normalizeTimeoutError(ctx, ctx.Err()))
	}
	if err != nil || completion.HasErrors() {
		resultErr := b.st.conn.rollbackAfterOperationError(ctx, execTx, startedTx, err)
		// Row errors live in the completion. Report them in the error chain
		// only when rollback also failed.
		if err == nil && resultErr != nil {
			resultErr = operationerror.Join(errBatchExecutionFailed, resultErr)
		}
		return completion, resultErr
	}

	if execTx == b.st.conn.internalTransaction && b.st.conn.config.Autocommit && !b.st.conn.explicitTransaction {
		if err := b.st.conn.commitInternalTx(ctx, execTx); err != nil {
			return completion, err
		}
	}

	return completion, nil
}

// Cancel sends [fbproto.Op_batch_cancel] to the server. Per the Firebird protocol
// this discards every message that the server has accumulated for this
// batch but keeps the server-side batch context alive, so the same [Batch]
// object can be reused for new [Batch.Send] and [Batch.Execute] calls.
func (b *Batch) Cancel(ctx context.Context) error {
	if b == nil || b.state == batchStateClosed {
		return nil
	}
	if b.state != batchStateCreated {
		// Nothing was sent yet — there is nothing to cancel server-side.
		return nil
	}
	return b.sendReleaseOp(ctx, fbproto.Op_batch_cancel)
}

// Close sends [fbproto.Op_batch_rls] to the server, releasing the server-side
// batch context entirely. A confirmed release closes the batch even if the
// following sync fails. An unconfirmed Close can be retried while the connection
// remains usable.
func (b *Batch) Close(ctx context.Context) error {
	if b == nil || b.state == batchStateClosed {
		return nil
	}
	if b.state != batchStateCreated {
		b.markClosed()
		return nil
	}

	err := b.sendReleaseOp(ctx, fbproto.Op_batch_rls)
	if err == nil || b.st.conn.IsClosed() {
		b.markClosed()
	}
	return err
}

func (b *Batch) sendReleaseOp(ctx context.Context, op int) error {
	return b.withConn(ctx, func() error {
		if op == fbproto.Op_batch_cancel {
			b.bufferState = batchBufferNeedsReset
		}
		if err := b.st.conn.withWriteLockAndFlush(func() error {
			if err := b.st.conn.client.WriteMessage(&fbproto.OpBatchRelease{
				Kind:            op,
				StatementHandle: b.st.Description.StatementHandle,
			}); err != nil {
				return err
			}
			return b.st.conn.client.WriteMessage(&fbproto.OpPing{})
		}); err != nil {
			return b.st.conn.asyncCloseAfterWrite(ctx, err)
		}
		released, err := b.receiveTwoGenericResponses(ctx)
		if released {
			b.bufferState = batchBufferEmpty
			if op == fbproto.Op_batch_rls {
				b.markClosed()
			}
		}
		return err
	})
}

func (b *Batch) receiveGenericResponse(ctx context.Context) error {
	msg, err := b.st.conn.receiveMessage()
	if err != nil {
		return b.st.conn.asyncCloseAfterRead(ctx, err)
	}
	switch m := msg.(type) {
	case *fbproto.OpResponse:
		return nil
	case *fbproto.ErrorResponse:
		return ErrorResponseToFbError(m)
	default:
		b.st.conn.asyncClose()
		return fmt.Errorf("received unexpected batch sync response %T", msg)
	}
}

func (b *Batch) receiveTwoGenericResponses(ctx context.Context) (bool, error) {
	firstErr := b.receiveGenericResponse(ctx)

	if b.st.conn.IsClosed() {
		return firstErr == nil, firstErr
	}
	secondErr := b.receiveGenericResponse(ctx)
	return firstErr == nil, errors.Join(firstErr, secondErr)
}

func (b *Batch) withConn(ctx context.Context, fn func() error) (err error) {
	if err := b.st.conn.lock(); err != nil {
		return err
	}
	defer b.st.conn.unlock()

	if err := b.st.conn.beforeRequest(ctx); err != nil {
		return operationerror.WithContext(err, ctx.Err())
	}

	defer func() {
		// Network timeouts were classified before closing the connection.
		if err != nil && ctx.Err() != nil && !Timeout(err) {
			err = operationerror.WithContext(err, ctx.Err())
		}
	}()

	if ctx != context.Background() {
		select {
		case <-ctx.Done():
			return newContextAlreadyDoneError(ctx)
		default:
		}
		b.st.conn.contextWatcher.Watch(ctx)
		defer b.st.conn.contextWatcher.Unwatch()
	}

	return operationerror.WithRetry(fn(), false)
}

func (b *Batch) receiveCompletion(ctx context.Context) (*BatchCompletion, error) {
	msg, err := b.st.conn.receiveMessage()
	if err != nil {
		return nil, b.st.conn.asyncCloseAfterRead(ctx, err)
	}

	switch m := msg.(type) {
	case *fbproto.OpBatchCompletion:
		if m.StatementHandle != b.st.Description.StatementHandle {
			b.st.conn.asyncClose()
			return nil, fmt.Errorf("batch response statement handle %d, expected %d", m.StatementHandle, b.st.Description.StatementHandle)
		}
		return b.convertCompletion(m), nil
	case *fbproto.ErrorResponse:
		return nil, ErrorResponseToFbError(m)
	default:
		b.st.conn.asyncClose()
		return nil, fmt.Errorf("received unexpected batch response %T", msg)
	}
}

func (b *Batch) resolveTx(ctx context.Context, tx *FBTransaction) (*FBTransaction, bool, error) {
	if tx != nil {
		if tx.Connection != b.st.conn {
			return nil, false, fmt.Errorf("batch transaction belongs to another connection")
		}
		if tx.Closed {
			return nil, false, ErrTransactionClosed
		}
		return tx, false, nil
	}
	if b.st.transaction != nil {
		if b.st.transaction.Closed {
			return nil, false, ErrTransactionClosed
		}
		return b.st.transaction, false, nil
	}
	return b.st.conn.ensureInternalTransaction(ctx, nil, false)
}

func (b *Batch) convertCompletion(c *fbproto.OpBatchCompletion) *BatchCompletion {
	res := &BatchCompletion{
		TotalRecords: uint32(c.TotalRecords),
		UpdateCounts: make([]int64, len(c.UpdateCounts)),
	}
	for i, n := range c.UpdateCounts {
		res.UpdateCounts[i] = int64(n)
	}
	for _, detailed := range c.DetailedErrors {
		err := ErrorResponseToFbError(&detailed.Error)
		res.Errors = append(res.Errors, BatchError{Row: detailed.Row, Err: err})
	}
	for _, row := range c.SimplifiedErrors {
		res.Errors = append(res.Errors, BatchError{Row: row})
	}
	return res
}

func (b *Batch) markClosed() {
	b.state = batchStateClosed
	b.bufferState = batchBufferEmpty
	if b.st != nil && b.st.activeBatch == b {
		b.st.activeBatch = nil
	}
}
