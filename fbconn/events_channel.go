package fbconn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbproto/vax"
	"github.com/firebirdsql/fbx/internal/eventctx"
	"github.com/firebirdsql/fbx/internal/operationerror"
)

type eventChannel struct {
	conn      net.Conn
	closeOnce sync.Once
}

func newEventChannel(conn net.Conn) *eventChannel {
	return &eventChannel{conn: conn}
}

func (ch *eventChannel) close() error {
	if ch == nil || ch.conn == nil {
		return nil
	}
	var closeErr error
	ch.closeOnce.Do(func() {
		closeErr = ch.conn.Close()
	})
	return closeErr
}

func (fbConn *FbConn) ensureEventChannel(ctx context.Context) (*eventChannel, error) {
	fbConn.eventMu.Lock()
	channel := fbConn.eventChannel
	fbConn.eventMu.Unlock()
	if channel != nil {
		return channel, nil
	}

	// Keep the main connection busy until the server accepts the auxiliary
	// connection or we cancel it.
	if err := fbConn.lockEventOperation(ctx); err != nil {
		return nil, err
	}
	defer fbConn.unlock()

	existingChannel, host, port, err := fbConn.requestAuxEventAddress(ctx)
	if err != nil {
		return nil, err
	}
	// Unwatch can close the main connection after the address was received.
	if fbConn.IsClosed() {
		return nil, fbConn.closedError()
	}
	if existingChannel != nil {
		return existingChannel, nil
	}

	// A zero port identifies the Unix path returned by Firebird, which may be relative.
	network, address := "unix", host
	if port != 0 {
		network, address = NetworkAddress(host, port)
	}
	// After advertising the address, the server waits for this connection.
	dialCtx, cancel := eventctx.ForResponse(ctx)
	auxConn, err := fbConn.config.DialFunc(dialCtx, network, address)
	err = networkContextError(dialCtx, err)
	cancel()
	if err != nil {
		fbConn.abortAuxEventConnection()
		return nil, err
	}

	channel = newEventChannel(auxConn)
	fbConn.eventMu.Lock()
	fbConn.eventChannel = channel
	fbConn.eventErr = nil
	if fbConn.eventHandles == nil {
		fbConn.eventHandles = make(map[int]*EventHandle)
	}
	fbConn.eventMu.Unlock()

	go fbConn.readEventChannelLoop(channel)
	return channel, nil
}

func (fbConn *FbConn) requestAuxEventAddress(ctx context.Context) (*eventChannel, string, uint16, error) {
	ctx, unwatch, err := fbConn.watchEventResponse(ctx)
	if err != nil {
		return nil, "", 0, err
	}
	defer unwatch()

	fbConn.eventMu.Lock()
	channel := fbConn.eventChannel
	fbConn.eventMu.Unlock()
	if channel != nil {
		return channel, "", 0, nil
	}

	if err := fbConn.withWriteLockAndFlush(func() error {
		return fbConn.client.WriteMessage(&fbproto.OpConnectRequest{})
	}); err != nil {
		err = networkContextError(ctx, err)
		fbConn.asyncClose()
		return nil, "", 0, operationerror.WithRetry(err, false)
	}

	msg, err := fbConn.receiveMessage()
	if err != nil {
		readErr := normalizeTimeoutError(ctx, err)
		fbConn.asyncCloseAfterRead(ctx, err)
		return nil, "", 0, operationerror.WithRetry(readErr, false)
	}

	switch m := msg.(type) {
	case *fbproto.OpResponse:
		if isAbsolutePath(fbConn.eventHost) {
			// Firebird sends the auxiliary socket path as raw bytes for Unix connections.
			path := string(m.Data)
			if path == "" {
				fbConn.abortAuxEventConnection()
				return nil, "", 0, errors.New("invalid auxiliary event socket path")
			}
			return nil, path, 0, nil
		}
		auxPort, parseErr := parseAuxEventPort(m.Data)
		if parseErr != nil {
			fbConn.abortAuxEventConnection()
			return nil, "", 0, parseErr
		}
		return nil, fbConn.eventDialHost(), uint16(auxPort), nil
	case *fbproto.ErrorResponse:
		return nil, "", 0, ErrorResponseToFbError(m)
	default:
		fbConn.asyncClose()
		return nil, "", 0, fmt.Errorf("unexpected response message type %T while requesting event channel", m)
	}
}

// abortAuxEventConnection is called with the connection locked after the server
// has supplied an auxiliary address. The main connection is discarded even
// when the server does not support aborting the pending accept.
func (fbConn *FbConn) abortAuxEventConnection() {
	defer fbConn.asyncClose()
	if fbConn.protocolVersion < fbproto.PROTOCOL_VERSION13 {
		return
	}

	fbConn.contextWatcher.Unwatch()
	if err := fbConn.conn.SetWriteDeadline(time.Now().Add(cleanupGracePeriod)); err != nil {
		return
	}
	_ = fbConn.withWriteLockAndFlush(func() error {
		return fbConn.client.WriteMessage(&fbproto.OpAbortAuxConnection{})
	})
}

func (fbConn *FbConn) eventDialHost() string {
	host := fbConn.eventHost
	if host == "" {
		host = fbConn.config.Host
	}
	if host == "" || isAbsolutePath(host) {
		return "localhost"
	}
	return host
}

func parseAuxEventPort(data []byte) (int, error) {
	if len(data) < 4 {
		return 0, fmt.Errorf("invalid aux connect response data length: %d", len(data))
	}
	port := int(binary.BigEndian.Uint16(data[2:4]))
	if port <= 0 {
		return 0, fmt.Errorf("invalid aux event port: %d", port)
	}
	return port, nil
}

