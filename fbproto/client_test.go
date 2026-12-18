package fbproto

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
)

type benchmarkStreamCodec struct {
	encryptCalls int
}

func (c *benchmarkStreamCodec) Encrypt(dst, src []byte) {
	c.encryptCalls++
	for i := range src {
		dst[i] = src[i] ^ 0xA5
	}
}

func (*benchmarkStreamCodec) Decrypt(dst, src []byte) {
	for i := range src {
		dst[i] = src[i] ^ 0xA5
	}
}

func BenchmarkClientWriteMessage(b *testing.B) {
	enc, err := NewEncoding("UTF8")
	if err != nil {
		b.Fatal(err)
	}
	client := NewClient(bytes.NewReader(nil), io.Discard, enc)
	codec := &benchmarkStreamCodec{}
	client.SetCodec("benchmark", codec)
	msg := &OpExecute{
		Kind:              Op_execute,
		StatementHandle:   1,
		TransactionHandle: 2,
		SQLDataBlr:        []byte{1, 2, 3, 4, 5, 6, 7, 8},
		ProtocolFeatures: ProtocolFeatures{
			OpExecuteHaveTimeout:        true,
			OpExecuteHaveCursorFlags:    true,
			OpExecuteHaveBlobInlineSize: true,
		},
		Timeout:        30,
		CursorFlags:    3,
		InlineBlobSize: 64,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := client.WriteMessage(msg); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(codec.encryptCalls)/float64(b.N), "encrypts/op")
}

type recordingStreamCodec struct {
	calls    int
	chunkLen []int
}

func (c *recordingStreamCodec) Encrypt(dst, src []byte) {
	c.calls++
	c.chunkLen = append(c.chunkLen, len(src))
	for i := range src {
		dst[i] = src[i] ^ 0xA5
	}
}

func (*recordingStreamCodec) Decrypt(dst, src []byte) {
	for i := range src {
		dst[i] = src[i] ^ 0xA5
	}
}

func TestClientWriteMessageBuffersFieldsBeforeEncryption(t *testing.T) {
	enc, err := NewEncoding("UTF8")
	require.NoError(t, err)
	var output bytes.Buffer
	client := NewClient(bytes.NewReader(nil), &output, enc)
	codec := &recordingStreamCodec{}
	client.SetCodec("test", codec)
	msg := &OpExecute{
		Kind:              Op_execute,
		StatementHandle:   1,
		TransactionHandle: 2,
		SQLDataBlr:        []byte{1, 2, 3, 4, 5, 6, 7, 8},
		ProtocolFeatures: ProtocolFeatures{
			OpExecuteHaveTimeout:        true,
			OpExecuteHaveCursorFlags:    true,
			OpExecuteHaveBlobInlineSize: true,
		},
		Timeout:        30,
		CursorFlags:    3,
		InlineBlobSize: 64,
	}
	var plain bytes.Buffer
	require.NoError(t, msg.Write(NewXDRWriter(&plain)))

	require.NoError(t, client.WriteMessage(msg))
	require.Equal(t, 1, codec.calls)
	require.Equal(t, encryptBytes(plain.Bytes()), output.Bytes())
}

func TestClientWriteMessageBoundsEncryptionChunks(t *testing.T) {
	enc, err := NewEncoding("UTF8")
	require.NoError(t, err)
	var output bytes.Buffer
	client := NewClient(bytes.NewReader(nil), &output, enc)
	codec := &recordingStreamCodec{}
	client.SetCodec("test", codec)
	sliceLen := cryptoChunkSize * 2
	msg := &OpPutSlice{
		TransactionHandle: 1,
		ArrayHandle:       2,
		SliceLength:       sliceLen,
		SliceDescriptor:   []byte{1, 2, 3, 4},
		Slice:             bytes.Repeat([]byte{0x5A}, sliceLen),
	}
	var plain bytes.Buffer
	require.NoError(t, msg.Write(NewXDRWriter(&plain)))

	require.NoError(t, client.WriteMessage(msg))
	require.Greater(t, codec.calls, 1)
	for _, chunkLen := range codec.chunkLen {
		require.LessOrEqual(t, chunkLen, cryptoChunkSize)
	}
	require.Equal(t, encryptBytes(plain.Bytes()), output.Bytes())
}

