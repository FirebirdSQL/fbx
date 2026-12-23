package fbconn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbproto/vax"
	"github.com/firebirdsql/fbx/internal/eventctx"
	"github.com/stretchr/testify/require"
)

type testEventHandler struct {
	calls int
}

func (h *testEventHandler) EventOccurred(*EventHandle) {
	h.calls++
}

func TestQueueEventClosesConnectionAfterAuxFailure(t *testing.T) {
	dialErr := fmt.Errorf("auxiliary dial failed: %w", context.DeadlineExceeded)
	for _, tt := range []struct {
		name        string
		version     int
		eventHost   string
		address     string
		wantError   string
		wantNetwork string
		wantAddress string
	}{
		{"dial failure", fbproto.PROTOCOL_VERSION13, "/tmp/main.sock", "/tmp/events.sock", dialErr.Error(), "unix", "/tmp/events.sock"},
		{"relative socket path", fbproto.PROTOCOL_VERSION13, "/tmp/main.sock", "sockets/events.sock", dialErr.Error(), "unix", "sockets/events.sock"},
		{"empty socket path", fbproto.PROTOCOL_VERSION13, "/tmp/main.sock", "", "invalid auxiliary event socket path", "", ""},
		{"invalid TCP port", fbproto.PROTOCOL_VERSION13, "localhost", "\x00\x00\x00\x00", "invalid aux event port", "", ""},
		{"legacy protocol", fbproto.PROTOCOL_VERSION12, "localhost", "\x00\x00\x00\x01", dialErr.Error(), "tcp", "localhost:1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer func() { _ = client.Close() }()
			defer func() { _ = server.Close() }()
			require.NoError(t, server.SetDeadline(time.Now().Add(3*time.Second)))

			conn := newDetachTestConn(client)
			conn.protocolVersion = tt.version
			conn.eventHost = tt.eventHost
			encoding, err := fbproto.NewEncoding("UTF8")
			require.NoError(t, err)
			conn.Encoding = encoding
			var dialNetwork, dialAddress string
			conn.config.DialFunc = func(_ context.Context, network, address string) (net.Conn, error) {
				dialNetwork, dialAddress = network, address
				return nil, dialErr
			}

			serverDone := make(chan error, 1)
			go func() {
				serverDone <- func() error {
					var request [16]byte
					if _, err := io.ReadFull(server, request[:]); err != nil {
						return err
					}
					if binary.BigEndian.Uint32(request[:4]) != fbproto.Op_connect_request {
						return errors.New("expected auxiliary connection request")
					}
					if err := writeProbeResponseData(fbproto.NewXDRWriter(server), 0, []byte(tt.address)); err != nil {
						return err
					}

					reader := fbproto.NewXDRReader(server)
					if tt.version >= fbproto.PROTOCOL_VERSION13 {
						op, err := reader.ReadInt32()
						if err != nil {
							return err
						}
						if op != fbproto.Op_abort_aux_connection {
							return errors.New("expected auxiliary connection abort")
						}
					}
					if _, err := reader.ReadInt32(); err != io.EOF {
						return errors.New("expected the main connection to close without another request")
					}
					return nil
				}()
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			handle, err := newEventHandle("FBX_AUX_FAILURE", &testEventHandler{}, conn.Encoding)
			require.NoError(t, err)
			// Cover both direct callers and the event manager's separate dial context.
			if tt.wantNetwork == "unix" {
				ctx = eventctx.Queue{Context: ctx, ResponseTimeout: time.Second}
			}
			err = conn.QueueEvent(ctx, handle)
			require.ErrorContains(t, err, tt.wantError)
			if tt.wantNetwork != "" {
				require.ErrorIs(t, err, dialErr)
				require.True(t, Timeout(err))
				require.NotErrorIs(t, err, context.Canceled)
			}
			require.Equal(t, tt.wantNetwork, dialNetwork)
			require.Equal(t, tt.wantAddress, dialAddress)

			pingCtx, cancelPing := context.WithTimeout(context.Background(), time.Second)
			defer cancelPing()
			require.ErrorContains(t, conn.Ping(pingCtx), "conn closed")
			require.NoError(t, pingCtx.Err())
			require.NoError(t, <-serverDone)
		})
	}

	t.Run("server error response keeps connection open", func(t *testing.T) {
		const serverError = "auxiliary connection rejected"
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()
		require.NoError(t, server.SetDeadline(time.Now().Add(3*time.Second)))

		conn := newDetachTestConn(client)
		conn.protocolVersion = fbproto.PROTOCOL_VERSION13
		conn.eventHost = "/tmp/main.sock"
		encoding, err := fbproto.NewEncoding("UTF8")
		require.NoError(t, err)
		conn.Encoding = encoding
		conn.client.Encoding = encoding
		var dialed bool
		conn.config.DialFunc = func(context.Context, string, string) (net.Conn, error) {
			dialed = true
			return nil, dialErr
		}

		serverDone := make(chan error, 1)
		go func() {
			serverDone <- func() error {
				var request [16]byte
				if _, err := io.ReadFull(server, request[:]); err != nil {
					return err
				}
				if binary.BigEndian.Uint32(request[:4]) != fbproto.Op_connect_request {
					return errors.New("expected auxiliary connection request")
				}

				writer := fbproto.NewXDRWriter(server)
				// ErrorResponse is an op_response with an error status vector.
				for _, word := range []int{fbproto.Op_response, 0, 0, 0, 0,
					fbproto.Isc_arg_gds, fbproto.Isc_random, fbproto.Isc_arg_string} {
					if err := writer.WriteInt32(word); err != nil {
						return err
					}
				}
				if err := writer.WriteString(serverError, encoding); err != nil {
					return err
				}
				if err := writer.WriteInt32(fbproto.Isc_arg_end); err != nil {
					return err
				}

				reader := fbproto.NewXDRReader(server)
				op, err := reader.ReadInt32()
				if err != nil {
					return err
				}
				if op != fbproto.Op_ping {
					return errors.New("expected ping immediately after the server error")
				}
				if err := writeProbeResponse(writer, 0); err != nil {
					return err
				}
				if _, err := reader.ReadInt32(); err != io.EOF {
					return errors.New("expected the main connection to close after ping")
				}
				return nil
			}()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		handle, err := conn.CreateEventHandle("FBX_AUX_REJECTED", &testEventHandler{})
		require.NoError(t, err)
		var fbErr *FbError
		require.ErrorAs(t, conn.QueueEvent(ctx, handle), &fbErr)
		require.Equal(t, serverError, fbErr.Message)
		require.False(t, dialed)

		pingCtx, cancelPing := context.WithTimeout(context.Background(), time.Second)
		defer cancelPing()
		require.NoError(t, conn.Ping(pingCtx))
		conn.asyncClose()
		require.NoError(t, <-serverDone)
	})
}

func TestEventHandleToEventBlockAndCount(t *testing.T) {
	t.Parallel()

	enc, err := fbproto.NewEncoding("UTF8")
	require.NoError(t, err)

	handle, err := newEventHandle("TEST_EVENT", &testEventHandler{}, enc)
	require.NoError(t, err)

	handle.setInternalCount(1234)
	block := handle.toEventBlock()
	require.GreaterOrEqual(t, len(block), 7)
	require.Equal(t, byte(fbproto.EPB_version1), block[0])
	require.Equal(t, byte(len([]byte("TEST_EVENT"))), block[1])
	require.Equal(t, "TEST_EVENT", string(block[2:2+len("TEST_EVENT")]))
	require.Equal(t, 1234, vax.Integer(block, len(block)-4, 4))

	handle.calculateCount()
	require.Equal(t, 1234, handle.EventCount())

	handle.setInternalCount(1240)
	handle.calculateCount()
	require.Equal(t, 6, handle.EventCount())
}

func TestReadSingleEventFromXDR(t *testing.T) {
	t.Parallel()

	eventItems := []byte{fbproto.EPB_version1, 4, 'T', 'E', 'S', 'T', 11, 0, 0, 0}
	var packet bytes.Buffer
	xw := fbproto.NewXDRWriter(&packet)
	require.NoError(t, xw.WriteInt32(0))
	require.NoError(t, xw.WriteBuffer(eventItems))
	require.NoError(t, xw.WriteInt64(0))
	require.NoError(t, xw.WriteInt32(77))

	xr := fbproto.NewXDRReader(bytes.NewReader(packet.Bytes()))
	var scratch []byte
	eventID, eventCount, err := readSingleEventFromXDR(xr, &scratch)
	require.NoError(t, err)
	require.Equal(t, 77, eventID)
	require.Equal(t, 11, eventCount)
}

func TestReadSingleEventFromXDRInvalidEPBVersion(t *testing.T) {
	t.Parallel()

	eventItems := []byte{2, 4, 'T', 'E', 'S', 'T', 11, 0, 0, 0}
	var packet bytes.Buffer
	xw := fbproto.NewXDRWriter(&packet)
	require.NoError(t, xw.WriteInt32(0))
	require.NoError(t, xw.WriteBuffer(eventItems))
	require.NoError(t, xw.WriteInt64(0))
	require.NoError(t, xw.WriteInt32(77))

	xr := fbproto.NewXDRReader(bytes.NewReader(packet.Bytes()))
	var scratch []byte
	_, _, err := readSingleEventFromXDR(xr, &scratch)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid event buffer version")
}

func TestReadSingleEventFromXDRShortPacket(t *testing.T) {
	t.Parallel()

	var packet bytes.Buffer
	xw := fbproto.NewXDRWriter(&packet)
	require.NoError(t, xw.WriteInt32(0))

	xr := fbproto.NewXDRReader(bytes.NewReader(packet.Bytes()))
	var scratch []byte
	_, _, err := readSingleEventFromXDR(xr, &scratch)
	require.Error(t, err)
}

func TestReadSingleEventFromXDRIncompleteEventBuffer(t *testing.T) {
	t.Parallel()

	eventItems := []byte{fbproto.EPB_version1, 4, 'T', 'E', 'S', 'T', 11, 0, 0, 0}
	var packet bytes.Buffer
	xw := fbproto.NewXDRWriter(&packet)
	require.NoError(t, xw.WriteInt32(0))
	require.NoError(t, xw.WriteBuffer(eventItems))
	require.NoError(t, xw.WriteInt64(0))
	require.NoError(t, xw.WriteInt32(77))

	raw := packet.Bytes()
	truncated := raw[:9] // db_handle + event buffer length + partial event buffer
	xr := fbproto.NewXDRReader(bytes.NewReader(truncated))
	var scratch []byte
	_, _, err := readSingleEventFromXDR(xr, &scratch)
	require.Error(t, err)
}

func TestSetEventErrorKeepsFirstFailure(t *testing.T) {
	t.Parallel()

	fbConn := &FbConn{status: connStatusIdle}
	firstErr := &fbconnError{msg: "first channel failure", err: context.DeadlineExceeded, safeToRetry: true}
	secondErr := errors.New("secondary close failure")

	fbConn.setEventError(firstErr)
	fbConn.setEventError(secondErr)

	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	got := fbConn.QueueEvent(eventctx.Queue{Context: ctx}, &EventHandle{})
	require.ErrorIs(t, got, firstErr)
	require.NotErrorIs(t, got, secondErr)
	require.False(t, fbConn.IsClosed())
	require.True(t, SafeToRetry(got))
	require.False(t, Timeout(got))
}

func TestSetEventErrorAllowsNewFailureAfterTake(t *testing.T) {
	t.Parallel()

	fbConn := &FbConn{}
	firstErr := errors.New("first")
	secondErr := errors.New("second")

	fbConn.setEventError(firstErr)
	require.ErrorIs(t, fbConn.takeEventError(), firstErr)

	fbConn.setEventError(secondErr)
	require.ErrorIs(t, fbConn.takeEventError(), secondErr)
}

func TestSetEventErrorHandlerCalledForFirstFailure(t *testing.T) {
	t.Parallel()

	fbConn := &FbConn{}
	called := make(chan error, 2)
	fbConn.SetEventErrorHandler(func(err error) {
		called <- err
	})

	firstErr := errors.New("first")
	secondErr := errors.New("second")

	fbConn.setEventError(firstErr)
	fbConn.setEventError(secondErr)

	select {
	case err := <-called:
		require.ErrorIs(t, err, firstErr)
	case <-time.After(time.Second):
		t.Fatal("event error handler was not called")
	}

	select {
	case err := <-called:
		t.Fatalf("event error handler called more than once for same error cycle: %v", err)
	default:
	}

	_ = fbConn.takeEventError()
	fbConn.setEventError(secondErr)

	select {
	case err := <-called:
		require.ErrorIs(t, err, secondErr)
	case <-time.After(time.Second):
		t.Fatal("event error handler was not called after takeEventError")
	}
}

func TestLockEventOperationWaitsForBusyConnection(t *testing.T) {
	t.Parallel()

	fbConn := &FbConn{status: connStatusBusy}

	go func() {
		time.Sleep(25 * time.Millisecond)
		fbConn.unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	err := fbConn.lockEventOperation(ctx)
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.True(t, fbConn.IsBusy())
	require.GreaterOrEqual(t, elapsed, 20*time.Millisecond)

	fbConn.unlock()
}

func TestLockEventOperationReturnsContextErrorWhileBusy(t *testing.T) {
	t.Parallel()

	fbConn := &FbConn{status: connStatusBusy}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	err := fbConn.lockEventOperation(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, Timeout(err))
	require.True(t, SafeToRetry(err))
	require.Equal(t, context.DeadlineExceeded, fbConn.lockEventOperation(eventctx.Queue{Context: ctx}))
}
