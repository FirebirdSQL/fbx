package fbconn

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
