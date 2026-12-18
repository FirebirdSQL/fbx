package fbproto

import (
	"bufio"
	"compress/flate"
	"compress/zlib"
	"encoding/binary"
	"hash"
	"hash/adler32"
	"io"
)

// zlibReader keeps the RFC 1950 trailer separate from DEFLATE read-ahead.
// The transport can be rebound before the caller consumes the last decoded byte.
type zlibReader struct {
	input    *bufio.Reader
	inflater io.ReadCloser
	checksum hash.Hash32
	end      error
}

func newZlibReader(src io.Reader) (*zlibReader, error) {
	input := bufio.NewReader(readerFunc(func(p []byte) (int, error) {
		n, err := src.Read(p)
		// Ask the current transport for EOF after its bytes are consumed, across Rebind.
		if n > 0 && err == io.EOF {
			err = nil
		}
		return n, err
	}))
	var header [2]byte
	if err := readZlibField(input, header[:]); err != nil {
		return nil, err
	}
	if header[0]&0xf != 8 || header[0]>>4 > 7 || binary.BigEndian.Uint16(header[:])%31 != 0 {
		return nil, zlib.ErrHeader
	}
	if header[1]&0x20 != 0 {
		// The protocol supplies no preset dictionary.
		var id [4]byte
		if err := readZlibField(input, id[:]); err != nil {
			return nil, err
		}
		if binary.BigEndian.Uint32(id[:]) != adler32.Checksum(nil) {
			return nil, zlib.ErrDictionary
		}
	}
	return &zlibReader{input: input, inflater: flate.NewReader(input), checksum: adler32.New()}, nil
}

func readZlibField(r io.Reader, dst []byte) error {
	_, err := io.ReadFull(r, dst)
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (r *zlibReader) Read(dst []byte) (int, error) {
	if r.end != nil {
		return 0, r.end
	}
	n, err := r.inflater.Read(dst)
	_, _ = r.checksum.Write(dst[:n])
	return n, err
}

// finish checks the trailer when the final bytes reach the caller.
func (r *zlibReader) finish() error {
	if r.end == nil {
		var trailer [4]byte
		err := readZlibField(r.input, trailer[:])
		switch {
		case err != nil:
			r.end = err
		case binary.BigEndian.Uint32(trailer[:]) != r.checksum.Sum32():
			r.end = zlib.ErrChecksum
		default:
			r.end = io.EOF
		}
	}
	return r.end
}

func (r *zlibReader) Close() error {
	err := r.inflater.Close()
	if r.end != nil && r.end != io.EOF {
		return r.end
	}
	return err
}
