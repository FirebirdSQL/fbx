package bgreader_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firebirdsql/fbx/fbconn/internal/bgreader"
	"github.com/stretchr/testify/require"
)

func TestBGReaderReadWhenStopped(t *testing.T) {
	r := bytes.NewReader([]byte("foo bar baz"))
	bgr := bgreader.New(r)
	buf, err := io.ReadAll(bgr)
	require.NoError(t, err)
	require.Equal(t, []byte("foo bar baz"), buf)
}

func TestBGReaderReadWhenStoppedBuffersDataAndError(t *testing.T) {
	for _, wantErr := range []error{io.EOF, errors.New("read failed after data")} {
		t.Run(wantErr.Error(), func(t *testing.T) {
			r := &mockReader{readFuncs: []mockReadFunc{
				func([]byte) (int, error) { return 0, nil },
				func(p []byte) (int, error) { return copy(p, "abcd"), wantErr },
			}}
			bgr := bgreader.New(r)
			var buf [2]byte
			n, err := bgr.Read(buf[:])
			require.NoError(t, err)
			require.Zero(t, n)

			n, err = bgr.Read(buf[:])
			require.NoError(t, err)
			require.Equal(t, "ab", string(buf[:n]))
			require.Equal(t, 2, bgr.Buffered())

			n, err = bgr.Read(buf[:])
			require.ErrorIs(t, err, wantErr)
			require.Equal(t, "cd", string(buf[:n]))
			require.Zero(t, bgr.Buffered())
		})
	}
}

func TestBGReaderEmptyReadDoesNotReadTransport(t *testing.T) {
	r := &mockReader{readFuncs: []mockReadFunc{
		func([]byte) (int, error) { t.Fatal("empty Read reached transport"); return 0, nil },
	}}
	bgr := bgreader.New(r)
	n, err := bgr.Read(nil)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Zero(t, bgr.Buffered())
}

func TestBGReaderLargeReadUsesCallerBuffer(t *testing.T) {
	buf := make([]byte, 32768)
	r := &mockReader{readFuncs: []mockReadFunc{
		func(p []byte) (int, error) {
			require.Equal(t, len(buf), len(p))
			require.Same(t, &buf[0], &p[0])
			return copy(p, "data"), nil
		},
	}}
	bgr := bgreader.New(r)
	n, err := bgr.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "data", string(buf[:n]))
	require.Zero(t, bgr.Buffered())
}

func TestBGReaderReadWhenStarted(t *testing.T) {
	r := bytes.NewReader([]byte("foo bar baz"))
	bgr := bgreader.New(r)
	bgr.Start()
	buf, err := io.ReadAll(bgr)
	require.NoError(t, err)
	require.Equal(t, []byte("foo bar baz"), buf)
}

type mockReadFunc func(p []byte) (int, error)

type mockReader struct {
	readFuncs []mockReadFunc
}

func (r *mockReader) Read(p []byte) (int, error) {
	if len(r.readFuncs) == 0 {
		return 0, io.EOF
	}

	fn := r.readFuncs[0]
	r.readFuncs = r.readFuncs[1:]

	return fn(p)
}

func TestBGReaderReadWaitsForBackgroundRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		t.Cleanup(func() { _ = writer.Close() })
		bgr := bgreader.New(reader)
		bgr.Start()
		type result struct {
			data string
			err  error
		}
		done := make(chan result, 3)
		for range 3 {
			go func() {
				var buf [3]byte
				n, err := bgr.Read(buf[:])
				done <- result{string(buf[:n]), err}
			}()
		}
		synctest.Wait()
		require.Empty(t, done)
		_, err := io.WriteString(writer, "foo")
		require.NoError(t, err)
		require.Equal(t, result{data: "foo"}, <-done)
		synctest.Wait()
		require.Empty(t, done)
		require.NoError(t, writer.Close())
		for range 2 {
			require.Equal(t, result{err: io.EOF}, <-done)
		}
	})
}

