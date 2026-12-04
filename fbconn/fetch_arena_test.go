package fbconn

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func newFetchTestReader(t *testing.T, fields []fbproto.FieldDescriptor, responses io.Reader, requests io.Writer) *ResultReader {
	conn := newDetachTestConn(&noopConn{})
	conn.client.Rebind(responses, requests)
	return &ResultReader{
		fbConn: conn, ctx: t.Context(), cursorOpened: true,
		boundTransaction:     &FBTransaction{Handle: 1},
		fieldDescriptions:    conn.convertRowDescription(fields),
		statementDescription: &StatementDescription{StatementInfo: &StatementInfo{FieldDescriptors: fields}},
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
	require.Nil(t, rr.bufferedRows)
	require.Nil(t, rr.bufferedCols)
	require.Nil(t, rr.bufferedArena)
}
