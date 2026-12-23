package fbconn

import (
	"bytes"
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func TestEncodeBatchRowFixedChar(t *testing.T) {
	for _, tc := range []struct {
		name    string
		charset int
		length  int
		value   []byte
		want    []byte
		wantErr bool
	}{
		{"utf8", 4, 12, []byte("abc"), []byte("abc         "), false},
		{"ascii with padding", 2, 5, []byte("abc"), []byte("abc     "), false},
		{"full text with padding", 2, 5, []byte("abcde"), []byte("abcde   "), false},
		{"full aligned text", 2, 4, []byte("abcd"), []byte("abcd"), false},
		{"text across padding blocks", 2, 2049, []byte("abc"), append([]byte("abc"), bytes.Repeat([]byte{' '}, 2049)...), false},
		{"empty text", 2, 5, []byte{}, []byte("        "), false},
		{"null", 4, 12, nil, nil, false},
		{"octets", fbproto.CS_BINARY, 5, []byte{1, 0, 2}, []byte{1, 0, 2, 0, 0, 0, 0, 0}, false},
		{"empty octets", fbproto.CS_BINARY, 5, []byte{}, make([]byte, 8), false},
		{"text too long", 4, 2, []byte("abc"), nil, true},
		{"octets too long", fbproto.CS_BINARY, 2, []byte{1, 2, 3}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd := &StatementDescription{StatementInfo: &StatementInfo{
				ParametersDescriptors: []fbproto.FieldDescriptor{
					{Type: fbproto.SQL_TYPE_TEXT, Subtype: tc.charset, Length: tc.length},
					{Type: fbproto.SQL_TYPE_LONG, Length: 4},
				},
			}}
			row, err := sd.EncodeBatchRow([][]byte{tc.value, {0, 0, 0, 42}})
			if tc.wantErr {
				require.ErrorContains(t, err, "exceeds declared length")
				require.Nil(t, row)
				return
			}
			require.NoError(t, err)
			want := []byte{0, 0, 0, 0}
			if tc.value == nil {
				want[0] = 1
			}
			want = append(want, tc.want...)
			want = append(want, 0, 0, 0, 42)
			require.Equal(t, want, row, "CHAR padding must preserve the following parameter")
		})
	}
}

func BenchmarkEncodeBatchRowPadding(b *testing.B) {
	for _, tc := range []struct {
		name   string
		fields []fbproto.FieldDescriptor
		values [][]byte
	}{
		{"ascii_country_char2", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: 2, Length: 2}}, [][]byte{[]byte("DE")}},
		{"ascii_code_char8", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: 2, Length: 8}}, [][]byte{[]byte("AB-1042")}},
		{"ascii_uuid_char36", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: 2, Length: 36}}, [][]byte{[]byte("550e8400-e29b-41d4-a716-446655440000")}},
		{"ascii_label_char32", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: 2, Length: 32}}, [][]byte{[]byte("North warehouse")}},
		{"utf8_name_char32", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: 4, Length: 32 * 4}}, [][]byte{[]byte("Иван Петров")}},
		{"utf8_label_char64", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: 4, Length: 64 * 4}}, [][]byte{[]byte("Основной склад в Москве")}},
		{"octets_id_char16", []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_TEXT, Subtype: fbproto.CS_BINARY, Length: 16}}, [][]byte{{0x55, 0x0e, 0x84, 0, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0, 0}}},
		{
			"mixed_row",
			[]fbproto.FieldDescriptor{
				{Type: fbproto.SQL_TYPE_TEXT, Subtype: 2, Length: 2},
				{Type: fbproto.SQL_TYPE_TEXT, Subtype: 2, Length: 8},
				{Type: fbproto.SQL_TYPE_TEXT, Subtype: 4, Length: 32 * 4},
				{Type: fbproto.SQL_TYPE_TEXT, Subtype: fbproto.CS_BINARY, Length: 16},
			},
			[][]byte{[]byte("DE"), []byte("AB-1042"), []byte("Иван Петров"), {0x55, 0x0e, 0x84, 0, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0, 0}},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			fields := []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_LONG, Length: 4}}
			fields = append(fields, tc.fields...)
			fields = append(fields, fbproto.FieldDescriptor{Type: fbproto.SQL_TYPE_LONG, Length: 4})
			values := [][]byte{{0, 0, 0, 42}}
			values = append(values, tc.values...)
			values = append(values, []byte{0, 0, 0, 7})
			sd := &StatementDescription{StatementInfo: &StatementInfo{ParametersDescriptors: fields}}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := sd.EncodeBatchRow(values); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type prepareCleanupTestConn struct {
	noopConn
	written       bytes.Buffer
	writeErr      error
	cancelOnWrite context.CancelFunc
}

