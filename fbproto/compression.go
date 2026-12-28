package fbproto

import (
	"compress/zlib"
	"io"
	"net"
	"reflect"
	"sync"
)

type readerFunc func([]byte) (int, error)

// Read forwards buf to f.
func (f readerFunc) Read(buf []byte) (int, error) {
	return f(buf)
}

type writerFunc func([]byte) (int, error)

// Write forwards buf to f.
func (f writerFunc) Write(buf []byte) (int, error) {
	return f(buf)
}

// compressionStream owns the complete lifecycle of the protocol's streaming
// zlib reader and writer. Reads and writes use independent locks because a
// blocked network read must not prevent writes or compression shutdown.
type compressionStream struct {
	readTransport  readerFunc
	writeTransport writerFunc
	flushTransport func() error

	readMu  sync.Mutex
	writeMu sync.Mutex
	stateMu sync.Mutex

	enabled  bool
	closed   bool
	reading  bool
	readDone chan struct{}
	dirty    bool

	decoded             *decodedBuffer
	compressor          *zlib.Writer
	decompressor        *zlibReader
	inflaterMayHaveMore bool
}

func newCompressionStream(
	readTransport readerFunc,
	writeTransport writerFunc,
	flushTransport func() error,
) *compressionStream {
	return &compressionStream{
		readTransport:  readTransport,
		writeTransport: writeTransport,
		flushTransport: flushTransport,
	}
}

// EnableCompression enables streaming zlib compression for subsequent wire data.
func (c *Client) EnableCompression() error {
	return c.compression.enable()
}

// CompressionEnabled reports whether wire compression is enabled.
func (c *Client) CompressionEnabled() bool {
	if c == nil {
		return false
	}
	return c.compression != nil && c.compression.isEnabled()
}

// BufferReads enables read-ahead on an encrypted or compressed stream. Call it
// after attach, once encryption and compression negotiation is complete.
// On encrypted-only streams, read-ahead requires a pointer reader so Rebind
// can identify which transport owns a pending read error.
func (c *Client) BufferReads() {
	s := c.compression
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.decoded == nil && !s.closed && (c.codec != nil || s.enabled) {
		s.decoded = new(decodedBuffer)
		if !s.enabled {
			s.decoded.bindRaw(c.reader)
		}
	}
}

// HasBufferedData reports whether a protocol read is buffered or the inflater
// may still have data from a previous read.
func (c *Client) HasBufferedData() bool {
	s := c.compression
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.closed {
		return false
	}
	// The active zlib reader consumes its input outside stateMu.
	if s.reading {
		return true
	}
	return (s.decoded != nil && len(s.decoded.unread) > 0) ||
		s.inflaterMayHaveMore || (s.decompressor != nil && s.decompressor.input.Buffered() > 0)
}

func (c *Client) flushCompression() error {
	return c.compression.flushCompression()
}

// Flush writes any buffered compressed data and then flushes the underlying
// writer, if it supports flushing.
func (c *Client) Flush() error {
	return c.compression.flush()
}

// CloseCompression finalizes an enabled compressed stream and releases its
// resources.
// It flushes the underlying writer but does not close the underlying transport.
// CloseCompression may run concurrently with [Client.Read] or [Client.Write].
// It waits for an in-progress write, while read-side cleanup completes after
// an in-progress read returns.
// If compression has not been enabled or is already closed, CloseCompression
// returns nil without changing the state.
// After an enabled stream is closed, [Client.EnableCompression], [Client.Read],
// [Client.Write], and [Client.Flush] fail with [net.ErrClosed].
func (c *Client) CloseCompression() error {
	if c == nil || c.compression == nil {
		return nil
	}
	return c.compression.close()
}

// WaitForCompressionRead waits for an in-progress compressed read and cleanup
// deferred by [Client.CloseCompression].
// Call CloseCompression and close the underlying transport first so a blocked
// read can return.
func (c *Client) WaitForCompressionRead() {
	if c == nil || c.compression == nil {
		return
	}
	c.compression.waitRead()
}

func (s *compressionStream) enable() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.enabled {
		return nil
	}
	if s.closed {
		return net.ErrClosed
	}

	s.compressor = zlib.NewWriter(s.writeTransport)
	s.enabled = true
	return nil
}

func (s *compressionStream) isEnabled() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.enabled
}

func (s *compressionStream) read(buf []byte) (int, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()

	s.stateMu.Lock()
	if s.closed {
		s.stateMu.Unlock()
		return 0, net.ErrClosed
	}
	decoded := s.decoded
	if len(buf) == 0 && (s.enabled || decoded != nil) {
		s.stateMu.Unlock()
		return 0, nil
	}
	var finalBytes int
	if decoded != nil && len(decoded.unread) != 0 {
		n, err := decoded.take(buf)
		// Small reads can skip the zlib EOF check until the window is drained.
		if len(decoded.unread) != 0 || !s.enabled || err != io.EOF {
			s.stateMu.Unlock()
			return n, err
		}
		finalBytes = n
	}
	if !s.enabled {
		readAhead := decoded != nil && decoded.rawSource != nil
		s.stateMu.Unlock()
		if !readAhead {
			return s.readTransport(buf)
		}
		return s.readFrom(s.readTransport, decoded, buf)
	}

	s.reading = true
	s.stateMu.Unlock()
	return s.readCompressed(decoded, buf, finalBytes)
}

