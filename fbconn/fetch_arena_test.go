package fbconn

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"testing"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func newFetchTestReader(t testing.TB, fields []fbproto.FieldDescriptor, responses io.Reader, requests io.Writer) *ResultReader {
	conn := newDetachTestConn(&noopConn{})
	conn.client.Rebind(responses, requests)
	return &ResultReader{
		fbConn: conn, ctx: t.Context(), cursorOpened: true,
		boundTransaction:     &FBTransaction{Handle: 1},
		fieldDescriptions:    conn.convertRowDescription(fields),
		statementDescription: &StatementDescription{StatementInfo: &StatementInfo{FieldDescriptors: fields}},
	}
}

// BenchmarkFetchBufferedRows measures decoding and buffering complete fetch
// batches without network or server execution time.
func BenchmarkFetchBufferedRows(b *testing.B) {
	for _, tc := range []struct {
		rows, cols, batch int
	}{
		{1, 1, 1},
		{400, 1, 400},
		{1000, 10, 400},
		{100, 10, 16},
		{100, 10, 1},
	} {
		b.Run(fmt.Sprintf("rows=%d/cols=%d/batch=%d", tc.rows, tc.cols, tc.batch), func(b *testing.B) {
			fields := make([]fbproto.FieldDescriptor, tc.cols)
			values := make([][]byte, tc.cols)
			for i := range fields {
				if i%2 == 0 {
					fields[i] = fbproto.FieldDescriptor{Type: fbproto.SQL_TYPE_LONG, Length: 4}
					values[i] = []byte{0, 0, 0, 42}
				} else {
					fields[i] = fbproto.FieldDescriptor{Type: fbproto.SQL_TYPE_VARYING, Length: 32}
					values[i] = []byte("fetch value")
				}
			}
			var wire bytes.Buffer
			w := fbproto.NewXDRWriter(&wire)
			writeResponse := func(status, messages int) {
				for _, v := range []int{fbproto.Op_fetch_response, status, messages} {
					require.NoError(b, w.WriteInt32(v))
				}
			}
			for i := 0; i < tc.rows; i++ {
				writeResponse(0, 1)
				require.NoError(b, fbproto.WriteRowData(w, fields, values))
				if (i+1)%tc.batch == 0 {
					writeResponse(0, 0)
				}
			}
			// A full batch ends with status 0. If it contains the last row,
			// the next Fetch receives the end-of-cursor response.
			writeResponse(100, 0)

			var input bytes.Reader
			template := newFetchTestReader(b, fields, &input, io.Discard)
			template.fbConn.config.FetchBatchSize = tc.batch
			b.ReportAllocs()
			for b.Loop() {
				input.Reset(wire.Bytes())
				rr := *template
				rows := 0
				for rr.NextRow() {
					rows++
				}
				if rr.err != nil || rows != tc.rows || input.Len() != 0 {
					b.Fatalf("fetch returned %d rows, %d unread bytes, error: %v", rows, input.Len(), rr.err)
				}
			}
		})
	}
}

