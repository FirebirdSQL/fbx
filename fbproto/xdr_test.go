package fbproto

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXDRWriterNumericWrites(t *testing.T) {
	tests := []struct {
		name  string
		write func(*XDRWriter) error
		want  []byte
	}{
		{"int32", func(w *XDRWriter) error { return w.WriteInt32(-1) }, []byte{0xff, 0xff, 0xff, 0xff}},
		{"uint32", func(w *XDRWriter) error { return w.WriteUInt32(0x12345678) }, []byte{0x12, 0x34, 0x56, 0x78}},
		{"int64", func(w *XDRWriter) error { return w.WriteInt64(-1) }, bytes.Repeat([]byte{0xff}, 8)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dst bytes.Buffer
			require.NoError(t, tt.write(NewXDRWriter(&dst)))
			require.Equal(t, tt.want, dst.Bytes())
		})
	}
}

func TestXDRWriterWriteBuffer(t *testing.T) {
	var dst bytes.Buffer
	require.NoError(t, NewXDRWriter(&dst).WriteBuffer([]byte{1, 2, 3}))
	require.Equal(t, []byte{0, 0, 0, 3, 1, 2, 3, 0}, dst.Bytes())
}

func TestXDRWriterWritePadding(t *testing.T) {
	t.Run("nonpositive", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewXDRWriter(&dst)
		require.NoError(t, w.WritePadding(0))
		require.NoError(t, w.WritePadding(-2))
		require.Empty(t, dst.Bytes())
	})
	t.Run("clears scratch", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewXDRWriter(&dst)
		require.NoError(t, w.WriteInt32(0x12345678))
		require.NoError(t, w.WritePadding(3))
		require.Equal(t, []byte{0x12, 0x34, 0x56, 0x78, 0, 0, 0}, dst.Bytes())
	})
	t.Run("long padding", func(t *testing.T) {
		var dst bytes.Buffer
		require.NoError(t, NewXDRWriter(&dst).WritePadding(9))
		require.Equal(t, make([]byte, 9), dst.Bytes())
	})
}

func BenchmarkXDRWriter(b *testing.B) {
	benchmark := func(name string, write func(*XDRWriter) error) {
		b.Run(name, func(b *testing.B) {
			w := NewXDRWriter(io.Discard)
			b.ReportAllocs()
			for b.Loop() {
				if err := write(w); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	benchmark("WriteInt32", func(w *XDRWriter) error { return w.WriteInt32(123) })
	benchmark("WriteUInt32", func(w *XDRWriter) error { return w.WriteUInt32(123) })
	benchmark("WriteInt64", func(w *XDRWriter) error { return w.WriteInt64(123) })
	buffer := []byte{1, 2, 3}
	benchmark("WriteBuffer", func(w *XDRWriter) error { return w.WriteBuffer(buffer) })
	benchmark("WritePadding", func(w *XDRWriter) error { return w.WritePadding(3) })
}
