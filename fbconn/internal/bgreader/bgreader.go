// Package bgreader provides a io.Reader that can optionally buffer reads in the background.
package bgreader

import (
	"errors"
	"io"
	"os"
	"sync"

	"github.com/firebirdsql/fbx/internal/iobufpool"
)

const (
	StatusStopped = iota
	StatusRunning
	StatusStopping
)

const readBufferSize = 8192

// BGReader is an io.Reader that can optionally buffer reads in the background. It is safe for concurrent use.
type BGReader struct {
	r io.Reader

	cond        *sync.Cond
	status      int32
	current     readResult
	offset      int // Position in current.buf; keep the full slice for iobufpool.Put.
	readResults []readResult
}

type readResult struct {
	buf *[]byte
	err error
}

// Start starts the backgrounder reader. If the background reader is already running this is a no-op. The background
// reader will stop automatically when the underlying reader returns an error.
func (r *BGReader) Start() {
	r.cond.L.Lock()
	defer r.cond.L.Unlock()

	switch r.status {
	case StatusStopped:
		r.status = StatusRunning
		go r.bgRead()
	case StatusRunning:
		// no-op
	case StatusStopping:
		r.status = StatusRunning
	}
}

// Stop tells the background reader to stop after the in progress Read returns. It is safe to call Stop when the
// background reader is not running.
func (r *BGReader) Stop() {
	r.cond.L.Lock()
	defer r.cond.L.Unlock()

	switch r.status {
	case StatusStopped:
		// no-op
	case StatusRunning:
		r.status = StatusStopping
	case StatusStopping:
		// no-op
	}
}

// StopAndWait stops background reading and waits for the in-progress Read to
// return. The caller must first interrupt a blocked Read (for example, with a
// read deadline) and prevent concurrent Start calls.
func (r *BGReader) StopAndWait() {
	r.cond.L.Lock()
	defer r.cond.L.Unlock()
	if r.status == StatusRunning {
		r.status = StatusStopping
	}
	for r.status != StatusStopped {
		r.cond.Wait()
	}
}

// Status returns the current status of the background reader.
func (r *BGReader) Status() int32 {
	r.cond.L.Lock()
	defer r.cond.L.Unlock()
	return r.status
}

// Buffered returns the number of bytes that have been read from the underlying reader
// but not yet consumed via Read.
func (r *BGReader) Buffered() int {
	r.cond.L.Lock()
	defer r.cond.L.Unlock()
	n := 0
	if r.current.buf != nil {
		n = len(*r.current.buf) - r.offset
	}
	for _, rr := range r.readResults {
		n += len(*rr.buf)
	}
	return n
}

func (r *BGReader) readChunk() readResult {
	buf := iobufpool.Get(readBufferSize)
	n, err := r.r.Read(*buf)
	*buf = (*buf)[:n]
	return readResult{buf: buf, err: err}
}

func (r *BGReader) bgRead() {
	keepReading := true
	for keepReading {
		result := r.readChunk()
		deadlineExceeded := errors.Is(result.err, os.ErrDeadlineExceeded)

		r.cond.L.Lock()
		// A deadline can be reset before the next Read. If still active, it
		// will interrupt the next transport read. Keep other network timeouts.
		switch {
		case !deadlineExceeded:
			r.readResults = append(r.readResults, result)
		case len(*result.buf) > 0:
			r.readResults = append(r.readResults, readResult{buf: result.buf})
		default:
			iobufpool.Put(result.buf)
		}
		if r.status == StatusStopping || result.err != nil {
			r.status = StatusStopped
			keepReading = false
		}
		r.cond.L.Unlock()
		r.cond.Broadcast()
	}
}

// Read implements the io.Reader interface.
func (r *BGReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	r.cond.L.Lock()
	defer r.cond.L.Unlock()

	for r.current.buf == nil && len(r.readResults) == 0 && r.status != StatusStopped {
		r.cond.Wait()
	}
	if r.current.buf == nil {
		switch {
		case len(r.readResults) > 0:
			r.current = r.readResults[0]
			r.readResults[0] = readResult{}
			r.readResults = r.readResults[1:]
			if len(r.readResults) == 0 {
				r.readResults = nil
			}
		case len(p) >= readBufferSize:
			return r.r.Read(p)
		default:
			r.current = r.readChunk()
		}
	}

	n := copy(p, (*r.current.buf)[r.offset:])
	r.offset += n
	if r.offset < len(*r.current.buf) {
		return n, nil
	}
	err := r.current.err
	iobufpool.Put(r.current.buf)
	r.current = readResult{}
	r.offset = 0
	return n, err
}

func New(r io.Reader) *BGReader {
	return &BGReader{
		r: r,
		cond: &sync.Cond{
			L: &sync.Mutex{},
		},
	}
}