type failingClientMessage struct{}

func (failingClientMessage) Write(x *XDRWriter) error {
	if err := x.WriteInt32(0x12345678); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestClientWriteMessageDiscardsBufferedBytesAfterMessageError(t *testing.T) {
	var output bytes.Buffer
	client := NewClient(bytes.NewReader(nil), &output, nil)
	require.ErrorIs(t, client.WriteMessage(failingClientMessage{}), io.ErrUnexpectedEOF)
	require.NoError(t, client.WriteMessage(&OpPing{}))

	var want bytes.Buffer
	require.NoError(t, (&OpPing{}).Write(NewXDRWriter(&want)))
	require.Equal(t, want.Bytes(), output.Bytes())
}

type failOnceWriter struct {
	inner *bytes.Buffer
	armed bool
}

func (w *failOnceWriter) Write(p []byte) (int, error) {
	if w.armed {
		w.armed = false
		return 0, io.ErrClosedPipe
	}
	return w.inner.Write(p)
}

func TestClientWriteMessageResetsMsgBufAfterFlushError(t *testing.T) {
	var output bytes.Buffer
	transport := &failOnceWriter{inner: &output, armed: true}
	client := NewClient(bytes.NewReader(nil), transport, nil)
	msg := &OpExecute{
		Kind:              Op_execute,
		StatementHandle:   1,
		TransactionHandle: 2,
		SQLDataBlr:        []byte{1, 2, 3, 4},
	}
	require.ErrorIs(t, client.WriteMessage(msg), io.ErrClosedPipe)
	require.Empty(t, output.Bytes())
	require.NoError(t, client.WriteMessage(&OpPing{}))

	var want bytes.Buffer
	require.NoError(t, (&OpPing{}).Write(NewXDRWriter(&want)))
	require.Equal(t, want.Bytes(), output.Bytes())
}

type writeCounter struct {
	writes int
	max    int
}

func (w *writeCounter) Write(p []byte) (int, error) {
	w.writes++
	if len(p) > w.max {
		w.max = len(p)
	}
	return len(p), nil
}

func TestConcurrentWriteMessageKeepsMessagesIntact(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var output bytes.Buffer
	writer := writerFunc(func(p []byte) (int, error) {
		once.Do(func() {
			close(entered)
			<-release
		})
		mu.Lock()
		defer mu.Unlock()
		return output.Write(p)
	})
	client := NewClient(bytes.NewReader(nil), writer, nil)
	slice := bytes.Repeat([]byte{0x5A}, 8192)
	first := &OpPutSlice{
		TransactionHandle: 1,
		ArrayHandle:       2,
		SliceLength:       len(slice),
		SliceDescriptor:   []byte{1, 2, 3, 4},
		Slice:             slice,
	}
	second := &OpPing{}

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- client.WriteMessage(first)
	}()
	<-entered

	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondStarted)
		secondDone <- client.WriteMessage(second)
	}()
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second write goroutine did not start")
	}
	select {
	case err := <-secondDone:
		t.Fatalf("second write finished while the first was blocked: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	close(release)

	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)

	var want bytes.Buffer
	require.NoError(t, first.Write(NewXDRWriter(&want)))
	require.NoError(t, second.Write(NewXDRWriter(&want)))
	require.Equal(t, want.Bytes(), output.Bytes())
}

func TestClientWriteKeepsBufferIntact(t *testing.T) {
	var output writeCounter
	client := NewClient(bytes.NewReader(nil), &output, nil)
	payload := bytes.Repeat([]byte{0x5A}, 8192)
	n, err := client.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Equal(t, 1, output.writes)
	require.Equal(t, len(payload), output.max)
}

