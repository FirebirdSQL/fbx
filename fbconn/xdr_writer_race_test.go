package fbconn

import (
	"context"
	"testing"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func TestArrayWriteConcurrentCancelRequest(t *testing.T) {
	payload := make([]byte, 1<<20)
	tx := &FBTransaction{Handle: 1}

	for _, tc := range []struct {
		name string
		run  func(*FbConn) error
	}{
		{"putArray", func(fbConn *FbConn) error {
			_, err := fbConn.putArray(context.Background(), tx, payload, len(payload), []byte{1, 2, 3})
			return err
		}},
		{"getArray", func(fbConn *FbConn) error {
			_, err := fbConn.getArray(context.Background(), tx, 1, fbproto.Isc_blr_long, len(payload), 4, payload)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &blockFirstWriteConn{
				writeStarted: make(chan struct{}),
				releaseWrite: make(chan struct{}),
			}
			fbConn := newCancelOperationTestFbConn(conn)
			fbConn.config = &Config{}
			t.Cleanup(func() {
				select {
				case <-conn.releaseWrite:
				default:
					close(conn.releaseWrite)
				}
				fbConn.asyncClose()
				waitCleanupDone(t, fbConn)
			})

			arrayDone := make(chan struct{})
			go func() {
				defer close(arrayDone)
				_ = tc.run(fbConn)
			}()
			<-conn.writeStarted

			cancelDone := make(chan error, 1)
			go func() {
				cancelDone <- fbConn.CancelRequest(context.Background())
			}()
			close(conn.releaseWrite)

			<-arrayDone
			require.NoError(t, <-cancelDone)
		})
	}
}
