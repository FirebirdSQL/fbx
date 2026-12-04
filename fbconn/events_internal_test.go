package fbconn

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbproto/vax"
	"github.com/stretchr/testify/require"
)

type testEventHandler struct {
	calls int
}

func (h *testEventHandler) EventOccurred(*EventHandle) {
	h.calls++
}

func TestQueueEventAfterConstructUnix(t *testing.T) {
	connString := os.Getenv("FBX_TEST_UNIX_SOCKET_DATABASE")
	if connString == "" {
		t.Skip("set FBX_TEST_UNIX_SOCKET_DATABASE to test Unix socket connections")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	conn, err := Connect(ctx, connString)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close(ctx)) }()
	if conn.ServerVersion().Major < 6 {
		t.Skip("Unix domain sockets require Firebird 6 or later")
	}

	require.NoError(t, conn.SyncConn(ctx))
	hijacked, err := conn.Hijack()
	require.NoError(t, err)
	restored, err := Construct(hijacked)
	if err != nil {
		require.NoError(t, hijacked.Conn.Close())
	}
	require.NoError(t, err)
	defer func() { require.NoError(t, restored.Close(ctx)) }()

	handle, err := restored.CreateEventHandle("FBX_CONSTRUCT_UNIX", &testEventHandler{})
	require.NoError(t, err)
	require.NoError(t, restored.QueueEvent(ctx, handle))
	require.NoError(t, restored.CancelEvent(ctx, handle))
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

	fbConn := &FbConn{}
	firstErr := errors.New("first channel failure")
	secondErr := errors.New("secondary close failure")

	fbConn.setEventError(firstErr)
	fbConn.setEventError(secondErr)

	got := fbConn.takeEventError()
	require.ErrorIs(t, got, firstErr)
	require.NotErrorIs(t, got, secondErr)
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
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