func encryptBytes(plain []byte) []byte {
	encrypted := make([]byte, len(plain))
	for i, b := range plain {
		encrypted[i] = b ^ 0xA5
	}
	return encrypted
}

func TestXDRReaderSkipBytes(t *testing.T) {
	for _, size := range []int{1, 3, 4096, 8195} {
		buf := bytes.NewBuffer(append(make([]byte, size), 42))
		r := NewXDRReader(buf)
		require.NoError(t, r.SkipBytes(int64(size)))
		require.Equal(t, []byte{42}, buf.Bytes())
	}
	for _, tc := range []struct {
		available int
		skip      int64
		want      error
	}{
		{0, 3, io.EOF},
		{2, 3, io.ErrUnexpectedEOF},
		{4096, 4097, io.EOF},
		{4097, 4099, io.ErrUnexpectedEOF},
	} {
		r := NewXDRReader(bytes.NewBuffer(make([]byte, tc.available)))
		require.ErrorIs(t, r.SkipBytes(tc.skip), tc.want)
	}
	r := NewXDRReader(iotest.ErrReader(io.ErrClosedPipe))
	require.NoError(t, r.SkipBytes(0))
	require.NoError(t, r.SkipBytes(-1))
	require.ErrorIs(t, r.SkipPadding(1), io.ErrClosedPipe)
}

func BenchmarkXDRReaderSkipPadding(b *testing.B) {
	var buf bytes.Buffer
	r := NewXDRReader(&buf)
	b.ReportAllocs()
	for b.Loop() {
		buf.Reset()
		buf.WriteString("\x00\x00\x00")
		if err := r.SkipPadding(1); err != nil {
			b.Fatal(err)
		}
	}
}

func TestXDRReaderBufferLengths(t *testing.T) {
	methods := []struct {
		name     string
		prefixed bool
		padded   bool
		read     func(*XDRReader, int) ([]byte, error)
	}{
		{"ReadBytes", false, false, func(r *XDRReader, n int) ([]byte, error) { return r.ReadBytes(int64(n)) }},
		{"ReadBufferLen", false, true, func(r *XDRReader, n int) ([]byte, error) { return r.ReadBufferLen(int64(n)) }},
		{"ReadBuffer", true, true, func(r *XDRReader, _ int) ([]byte, error) { return r.ReadBuffer() }},
		{"ReadBufferIntoNil", true, true, func(r *XDRReader, _ int) ([]byte, error) { return r.ReadBufferInto(nil) }},
		{"ReadBufferInto", true, true, func(r *XDRReader, _ int) ([]byte, error) {
			dst := make([]byte, 8)
			return r.ReadBufferInto(&dst)
		}},
	}
	for _, method := range methods {
		t.Run(method.name, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				length int
				data   []byte
			}{
				{"negative", -1, []byte{1, 2, 3, 4}},
				{"min_int32", math.MinInt32, []byte{1, 2, 3, 4}},
				{"empty", 0, []byte{}},
				{"value", 3, []byte("abc")},
				{"aligned", 4, []byte("abcd")},
				{"truncated", 3, []byte("ab")},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var input bytes.Buffer
					w := NewXDRWriter(&input)
					if method.prefixed {
						require.NoError(t, w.WriteInt32(tc.length))
					}
					input.Write(tc.data)
					valid := tc.length >= 0 && tc.length == len(tc.data)
					if valid {
						if method.padded {
							input.Write(make([]byte, (4-tc.length)&3))
						}
						require.NoError(t, w.WriteInt32(42))
					}
					r := NewXDRReader(&input)
					value, err := method.read(r, tc.length)
					switch {
					case tc.length < 0:
						require.ErrorContains(t, err, "invalid buffer length")
						require.Nil(t, value)
						require.Equal(t, tc.data, input.Bytes(), "must not read payload after an invalid length")
					case !valid:
						require.ErrorIs(t, err, io.ErrUnexpectedEOF)
					default:
						require.NoError(t, err)
						require.Equal(t, tc.data, value)
						next, err := r.ReadInt32()
						require.NoError(t, err)
						require.Equal(t, 42, next, "padding must not consume the next value")
					}
				})
			}
			if method.prefixed {
				t.Run("truncated_prefix", func(t *testing.T) {
					_, err := method.read(NewXDRReader(bytes.NewBuffer([]byte{0, 0, 0})), 0)
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				})
			}
			if method.padded {
				t.Run("truncated_padding", func(t *testing.T) {
					var input bytes.Buffer
					if method.prefixed {
						require.NoError(t, NewXDRWriter(&input).WriteInt32(1))
					}
					input.Write([]byte{'a', 0})
					_, err := method.read(NewXDRReader(&input), 1)
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				})
			}
		})
	}
}