func TestBGReaderErrorWhenStarted(t *testing.T) {
	readErr := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT}
	rr := &mockReader{
		readFuncs: []mockReadFunc{
			func(p []byte) (int, error) { return copy(p, []byte("foo")), nil },
			func(p []byte) (int, error) { return copy(p, []byte("bar")), nil },
			func(p []byte) (int, error) { return copy(p, []byte("baz")), readErr },
		},
	}

	bgr := bgreader.New(rr)
	bgr.Start()
	buf, err := io.ReadAll(bgr)
	require.Equal(t, []byte("foobarbaz"), buf)
	require.ErrorIs(t, err, readErr)
}

func TestBGReaderReadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer func() { _ = conn.Close() }()
		r := bgreader.New(conn)
		r.Start()
		done := make(chan error, 1)
		go func() {
			_, err := r.Read(make([]byte, 1))
			done <- err
		}()
		synctest.Wait()

		require.NoError(t, conn.SetReadDeadline(time.Now()))
		require.ErrorIs(t, <-done, os.ErrDeadlineExceeded)

		r.Start()
		synctest.Wait()
		require.EqualValues(t, bgreader.StatusStopped, r.Status())
		require.NoError(t, conn.SetReadDeadline(time.Time{}))
		require.NoError(t, peer.Close())
		_, err := r.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestBGReaderTimeoutWithData(t *testing.T) {
	r := bgreader.New(&mockReader{readFuncs: []mockReadFunc{
		func(p []byte) (int, error) { return copy(p, "abcd"), fmt.Errorf("read: %w", os.ErrDeadlineExceeded) },
		func(p []byte) (int, error) { return copy(p, "ef"), io.EOF },
	}})
	r.Start()
	var buf [2]byte
	for _, want := range []string{"ab", "cd"} {
		n, err := r.Read(buf[:])
		require.NoError(t, err)
		require.Equal(t, want, string(buf[:n]))
	}
	n, err := r.Read(buf[:])
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, "ef", string(buf[:n]))
}

func TestBGReaderErrorWhenStopped(t *testing.T) {
	rr := &mockReader{
		readFuncs: []mockReadFunc{
			func(p []byte) (int, error) { return copy(p, []byte("foo")), nil },
			func(p []byte) (int, error) { return copy(p, []byte("bar")), nil },
			func(p []byte) (int, error) { return copy(p, []byte("baz")), errors.New("oops") },
		},
	}

	bgr := bgreader.New(rr)
	buf, err := io.ReadAll(bgr)
	require.Equal(t, []byte("foobarbaz"), buf)
	require.EqualError(t, err, "oops")
}

type numberReader struct {
	v   uint8
	rng *rand.Rand
}

func (nr *numberReader) Read(p []byte) (int, error) {
	// Let Start and Stop run while a transport read is in progress.
	runtime.Gosched()
	n := nr.rng.IntN(len(p) + 1)
	for i := 0; i < n; i++ {
		p[i] = nr.v
		nr.v++
	}

	return n, nil
}

// TestBGReaderStress stress tests BGReader by reading a lot of bytes in random sizes while randomly starting and
// stopping the background worker from other goroutines.
func TestBGReaderStress(t *testing.T) {
	const size = 1_000_000
	nr := &numberReader{rng: rand.New(rand.NewPCG(0, 0))}
	bgr := bgreader.New(io.LimitReader(nr, size))
	var controls sync.WaitGroup
	t.Cleanup(func() {
		controls.Wait()
		bgr.StopAndWait()
	})

	bytesRead := 0
	var expected uint8
	buf := make([]byte, 10_000)
	rng := rand.New(rand.NewPCG(0, 0))

	bgr.Start()
	for bytesRead < size {
		randomNumber := rng.IntN(100)
		switch {
		case randomNumber < 10:
			controls.Go(bgr.Start)
		case randomNumber < 20:
			controls.Go(bgr.Stop)
		default:
			n, err := bgr.Read(buf)
			require.NoError(t, err)
			for i, got := range buf[:n] {
				if got != expected {
					t.Fatalf("byte %d: got %d, want %d", bytesRead+i, got, expected)
				}
				expected++
			}
			bytesRead += n
		}
	}
}
