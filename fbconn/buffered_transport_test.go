package fbconn

import (
	"io"
	"net"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestBufferedTransportBreaksSimultaneousWriteDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		conn := newCancelOperationTestFbConn(client)
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
			conn.bgReader.StopAndWait()
		})
		payload := make([]byte, 32*1024)
		for i := range payload {
			payload[i] = byte(i / 1024)
		}
		request := []byte("client request")
		received := make([]byte, len(request))
		done := make(chan error, 1)
		go func() {
			defer func() { _ = server.Close() }()
			_, err := server.Write(payload)
			if err == nil {
				_, err = io.ReadFull(server, received)
			}
			done <- err
		}()

		buf := make([]byte, len(payload))
		_, err := io.ReadFull(conn.client, buf[:4])
		require.NoError(t, err)
		require.Positive(t, conn.bgReader.Buffered())

		// The pending server write must finish before the server can read the request.
		_, err = conn.writer.Write(request)
		require.NoError(t, err)
		require.NoError(t, conn.flushWithPotentialWriteReadDeadlock())
		require.NoError(t, <-done)
		require.Equal(t, request, received)
		conn.bgReader.StopAndWait()
		require.Equal(t, len(payload)-4, conn.bgReader.Buffered())
		_, err = io.ReadFull(conn.client, buf[4:])
		require.NoError(t, err)
		require.Equal(t, payload, buf)
		require.Zero(t, conn.bgReader.Buffered())
	})
}