func (c *prepareCleanupTestConn) Write(p []byte) (int, error) {
	if c.cancelOnWrite != nil {
		c.cancelOnWrite()
	}
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return c.written.Write(p)
}

func TestPrepareErrorCleanup(t *testing.T) {
	for _, mode := range []string{
		"success", "write error", "write timeout", "canceled before free",
		"canceled during free", "allocation error", "closed by error handler",
	} {
		t.Run(mode, func(t *testing.T) {
			var responses bytes.Buffer
			w := fbproto.NewXDRWriter(&responses)
			if mode != "allocation error" {
				require.NoError(t, writeProbeResponse(w, 42))
			}
			require.NoError(t, w.WriteInt32(fbproto.Op_response))
			require.NoError(t, w.WriteInt32(0))
			require.NoError(t, w.WriteInt64(0))
			require.NoError(t, w.WriteBuffer(nil))
			for _, n := range []int{fbproto.Isc_arg_gds, fbproto.Isc_dsql_error, fbproto.Isc_arg_end} {
				require.NoError(t, w.WriteInt32(n))
			}

			transport := &prepareCleanupTestConn{}
			conn := newDetachTestConn(transport)
			encoding, err := fbproto.NewEncoding("UTF8")
			require.NoError(t, err)
			conn.Encoding = encoding
			conn.client = fbproto.NewClient(&responses, conn.writer, conn.Encoding)
			defer func() {
				conn.asyncClose()
				select {
				case <-conn.CleanupDone():
				case <-time.After(time.Second):
					t.Error("connection cleanup did not finish")
				}
			}()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cleanupErr := &fbconnError{msg: "cleanup write failed", safeToRetry: true}
			var prepareBytes int
			conn.config.OnFbError = func(_ *FbConn, _ *FbError) bool {
				prepareBytes = transport.written.Len()
				switch mode {
				case "write error":
					transport.writeErr = cleanupErr
				case "write timeout":
					transport.writeErr = os.ErrDeadlineExceeded
				case "canceled before free":
					cancel()
				case "canceled during free":
					transport.cancelOnWrite = cancel
					transport.writeErr = net.ErrClosed
				}
				return mode != "closed by error handler"
			}

			tx := &FBTransaction{Connection: conn, Handle: 7}
			st, err := conn.PrepareTx(ctx, tx, "invalid SQL")
			require.Nil(t, st)
			var fbErr *FbError
			require.ErrorAs(t, err, &fbErr)
			require.Contains(t, fbErr.GdsCodes, fbproto.Isc_dsql_error)
			require.False(t, SafeToRetry(err))
			require.Empty(t, conn.activeStatements)
			cleanupBytes := transport.written.Bytes()[prepareBytes:]
			if mode == "success" {
				require.False(t, conn.IsClosed())
				require.Len(t, cleanupBytes, 12)
				r := fbproto.NewXDRReader(bytes.NewReader(cleanupBytes))
				for _, want := range []int{fbproto.Op_free_statement, 42, fbproto.DSQL_drop} {
					got, err := r.ReadInt32()
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				require.Equal(t, 1, conn.client.LazyCounter())
			} else {
				require.True(t, conn.IsClosed())
				require.Empty(t, cleanupBytes)
				switch mode {
				case "write error":
					require.ErrorIs(t, err, cleanupErr)
				case "write timeout":
					require.NoError(t, ctx.Err())
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
					require.NotErrorIs(t, err, context.DeadlineExceeded)
					require.True(t, Timeout(err))
				case "canceled before free":
					require.ErrorIs(t, err, context.Canceled)
				case "canceled during free":
					require.ErrorIs(t, err, net.ErrClosed)
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, Timeout(err))
				default:
					require.Same(t, fbErr, err)
				}
			}
		})
	}
}

