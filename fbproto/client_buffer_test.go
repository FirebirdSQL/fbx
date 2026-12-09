package fbproto

import (
	"bytes"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestClientBufferedReadsAcrossRebind(t *testing.T) {
	for _, tt := range []struct {
		name              string
		encrypt, compress bool
	}{
		{"encrypted", true, false},
		{"compressed", false, true},
		{"encrypted and compressed", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configure := func(c *Client) {
				if tt.encrypt {
					c.SetCodec("test", &xorStreamCodec{key: []byte("read buffer")})
				}
				if tt.compress {
					require.NoError(t, c.EnableCompression())
				}
			}
			var first, second bytes.Buffer
			w := NewClient(nil, &first, nil)
			require.NoError(t, w.xdrWriter.WriteInt32(42))
			configure(w)
			require.NoError(t, w.xdrWriter.WriteInt32(Op_dummy))
			require.NoError(t, w.xdrWriter.WriteInt32(123))
			_, err := w.Write([]byte{0x11, 0x22})
			require.NoError(t, err)
			require.NoError(t, w.Flush())
			w.Rebind(nil, &second)
			_, err = w.Write([]byte{0x33, 0x44})
			require.NoError(t, err)
			payload := bytes.Repeat([]byte("next transport"), 2000)
			require.NoError(t, w.xdrWriter.WriteBuffer(payload))
			require.NoError(t, w.CloseCompression())

			// Both the negotiation word and the encoded response are already on the wire.
			var source io.Reader = &first
			if !tt.compress {
				// The old transport returns its final encrypted bytes and EOF together.
				source = iotest.DataErrReader(source)
			}
			r := NewClient(source, io.Discard, nil)
			word, err := r.xdrReader.ReadInt32()
			require.NoError(t, err)
			require.Equal(t, 42, word)
			configure(r)
			r.BufferReads()
			msg, err := r.ReadMessage()
			require.NoError(t, err)
			require.IsType(t, &OpDummy{}, msg)
			require.True(t, r.HasBufferedData())
			r.Rebind(&second, io.Discard)
			r.BufferReads()
			var saved [4]byte
			_, err = io.ReadFull(r, saved[:])
			require.NoError(t, err)
			require.Equal(t, [4]byte{0, 0, 0, 123}, saved)
			word, err = r.xdrReader.ReadInt32()
			require.NoError(t, err)
			require.Equal(t, 0x11223344, word)
			data, err := r.xdrReader.ReadBuffer()
			require.NoError(t, err)
			require.Equal(t, payload, data)
			require.False(t, r.HasBufferedData())
			require.NoError(t, r.CloseCompression())
		})
	}
}

func TestRebindPreservesErrorWhenOnlyWriterChanges(t *testing.T) {
	for _, name := range []string{"pointer reader", "function reader", "value reader"} {
		t.Run(name, func(t *testing.T) {
			r := iotest.DataErrReader(bytes.NewReader([]byte{0, 0, 0, 1, 0x11, 0x22}))
			switch name {
			case "function reader":
				r = readerFunc(r.Read)
			case "value reader":
				r = struct {
					io.Reader
					Schema [0]struct{ Columns []string }
				}{Reader: r}
			}
			c := NewClient(r, io.Discard, nil)
			c.SetCodec("test", &xorStreamCodec{key: []byte{0}})
			c.BufferReads()
			word, err := c.xdrReader.ReadInt32()
			require.NoError(t, err)
			require.Equal(t, 1, word)
			require.Equal(t, name == "pointer reader", c.HasBufferedData())

			c.Rebind(r, new(bytes.Buffer))
			var tail [4]byte
			n, err := c.Read(tail[:])
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, []byte{0x11, 0x22}, tail[:n])
		})
	}
}

func TestClientDecryptsXDRInBlocks(t *testing.T) {
	const words = 4096
	c := NewClient(bytes.NewReader(make([]byte, 4*words)), io.Discard, nil)
	codec := &xorStreamCodec{key: []byte{0}}
	c.SetCodec("test", codec)
	c.BufferReads()
	for range words {
		if _, err := c.xdrReader.ReadInt32(); err != nil {
			t.Fatal(err)
		}
	}
	if calls := codec.decryptCalls; calls == 0 || calls > 4 {
		t.Fatalf("decrypt calls for %d XDR words = %d, want 1 to 4", words, calls)
	}
}

func TestConcurrentBufferedReads(t *testing.T) {
	r, w := io.Pipe()
	t.Cleanup(func() { _ = r.Close() })
	t.Cleanup(func() { _ = w.Close() })
	c := NewClient(iotest.DataErrReader(r), io.Discard, nil)
	c.SetCodec("test", &xorStreamCodec{key: []byte{0}})
	c.BufferReads()
	var got [2]byte
	ready := make(chan struct{}, len(got))
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			ready <- struct{}{}
			if n, err := c.Read(got[i : i+1]); n != 1 || err != nil {
				t.Errorf("Read returned (%d, %v), want (1, nil)", n, err)
			}
		})
	}
	for range got {
		<-ready
	}
	_, err := w.Write([]byte{1, 2, 3}) // The last byte starts a truncated XDR word.
	require.NoError(t, err)
	require.NoError(t, w.Close())
	wg.Wait()
	slices.Sort(got[:])
	require.Equal(t, [2]byte{1, 2}, got)
	_, err = c.xdrReader.ReadInt32()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = c.xdrReader.ReadInt32()
	require.ErrorIs(t, err, io.EOF)
}

func TestCloseCompressionWithBufferedData(t *testing.T) {
	var wire bytes.Buffer
	w := NewClient(nil, &wire, nil)
	require.NoError(t, w.EnableCompression())
	t.Cleanup(func() { require.NoError(t, w.CloseCompression()) })
	require.NoError(t, w.xdrWriter.WriteInt32(42))
	require.NoError(t, w.xdrWriter.WriteInt64(123))
	require.NoError(t, w.Flush())
	r := NewClient(&wire, io.Discard, nil)
	require.NoError(t, r.EnableCompression())
	word, err := r.xdrReader.ReadInt32()
	require.NoError(t, err)
	require.Equal(t, 42, word)
	n, err := r.Read(nil)
	require.NoError(t, err)
	require.Zero(t, n)
	require.True(t, r.HasBufferedData())
	r.BufferReads()
	_, err = r.xdrReader.ReadInt32()
	require.NoError(t, err)
	require.True(t, r.HasBufferedData())
	require.NoError(t, r.CloseCompression())
	require.False(t, r.HasBufferedData())
	_, err = r.xdrReader.ReadInt32()
	require.ErrorIs(t, err, net.ErrClosed)
}