func TestWriteCustomPadding(t *testing.T) {
	for _, tc := range []struct {
		length int
		value  byte
	}{
		{0, ' '},
		{17, ' '},
		{17, 0},
		{17, 'x'},
		{paddingBlockSize, ' '},
		{2*paddingBlockSize + 3, 0},
	} {
		t.Run(fmt.Sprintf("length=%d/byte=%d", tc.length, tc.value), func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			err := NewXDRWriter(&buf).WriteCustomPadding(tc.length, tc.value)
			require.NoError(t, err)
			require.True(t, bytes.Equal(bytes.Repeat([]byte{tc.value}, tc.length), buf.Bytes()), "unexpected padding bytes")
		})
	}
}

type paddingErrorWriter struct {
	calls int
}

func (w *paddingErrorWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 2 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestWriteCustomPaddingStopsOnWriteError(t *testing.T) {
	w := &paddingErrorWriter{}
	err := NewXDRWriter(w).WriteCustomPadding(3*paddingBlockSize, ' ')
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Equal(t, 2, w.calls)
}

func TestWriteRowDataUsesActualCharLength(t *testing.T) {
	fields := []FieldDescriptor{
		{Type: SQL_TYPE_TEXT, Subtype: 4, Length: 12},
		{Type: SQL_TYPE_LONG, Length: 4},
	}
	var buf bytes.Buffer
	require.NoError(t, WriteRowData(NewXDRWriter(&buf), fields, [][]byte{[]byte("abc"), {0, 0, 0, 42}}))
	require.Equal(t, []byte{
		0, 0, 0, 0,
		'a', 'b', 'c', ' ',
		0, 0, 0, 42,
	}, buf.Bytes())
}

func TestWriteBatchRowDataValueCount(t *testing.T) {
	fields := []FieldDescriptor{{Type: SQL_TYPE_TEXT, Subtype: CS_BINARY, Length: 5}}
	for _, tc := range []struct {
		name   string
		values [][]byte
	}{
		{"missing", nil},
		{"empty", [][]byte{}},
		{"extra", [][]byte{[]byte("abc"), []byte("extra")}},
		{"extra null", [][]byte{[]byte("abc"), nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.NewBufferString("prefix")
			err := WriteBatchRowData(NewXDRWriter(buf), fields, tc.values)
			require.ErrorContains(t, err, "batch values count mismatch")
			require.Equal(t, "prefix", buf.String(), "invalid value count must not write row data")
		})
	}
}

func TestReadRowDataVaryingLength(t *testing.T) {
	fields := []FieldDescriptor{{Type: SQL_TYPE_VARYING, Length: 8}, {Type: SQL_TYPE_LONG}}
	var scratch rowScratch
	for _, tc := range []struct {
		name   string
		length int
		data   []byte
	}{
		{"negative", -1, nil},
		{"min_int32", math.MinInt32, nil},
		{"value", 3, []byte("abc")},
		{"empty", 0, []byte{}},
		{"truncated", 3, []byte("ab")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input bytes.Buffer
			w := NewXDRWriter(&input)
			require.NoError(t, w.WriteInt32(0))
			require.NoError(t, w.WriteInt32(tc.length))
			input.Write(tc.data)
			valid := tc.length >= 0 && tc.length == len(tc.data)
			if valid {
				input.Write(make([]byte, (4-tc.length)&3))
				require.NoError(t, w.WriteInt32(42))
			}
			row, err := ReadRowData(NewXDRReader(&input), fields, &scratch)
			switch {
			case tc.length < 0:
				require.ErrorContains(t, err, "invalid row field length")
				require.Nil(t, row)
			case !valid:
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			default:
				require.NoError(t, err)
				require.Equal(t, [][]byte{tc.data, {0, 0, 0, 42}}, row.RowData)
				require.Zero(t, input.Len())
			}
		})
	}
}