func TestPrepareUnexpectedInfoResponseClosesConnection(t *testing.T) {
	var responses bytes.Buffer
	w := fbproto.NewXDRWriter(&responses)
	require.NoError(t, writeProbeResponse(w, 42))
	require.NoError(t, writeProbeResponse(w, 0))
	require.NoError(t, w.WriteInt32(fbproto.Op_sql_response))
	require.NoError(t, w.WriteInt32(0))

	conn := newDetachTestConn(&prepareCleanupTestConn{})
	encoding, err := fbproto.NewEncoding("UTF8")
	require.NoError(t, err)
	conn.Encoding = encoding
	conn.client = fbproto.NewClient(&responses, conn.writer, encoding)
	defer func() {
		conn.asyncClose()
		select {
		case <-conn.CleanupDone():
		case <-time.After(time.Second):
			t.Error("connection cleanup did not finish")
		}
	}()

	tx := &FBTransaction{Connection: conn, Handle: 7}
	st, err := conn.PrepareTx(context.Background(), tx, "select 1 from rdb$database")
	require.Nil(t, st)
	require.ErrorContains(t, err, "received unexpected message")
	require.True(t, conn.IsClosed())
	require.Zero(t, conn.client.LazyCounter(), "must not send FreeStatement after an unexpected response")
	require.Empty(t, conn.activeStatements)
}

func TestStatementRejectsClosedTransactionWithReusedHandle(t *testing.T) {
	for _, method := range []string{"Exec", "ExecTx"} {
		t.Run(method, func(t *testing.T) {
			// No wire client is installed: rejecting the closed transaction
			// must not need any connection or cursor interaction.
			conn := &FbConn{}
			closedTx := &FBTransaction{Connection: conn, Handle: 7, Closed: true}
			currentTx := &FBTransaction{Connection: conn, Handle: closedTx.Handle}
			conn.internalTransaction = currentTx
			st := &Statement{
				conn:              conn,
				transaction:       closedTx,
				cursorTransaction: currentTx,
				Description: &StatementDescription{
					StatementInfo: &StatementInfo{},
				},
			}

			var result *Result
			if method == "Exec" {
				result = st.Exec(context.Background(), nil).Read()
			} else {
				result = st.ExecTx(context.Background(), closedTx, nil).Read()
			}
			require.ErrorIs(t, result.Err, ErrTransactionClosed)
			require.Same(t, currentTx, st.cursorTransaction, "closed transaction must be rejected before cursor cleanup")
			require.False(t, currentTx.Closed)
		})
	}
}

func TestStatementCloseCursorAfterExecutionTransactionEnds(t *testing.T) {
	// No wire client is installed: ending the cursor's transaction already
	// closes the server cursor, even if its handle has since been reused.
	conn := &FbConn{}
	closedTx := &FBTransaction{Connection: conn, Handle: 7, Closed: true}
	currentTx := &FBTransaction{Connection: conn, Handle: closedTx.Handle}
	conn.internalTransaction = currentTx
	st := &Statement{
		conn:              conn,
		transaction:       currentTx,
		cursorTransaction: closedTx,
	}

	require.NoError(t, st.CloseCursor(context.Background()))
	require.NoError(t, st.CloseCursor(context.Background()))
	require.Nil(t, st.cursorTransaction)
	require.Same(t, currentTx, st.transaction)
	require.False(t, currentTx.Closed)
}
