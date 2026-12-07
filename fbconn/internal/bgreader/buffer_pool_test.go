package bgreader

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBGReaderReturnsWholeBufferToPool(t *testing.T) {
	r := New(bytes.NewBufferString("abcd"))
	r.Start()
	r.StopAndWait()
	var data [4]byte
	_, err := io.ReadFull(r, data[:1])
	require.NoError(t, err)
	require.Equal(t, 3, r.Buffered())
	require.Equal(t, readBufferSize, cap(*r.current.buf), "partial reads must retain the pooled allocation")
	_, err = io.ReadFull(r, data[1:])
	require.NoError(t, err)
	require.Equal(t, "abcd", string(data[:]))
}
