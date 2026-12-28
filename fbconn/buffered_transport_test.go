package fbconn

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbproto/wirecrypt"
	"github.com/stretchr/testify/require"
)

func TestServiceAttachEnablesDecodedReads(t *testing.T) {
	var wire bytes.Buffer
	require.NoError(t, writeProbeAcceptWithOptions(fbproto.NewXDRWriter(&wire), nil, fbproto.Op_accept, nil, true))
	server := fbproto.NewClient(nil, &wire, nil)
	require.NoError(t, server.EnableCompression())
	t.Cleanup(func() { require.NoError(t, server.CloseCompression()) })
	w := fbproto.NewXDRWriter(server)
	require.NoError(t, writeProbeResponse(w, 42))
	require.NoError(t, w.WriteInt32(fbproto.Op_dummy))
	require.NoError(t, w.WriteInt32(fbproto.Op_dummy))
	require.NoError(t, server.Flush())

	config, err := ParseConfig("firebird://sysdba:masterkey@127.0.0.1/employee?wire_compression=true&wire_crypt=false")
	require.NoError(t, err)
	config.AuthPluginList = []string{"Legacy_Auth"}
	config.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return &deferredExecuteScriptConn{responses: bytes.NewReader(wire.Bytes())}, nil
	}
	service, err := ConnectServiceConfig(context.Background(), testServiceConfig(config))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close(context.Background())) })
	msg, err := service.conn.client.ReadMessage()
	require.NoError(t, err)
	require.IsType(t, &fbproto.OpDummy{}, msg)
	require.True(t, service.conn.client.HasBufferedData())
	msg, err = service.conn.client.ReadMessage()
	require.NoError(t, err)
	require.IsType(t, &fbproto.OpDummy{}, msg)
	require.False(t, service.conn.client.HasBufferedData())
}

func TestSyncConnDrainsDecodedBytes(t *testing.T) {
	for _, tt := range []struct {
		name       string
		compressed bool
		dataSize   int
		readAhead  bool
	}{
		{"dummy in decoded buffer", false, 0, true},
		{"dummy in inflater", true, 8192 - 24, true}, // op_response has 24 bytes of framing.
		{"manually configured compressed client", true, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, peer := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = peer.Close()
			})
			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, client.SetDeadline(deadline))
			require.NoError(t, peer.SetDeadline(deadline))
			conn := newDetachTestConn(client)
			var replies bytes.Buffer
			server := fbproto.NewClient(peer, &replies, nil)
			for _, c := range []*fbproto.Client{conn.client, server} {
				if tt.compressed {
					require.NoError(t, c.EnableCompression())
				} else {
					codec, err := wirecrypt.NewSymmetricCodec("ChaCha", []byte("sync"), make([]byte, 12))
					require.NoError(t, err)
					c.SetCodec("ChaCha", codec)
				}
			}
			if tt.readAhead {
				conn.client.BufferReads()
			}
			var raw int
			var buffered bool
			done := make(chan error, 1)
			go func() {
				_, err := conn.ReceiveMessage(context.Background())
				if err == nil {
					raw, buffered = conn.bgReader.Buffered(), conn.client.HasBufferedData()
					err = conn.SyncConn(context.Background())
				}
				done <- err
			}()

			w := fbproto.NewXDRWriter(server)
			send := func() {
				t.Helper()
				require.NoError(t, server.Flush())
				_, err := replies.WriteTo(peer)
				require.NoError(t, err)
			}
			sendDummyAndExpectPing := func() {
				t.Helper()
				require.NoError(t, w.WriteInt32(fbproto.Op_dummy))
				send()
				op, err := fbproto.NewXDRReader(server).ReadInt32()
				require.NoError(t, err)
				require.Equal(t, fbproto.Op_ping, op)
			}
			require.NoError(t, writeProbeResponseData(w, 0, make([]byte, tt.dataSize)))
			sendDummyAndExpectPing()
			if tt.compressed {
				// Separate zlib flushes can arrive together in one transport read.
				require.NoError(t, writeProbeResponse(w, 0))
				require.NoError(t, server.Flush())
				sendDummyAndExpectPing()
			} else {
				// The final permitted ping must still be checked for a clean connection.
				for range 9 {
					require.NoError(t, writeProbeResponse(w, 0))
					sendDummyAndExpectPing()
				}
			}
			require.NoError(t, writeProbeResponse(w, 0))
			send()
			require.NoError(t, <-done)
			require.Zero(t, raw)
			require.True(t, buffered)
			require.False(t, conn.client.HasBufferedData())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, conn.SyncConn(ctx)) // The peer is idle after the last reply.
		})
	}
}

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