func (s *compressionStream) readCompressed(decoded *decodedBuffer, buf []byte, finalBytes int) (int, error) {
	defer s.finishRead()
	decompressor := s.decompressor
	if finalBytes > 0 {
		return finalBytes, decompressor.finish()
	}
	if decompressor == nil {
		// Read the header only once the server is expected to have sent it.
		var err error
		decompressor, err = newZlibReader(s.readTransport)
		if err != nil {
			return 0, err
		}

		s.stateMu.Lock()
		s.decompressor = decompressor
		closed := s.closed
		s.stateMu.Unlock()
		if closed {
			return 0, net.ErrClosed
		}
	}
	n, err := s.readFrom(decompressor, decoded, buf)
	if err == io.EOF {
		err = decompressor.finish()
	}
	return n, err
}

type decodedBuffer struct {
	data      [8192]byte
	unread    []byte
	err       error
	rawSource io.Reader
}

func (b *decodedBuffer) bindRaw(r io.Reader) {
	if reflect.ValueOf(r).Kind() != reflect.Pointer {
		r = nil
	}
	if b.rawSource != r {
		b.rawSource = r
		b.err = nil
	}
}

// take returns the source error with the last bytes from that read.
func (b *decodedBuffer) take(dst []byte) (int, error) {
	n := copy(dst, b.unread)
	b.unread = b.unread[n:]
	if len(b.unread) > 0 {
		return n, nil
	}
	err := b.err
	b.err = nil
	return n, err
}

func (s *compressionStream) readFrom(r io.Reader, decoded *decodedBuffer, dst []byte) (int, error) {
	buf := dst
	refill := decoded != nil && len(dst) < len(decoded.data)
	if refill {
		buf = decoded.data[:]
	}
	n, err := r.Read(buf)
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	// A full read can leave decoded bytes inside flate even when its input is empty.
	s.inflaterMayHaveMore = s.reading && n > 0 && n == len(buf) && err == nil
	if !refill {
		return n, err
	}
	decoded.unread = decoded.data[:n]
	decoded.err = err
	return decoded.take(dst)
}

func (s *compressionStream) finishRead() {
	s.stateMu.Lock()
	if !s.closed {
		s.finishReadLocked()
		s.stateMu.Unlock()
		return
	}

	decompressor := s.decompressor
	s.decompressor = nil
	s.stateMu.Unlock()
	if decompressor != nil {
		_ = decompressor.Close()
	}

	s.stateMu.Lock()
	s.finishReadLocked()
	s.stateMu.Unlock()
}

func (s *compressionStream) finishReadLocked() {
	s.reading = false
	if s.readDone != nil {
		close(s.readDone)
		s.readDone = nil
	}
}

func (s *compressionStream) write(buf []byte) (n int, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.isClosed() {
		return 0, net.ErrClosed
	}
	if s.compressor == nil {
		return s.writeTransport(buf)
	}

	n, err = s.compressor.Write(buf)
	if n > 0 {
		s.dirty = true
	}
	return n, err
}

func (s *compressionStream) flush() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.isClosed() {
		return net.ErrClosed
	}
	if err := s.flushCompressionLocked(); err != nil {
		return err
	}
	return s.flushTransport()
}

func (s *compressionStream) flushCompression() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.isClosed() {
		return net.ErrClosed
	}
	return s.flushCompressionLocked()
}

func (s *compressionStream) flushCompressionLocked() error {
	if s.compressor == nil || !s.dirty {
		return nil
	}
	if err := s.compressor.Flush(); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func (s *compressionStream) close() error {
	s.writeMu.Lock()
	s.stateMu.Lock()
	if !s.enabled {
		s.stateMu.Unlock()
		s.writeMu.Unlock()
		return nil
	}

	compressor := s.compressor
	s.compressor = nil
	s.enabled = false
	s.closed = true
	s.decoded = nil
	s.dirty = false

	var decompressor *zlibReader
	if !s.reading {
		decompressor = s.decompressor
		s.decompressor = nil
	}
	s.stateMu.Unlock()

	var resultErr error
	if compressor != nil {
		resultErr = compressor.Close()
	}
	if err := s.flushTransport(); resultErr == nil {
		resultErr = err
	}
	s.writeMu.Unlock()

	if decompressor != nil {
		if err := decompressor.Close(); resultErr == nil {
			resultErr = err
		}
	}
	return resultErr
}

func (s *compressionStream) waitRead() {
	s.stateMu.Lock()
	if !s.reading {
		s.stateMu.Unlock()
		return
	}
	if s.readDone == nil {
		s.readDone = make(chan struct{})
	}
	done := s.readDone
	s.stateMu.Unlock()
	<-done
}

func (s *compressionStream) isClosed() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.closed
}