func TestReadSliceLengths(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dataType uint32
		length   int
		words    []int
		want     []byte
		wantErr  string
	}{
		{"negative_fixed", Isc_blr_long, 4, []int{-1, -1}, nil, "invalid p_slr_length"},
		{"negative_varying", Isc_blr_varying, 8, []int{-1, -1}, nil, "invalid p_slr_length"},
		{"min_int32", Isc_blr_long, 4, []int{math.MinInt32, math.MinInt32}, nil, "invalid p_slr_length"},
		{"negative_second_length", Isc_blr_long, 4, []int{4, -1}, nil, "invalid slice length"},
		{"mismatched", Isc_blr_long, 4, []int{4, 8}, nil, "not equal"},
		{"negative_element", Isc_blr_varying, 8, []int{10, 10, -1}, nil, "invalid buffer length"},
		{"empty_fixed", Isc_blr_long, 4, []int{0, 0}, []byte{}, ""},
		{"empty_varying", Isc_blr_varying, 8, []int{0, 0}, []byte{}, ""},
		{"fixed", Isc_blr_long, 4, []int{4, 4, 42}, []byte{0, 0, 0, 42}, ""},
		{"varying", Isc_blr_varying, 8, []int{10, 10, 1, 0x61000000}, []byte{0, 0, 0, 1, 'a'}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input bytes.Buffer
			w := NewXDRWriter(&input)
			require.NoError(t, w.WriteInt32(Op_slice_response))
			for _, n := range tc.words {
				require.NoError(t, w.WriteInt32(n))
			}
			msg, err := NewClient(&input, io.Discard, nil).ReadSlice(tc.dataType, tc.length)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, msg)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, msg.(*OpSliceResponse).SliceData)
			require.Zero(t, input.Len())
		})
	}
}

func TestReadSliceConvertsFailedResponseToErrorResponse(t *testing.T) {
	t.Parallel()

	var input bytes.Buffer
	w := NewXDRWriter(&input)
	require.NoError(t, w.WriteInt32(Op_response))
	require.NoError(t, w.WriteInt32(7))
	require.NoError(t, w.WriteInt64(11))
	require.NoError(t, w.WriteBuffer(nil))
	require.NoError(t, w.WriteInt32(Isc_arg_gds))
	require.NoError(t, w.WriteInt32(Isc_att_shutdown))
	require.NoError(t, w.WriteInt32(Isc_arg_end))

	encoding, err := NewEncoding("UTF8")
	require.NoError(t, err)
	client := NewClient(&input, io.Discard, encoding)

	msg, err := client.ReadSlice(0, 0)
	require.NoError(t, err)

	response, ok := msg.(*ErrorResponse)
	require.True(t, ok)
	require.Equal(t, 7, response.Object)
	require.EqualValues(t, 11, response.BlobId)
	require.Equal(t, []int{Isc_att_shutdown}, response.GdsCodes)
}
