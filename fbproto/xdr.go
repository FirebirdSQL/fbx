package fbproto

// https://firebirdsql.org/file/documentation/html/en/firebirddocs/wireprotocol/firebird-wire-protocol.html#wireprotocol-appendix-xdr

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/firebirdsql/fbx/internal/iobufpool"
)

type XDRReader struct {
	reader io.Reader
}

type XDRWriter struct {
	writer  io.Writer
	scratch [8]byte
}

func NewXDRReader(r io.Reader) *XDRReader {
	return &XDRReader{reader: r}
}

func NewXDRWriter(w io.Writer) *XDRWriter {
	return &XDRWriter{writer: w}
}

func (x *XDRReader) SkipPadding(len int64) error {
	return x.SkipBytes((4 - len) & 3)
}

func (x *XDRReader) SkipBytes(n int64) error {
	if n <= 0 {
		return nil
	}
	switch r := x.reader.(type) {
	case io.Seeker:
		_, err := r.Seek(n, io.SeekCurrent)
		return err
	default:
		buf := iobufpool.Get(int(min(n, 4096)))
		defer iobufpool.Put(buf)
		for n > 0 {
			toRead := min(n, int64(len(*buf)))
			_, err := io.ReadFull(r, (*buf)[:toRead])
			if err != nil {
				return err
			}
			n -= toRead
		}
		return nil
	}
}

func (x *XDRReader) ReadBufferLen(len int64) ([]byte, error) {
	if len == 0 {
		return []byte{}, nil
	}
	buf, err := x.ReadBytes(len)
	if err != nil {
		return buf, err
	}
	if err = x.SkipPadding(len); err != nil {
		return buf, err
	}
	return buf, nil
}

func (x *XDRReader) ReadBuffer() ([]byte, error) {
	n, err := x.ReadInt32()
	if err != nil {
		return nil, err
	}
	buf, err := x.ReadBytes(int64(n))
	if err != nil {
		return buf, err
	}
	if err = x.SkipPadding(int64(n)); err != nil {
		return buf, err
	}
	return buf, nil
}

// ReadBufferInto reads a length-prefixed buffer into *dst, reusing the existing
// capacity of *dst when possible.
//
// The returned slice aliases *dst.
func (x *XDRReader) ReadBufferInto(dst *[]byte) ([]byte, error) {
	if dst == nil {
		return x.ReadBuffer()
	}

	n, err := x.ReadInt32()
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, fmt.Errorf("invalid buffer length %d", n)
	}
	if n == 0 {
		*dst = (*dst)[:0]
		return *dst, nil
	}

	if cap(*dst) < n {
		*dst = make([]byte, n)
	} else {
		*dst = (*dst)[:n]
	}

	if err := x.ReadBytesInto(*dst); err != nil {
		return *dst, err
	}
	if err := x.SkipPadding(int64(n)); err != nil {
		return *dst, err
	}
	return *dst, nil
}

func (x *XDRReader) ReadBytes(len int64) ([]byte, error) {
	if len < 0 {
		return nil, fmt.Errorf("invalid buffer length %d", len)
	}
	buf := make([]byte, len)
	_, err := io.ReadFull(x.reader, buf)
	return buf, err
}

// ReadBytesInto reads len(buf) bytes into buf.
func (x *XDRReader) ReadBytesInto(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	_, err := io.ReadFull(x.reader, buf)
	return err
}

func (x *XDRReader) ReadInt32() (int, error) {
	var buf [4]byte
	_, err := io.ReadFull(x.reader, buf[:])
	if err != nil {
		return 0, err
	}
	return int(int32(binary.BigEndian.Uint32(buf[:]))), nil
}

func (x *XDRReader) ReadUInt32() (uint, error) {
	var buf [4]byte
	_, err := io.ReadFull(x.reader, buf[:])
	if err != nil {
		return 0, err
	}
	return uint(binary.BigEndian.Uint32(buf[:])), nil
}

func (x *XDRReader) ReadInt64() (int64, error) {
	var buf [8]byte
	_, err := io.ReadFull(x.reader, buf[:])
	if err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(buf[:])), nil
}

func (x *XDRReader) ReadString(encoding *Encoding) (string, error) {
	buf, err := x.ReadBuffer()
	if err != nil {
		return "", err
	}
	bytes, err := encoding.Decoder.Bytes(buf)
	if err != nil {
		return "", err
	}
	return string(bytes), nil
}

func (x *XDRWriter) WriteBytes(buf []byte) error {
	n, err := x.writer.Write(buf)
	if err != nil {
		return err
	}
	if n < len(buf) {
		panic("not all buffer written")
	}
	return nil
}

func (x *XDRWriter) WriteInt32(i int) error {
	binary.BigEndian.PutUint32(x.scratch[:4], uint32(i))
	return x.WriteBytes(x.scratch[:4])
}

func (x *XDRWriter) WriteUInt32(i uint) error {
	binary.BigEndian.PutUint32(x.scratch[:4], uint32(i))
	return x.WriteBytes(x.scratch[:4])
}

func (x *XDRWriter) WriteInt64(i int64) error {
	binary.BigEndian.PutUint64(x.scratch[:], uint64(i))
	return x.WriteBytes(x.scratch[:])
}

func (x *XDRWriter) WriteBuffer(buf []byte) error {
	if len(buf) == 0 {
		return x.WriteInt32(0)
	}
	n := len(buf)

	if err := x.WriteInt32(n); err != nil {
		return err
	}

	if err := x.WriteBytes(buf); err != nil {
		return err
	}

	return x.WritePadding((4 - n) & 3)
}

func (x *XDRWriter) WritePadding(ln int) error {
	if ln <= 0 {
		return nil
	}
	if ln <= len(x.scratch) {
		clear(x.scratch[:ln])
		return x.WriteBytes(x.scratch[:ln])
	}
	return x.WriteCustomPadding(ln, 0)
}

const paddingBlockSize = 1024

// Shared blocks are never modified and avoid allocating padding for each field.
var zeroPaddingBlock [paddingBlockSize]byte
var spacePaddingBlock = func() (block [paddingBlockSize]byte) {
	for i := range block {
		block[i] = ' '
	}
	return block
}()

func (x *XDRWriter) WriteCustomPadding(length int, paddingByte byte) error {
	var block []byte
	switch paddingByte {
	case 0:
		block = zeroPaddingBlock[:]
	case ' ':
		block = spacePaddingBlock[:]
	default:
		buf := make([]byte, length)
		for i := range buf {
			buf[i] = paddingByte
		}
		return x.WriteBytes(buf)
	}

	// Reserve the padding before writing it in chunks.
	if length > len(block) {
		if dst, ok := x.writer.(*bytes.Buffer); ok {
			dst.Grow(length)
		}
	}

	for length > len(block) {
		if err := x.WriteBytes(block); err != nil {
			return err
		}
		length -= len(block)
	}
	return x.WriteBytes(block[:length])
}

func (x *XDRWriter) WriteString(s string, encoding *Encoding) error {

	if res, err := encoding.Encoder.String(s); err != nil {
		return err
	} else {
		return x.WriteBuffer([]byte(res))
	}
}
