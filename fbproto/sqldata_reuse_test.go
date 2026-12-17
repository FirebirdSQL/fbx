package fbproto

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReceiveRowValuesPreservesHeaderOwnership(t *testing.T) {
	narrow := []FieldDescriptor{{Type: SQL_TYPE_VARYING, Name: "narrow"}}
	wide := []FieldDescriptor{
		{Type: SQL_TYPE_LONG},
		{Type: SQL_TYPE_TEXT, Length: 3},
		{Type: SQL_TYPE_VARYING},
		{Type: SQL_TYPE_VARYING},
		{Type: SQL_TYPE_LONG},
		{Type: SQL_TYPE_LONG},
		{Type: SQL_TYPE_LONG},
		{Type: SQL_TYPE_LONG},
		{Type: SQL_TYPE_LONG},
		{Type: SQL_TYPE_VARYING},
	}
	wideValues := [][]byte{{0, 0, 0, 42}, []byte("abc"), {}, []byte("value"), nil, nil, nil, nil, nil, []byte("last")}
	// Cross both byte and XDR padding boundaries in the null bitmap.
	for len(wide) < 65 {
		wide = append(wide, FieldDescriptor{Type: SQL_TYPE_LONG})
		wideValues = append(wideValues, nil)
	}
	wideValues[64] = []byte{0, 0, 0, 99}
	var wire bytes.Buffer
	w := NewXDRWriter(&wire)
	writeRow := func(fields []FieldDescriptor, values [][]byte) {
		require.NoError(t, WriteRowData(w, fields, values))
		require.NoError(t, w.WriteInt32(Op_fetch_response))
		require.NoError(t, w.WriteInt32(0))
		require.NoError(t, w.WriteInt32(1))
	}
	writeRow(narrow, [][]byte{[]byte("first")})
	writeRow(wide, wideValues)
	writeRow(narrow, [][]byte{nil})
	writeRow(wide, wideValues)
	writeRow(narrow, [][]byte{[]byte("last")})
	c := NewClient(&wire, io.Discard, nil)

	first, _, err := c.ReceiveSQLData(narrow)
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("first")}, first.RowData)
	firstNulls := first.Nulls
	firstCount := firstNulls.Count()

	values, msg, err := c.ReceiveRowValues(wide)
	require.NoError(t, err)
	require.Equal(t, &OpFetchResponse{Messages: 1}, msg)
	require.Equal(t, wideValues, values)

	values, _, err = c.ReceiveRowValues(narrow)
	require.NoError(t, err)
	require.Equal(t, [][]byte{nil}, values)

	second, _, err := c.ReceiveSQLData(wide)
	require.NoError(t, err)
	require.Equal(t, wideValues, second.RowData)
	require.Len(t, second.Nulls.Buf(), 9)
	require.True(t, second.Nulls.Get(8))
	require.False(t, second.Nulls.Get(9))
	require.True(t, second.Nulls.Get(63))
	require.False(t, second.Nulls.Get(64))
	secondCount := second.Nulls.Count()
	require.NotSame(t, first, second)
	require.NotSame(t, firstNulls, second.Nulls)
	require.Same(t, firstNulls, first.Nulls)
	require.Len(t, first.RowData, 1)
	require.Equal(t, narrow, first.RowDescriptor)
	require.Equal(t, firstCount, first.Nulls.Count())

	values, _, err = c.ReceiveRowValues(narrow)
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("last")}, values)
	require.Len(t, second.RowData, len(wide))
	require.Equal(t, wide, second.RowDescriptor)
	require.Equal(t, secondCount, second.Nulls.Count())
	require.Zero(t, wire.Len())
}

func TestReadRowDataWithoutScratchOwnsRows(t *testing.T) {
	fields := []FieldDescriptor{{Type: SQL_TYPE_VARYING}}
	var wire bytes.Buffer
	w := NewXDRWriter(&wire)
	require.NoError(t, WriteRowData(w, fields, [][]byte{[]byte("first")}))
	require.NoError(t, WriteRowData(w, fields, [][]byte{[]byte("second")}))

	r := NewXDRReader(&wire)
	first, err := ReadRowData(r, fields, nil)
	require.NoError(t, err)
	second, err := ReadRowData(r, fields, nil)
	require.NoError(t, err)
	require.NotSame(t, first, second)
	require.NotSame(t, first.Nulls, second.Nulls)
	require.Equal(t, [][]byte{[]byte("first")}, first.RowData)
	require.Equal(t, [][]byte{[]byte("second")}, second.RowData)
	second.Nulls.Set(0)
	require.False(t, first.Nulls.Get(0))
}

func TestReceiveRowValuesReadError(t *testing.T) {
	fields := []FieldDescriptor{{Type: SQL_TYPE_LONG}}
	var wire bytes.Buffer
	w := NewXDRWriter(&wire)
	require.NoError(t, WriteRowData(w, fields, [][]byte{{0, 0, 0, 42}}))
	require.NoError(t, w.WriteInt32(Op_fetch_response))
	require.NoError(t, w.WriteInt32(0))
	// A complete row followed by an incomplete response must not be returned
	// as a successful read.
	c := NewClient(&wire, io.Discard, nil)
	row, msg, err := c.ReceiveRowValues(fields)
	require.ErrorIs(t, err, io.EOF)
	require.Nil(t, row)
	require.Nil(t, msg)
}