func TestFetchBuffersRowsBeforeReadingArrays(t *testing.T) {
	fields := []fbproto.FieldDescriptor{
		{Type: fbproto.SQL_TYPE_VARYING}, {Type: fbproto.SQL_TYPE_ARRAY},
		{Type: fbproto.SQL_TYPE_VARYING}, {Type: fbproto.SQL_TYPE_ARRAY},
	}
	var wire bytes.Buffer
	w := fbproto.NewXDRWriter(&wire)
	writeInts := func(values ...int) {
		for _, v := range values {
			require.NoError(t, w.WriteInt32(v))
		}
	}
	writeRow := func(values ...[]byte) { require.NoError(t, fbproto.WriteRowData(w, fields, values)) }
	id := func(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }
	long := bytes.Repeat([]byte("x"), 1024)

	writeInts(fbproto.Op_fetch_response, 0, 1)
	writeRow([]byte("first"), id(1), []byte{}, id(2))
	writeInts(fbproto.Op_fetch_response, 0, 1)
	writeRow(long, id(3), []byte("second"), nil)
	writeInts(fbproto.Op_fetch_response, 0, 0)
	for _, v := range []int{11, 22, 33} {
		writeInts(fbproto.Op_slice_response, 8, 8, v, v+1)
	}
	writeInts(fbproto.Op_fetch_response, 0, 1)
	writeRow(nil, nil, []byte("third"), id(4))
	writeInts(fbproto.Op_fetch_response, 100, 0)
	writeInts(fbproto.Op_slice_response, 8, 8, 44, 45)

	var requests bytes.Buffer
	rr := newFetchTestReader(t, fields, &wire, &requests)
	array := &Array{TypeId: fbproto.SQL_TYPE_LONG, BlrTypeId: fbproto.Isc_blr_long, Length: 4, Dimensions: []map[string]int{{"Lower": 1, "Upper": 2}}}
	rr.fieldDescriptions[1].ArrayData, rr.fieldDescriptions[3].ArrayData = array, array

	for _, want := range [][][]byte{
		{[]byte("first"), {0, 0, 0, 11, 0, 0, 0, 12}, {}, {0, 0, 0, 22, 0, 0, 0, 23}},
		{long, {0, 0, 0, 33, 0, 0, 0, 34}, []byte("second"), nil},
		{nil, nil, []byte("third"), {0, 0, 0, 44, 0, 0, 0, 45}},
	} {
		require.True(t, rr.NextRow(), "fetch error: %v", rr.err)
		require.Equal(t, want, rr.Values())
	}
	require.False(t, rr.NextRow())
	require.NoError(t, rr.err)
	require.EqualValues(t, 3, rr.rowsFetched)

	slice := fbproto.OpGetSlice{TransactionHandle: 1, SliceLength: 8, SliceDescriptor: array.generateSDL(array.Dimensions)}
	remaining := requests.Bytes()
	for handle := int64(1); handle <= 4; handle++ {
		var expected bytes.Buffer
		slice.ArrayHandle = handle
		require.NoError(t, slice.Write(fbproto.NewXDRWriter(&expected)))
		_, tail, found := bytes.Cut(remaining, expected.Bytes())
		require.True(t, found, "missing or out-of-order GetSlice for ARRAY %d", handle)
		remaining = tail
	}
}

func TestFetchDiscardsPartialBatchOnError(t *testing.T) {
	fields := []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_VARYING}}
	var wire bytes.Buffer
	w := fbproto.NewXDRWriter(&wire)
	for range 2 {
		for _, v := range []int{fbproto.Op_fetch_response, 0, 1} {
			require.NoError(t, w.WriteInt32(v))
		}
		require.NoError(t, fbproto.WriteRowData(w, fields, [][]byte{[]byte("partial")}))
	}
	require.NoError(t, retryTestResponse(w, fbproto.Isc_dsql_error))

	rr := newFetchTestReader(t, fields, &wire, io.Discard)
	require.False(t, rr.NextRow())
	var fbErr *FbError
	require.ErrorAs(t, rr.err, &fbErr)
	require.Nil(t, rr.Values())
	require.Zero(t, rr.bufferedRowCount)
	require.Nil(t, rr.bufferedCols)
	require.Nil(t, rr.bufferedArena)
}

func TestDrainCurrentFetchCountsRows(t *testing.T) {
	fields := []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_LONG}}
	var wire bytes.Buffer
	w := fbproto.NewXDRWriter(&wire)
	for _, row := range []struct {
		value            []byte
		status, messages int
	}{
		{[]byte{0, 0, 0, 1}, 0, 1},
		{nil, 100, 0},
	} {
		require.NoError(t, fbproto.WriteRowData(w, fields, [][]byte{row.value}))
		for _, n := range []int{fbproto.Op_fetch_response, row.status, row.messages} {
			require.NoError(t, w.WriteInt32(n))
		}
	}

	rr := newFetchTestReader(t, fields, &wire, io.Discard)
	rr.fetchResp = &fbproto.OpFetchResponse{Messages: 1}
	rr.drainCurrentFetch()
	require.NoError(t, rr.err)
	require.EqualValues(t, 2, rr.rowsFetched)
	require.True(t, rr.eoc)
	require.Empty(t, rr.bufferedCols)
	require.Zero(t, rr.bufferedRowCount)
	require.Zero(t, wire.Len())
}