func (fbConn *FbConn) readEventChannelLoop(channel *eventChannel) {
	defer fbConn.releaseEventChannel(channel)

	xdr := fbproto.NewXDRReader(channel.conn)
	var eventBufferScratch []byte
	for {
		opcode, err := xdr.ReadInt32()
		if err == nil && (opcode == fbproto.Op_disconnect || opcode == fbproto.Op_exit) {
			err = io.EOF
		}
		if err != nil {
			if !errors.Is(err, net.ErrClosed) && !fbConn.IsClosed() {
				fbConn.setEventError(fmt.Errorf("event channel read failed: %w", err))
			}
			if closeErr := channel.close(); closeErr != nil {
				fbConn.setEventError(fmt.Errorf("event channel close after read failure: %w", closeErr))
			}
			return
		}

		switch opcode {
		case fbproto.Op_dummy:
			continue
		case fbproto.Op_event:
			eventID, eventCount, readErr := readSingleEventFromXDR(xdr, &eventBufferScratch)
			if readErr != nil {
				fbConn.setEventError(fmt.Errorf("event message parse failed: %w", readErr))
				if closeErr := channel.close(); closeErr != nil {
					fbConn.setEventError(fmt.Errorf("event channel close after parse failure: %w", closeErr))
				}
				return
			}
			fbConn.dispatchEvent(eventID, eventCount)
		default:
			fbConn.setEventError(fmt.Errorf("unexpected event opcode %d", opcode))
			if closeErr := channel.close(); closeErr != nil {
				fbConn.setEventError(fmt.Errorf("event channel close after unexpected opcode failed: %w", closeErr))
			}
			return
		}
	}
}

func readSingleEventFromXDR(xdr *fbproto.XDRReader, scratch *[]byte) (eventID int, eventCount int, err error) {
	// p_event_database (ignored)
	if _, err = xdr.ReadInt32(); err != nil {
		return 0, 0, err
	}

	buffer, err := xdr.ReadBufferInto(scratch)
	if err != nil {
		return 0, 0, err
	}

	if len(buffer) > 4 {
		if buffer[0] != fbproto.EPB_version1 {
			return 0, 0, fmt.Errorf("invalid event buffer version: %d", buffer[0])
		}
		eventCount = vax.Integer(buffer, len(buffer)-4, 4)
	}

	// p_event_ast + p_event_arg (ignored)
	if _, err = xdr.ReadInt64(); err != nil {
		return 0, 0, err
	}

	eventID, err = xdr.ReadInt32()
	if err != nil {
		return 0, 0, err
	}

	return eventID, eventCount, nil
}

func (fbConn *FbConn) dispatchEvent(eventID int, eventCount int) {
	fbConn.eventMu.Lock()
	handle := fbConn.eventHandles[eventID]
	delete(fbConn.eventHandles, eventID)
	fbConn.eventMu.Unlock()

	if handle == nil {
		return
	}
	handle.setInternalCount(eventCount)
	handle.notify()
}

func (fbConn *FbConn) registerEventHandle(eventID int, handle *EventHandle) {
	fbConn.eventMu.Lock()
	if fbConn.eventHandles == nil {
		fbConn.eventHandles = make(map[int]*EventHandle)
	}
	for id, h := range fbConn.eventHandles {
		if h == handle {
			delete(fbConn.eventHandles, id)
		}
	}
	fbConn.eventHandles[eventID] = handle
	fbConn.eventMu.Unlock()
}

func (fbConn *FbConn) unregisterEventHandle(eventID int) {
	fbConn.eventMu.Lock()
	delete(fbConn.eventHandles, eventID)
	fbConn.eventMu.Unlock()
}

func (fbConn *FbConn) releaseEventChannel(channel *eventChannel) {
	fbConn.eventMu.Lock()
	if fbConn.eventChannel == channel {
		fbConn.eventChannel = nil
		fbConn.eventHandles = nil
	}
	fbConn.eventMu.Unlock()
}

func (fbConn *FbConn) closeEventChannel() {
	fbConn.eventMu.Lock()
	channel := fbConn.eventChannel
	fbConn.eventChannel = nil
	fbConn.eventHandles = nil
	fbConn.eventMu.Unlock()
	if closeErr := channel.close(); closeErr != nil {
		fbConn.setEventError(fmt.Errorf("event channel close failed: %w", closeErr))
	}
}

// SetEventErrorHandler configures a callback that is invoked when the first
// asynchronous event-channel error is recorded. Passing nil removes the
// callback.
func (fbConn *FbConn) SetEventErrorHandler(handler func(error)) {
	if fbConn == nil {
		return
	}
	fbConn.eventMu.Lock()
	fbConn.eventErrHandler = handler
	fbConn.eventMu.Unlock()
}

func (fbConn *FbConn) setEventError(err error) {
	if err == nil {
		return
	}
	var handler func(error)
	fbConn.eventMu.Lock()
	// Keep the first channel error as the primary failure reason.
	// Follow-up close/cleanup errors should not overwrite the root cause.
	if fbConn.eventErr == nil {
		fbConn.eventErr = err
		handler = fbConn.eventErrHandler
	}
	fbConn.eventMu.Unlock()
	if handler != nil {
		handler(err)
	}
}

func (fbConn *FbConn) takeEventError() error {
	fbConn.eventMu.Lock()
	err := fbConn.eventErr
	fbConn.eventErr = nil
	fbConn.eventMu.Unlock()
	return err
}
