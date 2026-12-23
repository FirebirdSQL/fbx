package fbconn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

type cancelDeadlineErrorConn struct {
	noopConn
	cancel      context.CancelFunc
	deadlineSet chan struct{}
	setErr      error
	resetErr    error
	writeErr    error
}

func (c *cancelDeadlineErrorConn) Read([]byte) (int, error) {
	<-c.deadlineSet
	return 0, os.ErrDeadlineExceeded
}

func (c *cancelDeadlineErrorConn) Write(b []byte) (int, error) {
	c.cancel()
	<-c.deadlineSet
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(b), nil
}

func (c *cancelDeadlineErrorConn) SetDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		return c.resetErr
	}
	close(c.deadlineSet)
	return c.setErr
}

func TestSendCancelOperationDeadlineErrors(t *testing.T) {
	setErr := errors.New("set deadline failed")
	resetErr := errors.New("reset deadline failed")
	writeErr := errors.New("write failed")

	for _, tt := range []struct {
		name     string
		setErr   error
		resetErr error
		writeErr error
	}{
		{name: "success"},
		{name: "set deadline", setErr: setErr},
		{name: "reset deadline", resetErr: resetErr},
		{name: "set and reset deadline", setErr: setErr, resetErr: resetErr},
		{name: "write", writeErr: writeErr},
		{name: "write and reset deadline", writeErr: writeErr, resetErr: resetErr},
		{name: "write and both deadlines", writeErr: writeErr, setErr: setErr, resetErr: resetErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn := &cancelDeadlineErrorConn{
				cancel:      cancel,
				deadlineSet: make(chan struct{}),
				setErr:      tt.setErr,
				resetErr:    tt.resetErr,
				writeErr:    tt.writeErr,
			}
			fbConn := newCancelOperationTestFbConn(conn)
			t.Cleanup(func() {
				fbConn.asyncClose()
				waitCleanupDone(t, fbConn)
			})

			err := fbConn.sendCancelOperation(ctx, fbproto.Fb_cancel_raise)

			if tt.setErr == nil && tt.resetErr == nil && tt.writeErr == nil {
				require.NoError(t, err)
			}
			for _, wantErr := range []error{tt.setErr, tt.resetErr, tt.writeErr} {
				if wantErr != nil {
					require.ErrorIs(t, err, wantErr)
				}
			}
			wantClosed := tt.setErr != nil || tt.resetErr != nil
			require.Equal(t, wantClosed, fbConn.IsClosed())
			require.Equal(t, wantClosed, conn.closed.Load())
			if wantClosed {
				require.Error(t, fbConn.lock())
				waitCleanupDone(t, fbConn)
			}
		})
	}
}

func TestCancelRequestKeepsFallbackReadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = peer.Close() }()
		conn := newCancelOperationTestFbConn(client)
		h := &CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: time.Second}

		// Delay the return from writing op_cancel until after the deadline.
		writer := &blockFirstWriteConn{writeStarted: make(chan struct{}), releaseWrite: make(chan struct{})}
		conn.writer.Reset(writer)
		h.HandleCancel(t.Context())
		<-writer.writeStarted
		time.Sleep(h.DeadlineDelay)
		synctest.Wait()
		close(writer.releaseWrite)
		<-h.cancelFinishedChan

		// The outstanding operation must still time out, even with data available.
		go func() { _, _ = peer.Write([]byte{1}) }()
		var buf [1]byte
		_, err := conn.bgReader.Read(buf[:])
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		h.HandleUnwatchAfterCancel()
		_, err = conn.bgReader.Read(buf[:])
		require.NoError(t, err)
	})
}

func TestManualCancelRequestKeepsReadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = peer.Close() }()
		conn := newCancelOperationTestFbConn(client)
		type wrapped struct{ *DeadlineContextWatcherHandler }
		conn.config = &Config{BuildContextWatcherHandler: func(c *FbConn) ctxwatch.Handler {
			return &wrapped{&DeadlineContextWatcherHandler{Conn: c.Conn()}}
		}}
		conn.initContextWatcher()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		conn.contextWatcher.Watch(ctx)
		defer conn.contextWatcher.Unwatch()

		writer := &blockFirstWriteConn{writeStarted: make(chan struct{}), releaseWrite: make(chan struct{})}
		conn.writer.Reset(writer)
		done := make(chan error, 1)
		go func() { done <- conn.CancelRequest(ctx) }()
		<-writer.writeStarted
		cancel()
		synctest.Wait()
		close(writer.releaseWrite)
		require.NoError(t, <-done)
		go func() { _, _ = peer.Write([]byte{1}) }()
		_, err := conn.bgReader.Read(make([]byte, 1))
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	})
}

func TestLatePingCancellationDoesNotInterruptCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = peer.Close() }()
		conn := newCancelOperationTestFbConn(client)
		cfg, err := ParseConfig("database=employee")
		require.NoError(t, err)
		conn.config = cfg
		conn.initContextWatcher()

		// Hold the write until the background reader has buffered the Ping reply
		// and is waiting for more data. Cancellation interrupts that extra read.
		writer := &blockFirstWriteConn{writeStarted: make(chan struct{}), releaseWrite: make(chan struct{})}
		conn.writer.Reset(writer)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- conn.Ping(ctx) }()
		<-writer.writeStarted
		require.NoError(t, writeProbeResponse(fbproto.NewXDRWriter(peer), 0))
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(writer.releaseWrite)
		require.NoError(t, <-done)

		conn.writer.Reset(client)
		tx := &FBTransaction{Connection: conn, Handle: 42}
		go func() { done <- tx.Commit(t.Context()) }()
		r := fbproto.NewXDRReader(peer)
		for _, want := range []int{fbproto.Op_commit, tx.Handle} {
			got, err := r.ReadInt32()
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
		synctest.Wait()
		require.Empty(t, done, "Commit must wait for its own reply")
		require.NoError(t, writeProbeResponse(fbproto.NewXDRWriter(peer), 0))
		require.NoError(t, <-done)
		require.True(t, tx.Closed)
	})
}

func TestCheckConnDeadlineReset(t *testing.T) {
	for _, resetErr := range []error{nil, errors.New("reset failed")} {
		synctest.Test(t, func(t *testing.T) {
			wire := &cancelDeadlineErrorConn{deadlineSet: make(chan struct{}), resetErr: resetErr}
			cfg, err := ParseConfig("database=employee")
			require.NoError(t, err)
			conn, err := Construct(&HijackedConn{Conn: wire, Config: cfg, Client: fbproto.NewClient(wire, wire, nil)})
			require.NoError(t, err)
			defer conn.asyncClose()

			err = conn.CheckConn()
			require.ErrorIs(t, err, resetErr)
			require.Equal(t, resetErr != nil, conn.IsClosed())
		})
	}
}

func TestPingAndEventIOErrors(t *testing.T) {
	for _, op := range []string{"Ping", "ConnectRequest", "QueueEvent", "CancelEvent"} {
		for _, tc := range []struct{ phase, outcome string }{
			{"write", "active"},
			{"write", "canceled"},
			{"write", "deadline"},
			{"read", "active"},
		} {
			t.Run(op+"/"+tc.phase+"/"+tc.outcome, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, interrupt, want := serviceContextTestContext(t, tc.outcome)
					ioErr := &fbconnError{err: os.ErrDeadlineExceeded, safeToRetry: true}
					wire := &prepareCleanupTestConn{cancelOnWrite: interrupt}
					conn := newDetachTestConn(wire)
					if tc.phase == "read" {
						conn.client.Rebind(iotest.ErrReader(ioErr), conn.writer)
					} else {
						wire.writeErr = ioErr
					}
					var err error
					switch op {
					case "Ping":
						err = conn.Ping(ctx)
					case "ConnectRequest":
						err = conn.QueueEvent(ctx, &EventHandle{})
					case "QueueEvent":
						conn.eventChannel = &eventChannel{}
						handle := &EventHandle{eventNameBytes: []byte("evt")}
						err = conn.QueueEvent(ctx, handle)
						require.Zero(t, handle.EventID())
					case "CancelEvent":
						conn.eventChannel = &eventChannel{}
						err = conn.CancelEvent(ctx, &EventHandle{localID: 1})
					}
					require.ErrorIs(t, err, ioErr)
					if want != nil {
						require.ErrorIs(t, err, want)
					} else {
						require.NotErrorIs(t, err, context.Canceled)
						require.NotErrorIs(t, err, context.DeadlineExceeded)
					}
					require.Equal(t, want != context.Canceled, Timeout(err))
					require.False(t, SafeToRetry(err))
					require.True(t, conn.IsClosed())
					waitCleanupDone(t, conn)
				})
			})
		}
	}
}

func TestEventDeadlineResetFailure(t *testing.T) {
	for _, op := range []string{"ConnectRequest", "QueueEvent", "CancelEvent"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resetErr := &fbconnError{msg: "reset failed", safeToRetry: true}
			wire := &cancelDeadlineErrorConn{cancel: cancel, deadlineSet: make(chan struct{}), resetErr: resetErr}
			cfg, err := ParseConfig("database=employee")
			require.NoError(t, err)
			cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("dialed the event channel after the main connection closed")
				return nil, resetErr
			}
			conn, err := Construct(&HijackedConn{Conn: wire, Config: cfg, Client: fbproto.NewClient(wire, wire, nil)})
			require.NoError(t, err)
			defer conn.asyncClose()
			// A successful response is already available when Unwatch resets the deadline.
			conn.peekedMsg = &fbproto.OpResponse{Data: []byte{0, 0, 0, 1}}
			if op != "ConnectRequest" {
				conn.eventChannel = &eventChannel{}
			}
			handle := &EventHandle{eventNameBytes: []byte("evt")}
			if op == "CancelEvent" {
				handle.assignNewLocalID()
				require.NoError(t, conn.CancelEvent(ctx, handle))
			} else {
				err = conn.QueueEvent(ctx, handle)
				require.ErrorIs(t, err, resetErr)
				require.False(t, SafeToRetry(err))
			}
			require.Zero(t, handle.EventID())
			require.True(t, conn.IsClosed())
			waitCleanupDone(t, conn)
		})
	}
}

func TestDeadlineResetAfterSuccessfulReply(t *testing.T) {
	for _, step := range []string{"Begin", "StartTransaction", "CreateBlob", "Batch.Create", "Batch.Send", "Execute", "Commit"} {
		t.Run(step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resetErr := &fbconnError{msg: "reset failed", safeToRetry: true}
			wire := &cancelDeadlineErrorConn{cancel: cancel, deadlineSet: make(chan struct{}), resetErr: resetErr}
			cfg, err := ParseConfig("database=employee")
			require.NoError(t, err)
			cfg.Autocommit = true
			enc, err := fbproto.NewEncoding("UTF8")
			require.NoError(t, err)
			conn, err := Construct(&HijackedConn{Conn: wire, Config: cfg, Client: fbproto.NewClient(wire, wire, enc)})
			require.NoError(t, err)
			defer conn.asyncClose()
			conn.peekedMsg = &fbproto.OpResponse{Object: 42}
			tx := &FBTransaction{Connection: conn, Handle: 42}
			if step != "Begin" && step != "StartTransaction" {
				conn.internalTransaction = tx
			}

			switch step {
			case "Begin", "Execute":
				err = conn.ExecImmediate(ctx, "update t set v = 1")
				require.False(t, conn.ActiveExplicitTx())
			case "StartTransaction":
				tx, err = conn.StartTransaction(ctx)
				require.Nil(t, tx)
			case "CreateBlob":
				var blob FBBlob
				blob, _, err = conn.CreateBlob(ctx, tx, nil)
				require.Nil(t, blob)
			case "Batch.Create", "Batch.Send":
				var syncReply bytes.Buffer
				require.NoError(t, writeProbeResponse(fbproto.NewXDRWriter(&syncReply), 0))
				conn.client.Rebind(&syncReply, conn.writer)
				conn.protocolVersion = fbproto.PROTOCOL_VERSION17
				info := &StatementInfo{
					ParametersDescriptors: []fbproto.FieldDescriptor{{Type: fbproto.SQL_TYPE_LONG, Length: 4}},
				}
				st := &Statement{conn: conn, Description: &StatementDescription{StatementHandle: 42, StatementInfo: info}}
				b := st.NewBatch(BatchConfig{})
				if step == "Batch.Create" {
					err = b.Create(ctx)
				} else {
					b.state = batchStateCreated
					err = b.Send(ctx, [][]byte{{0, 0, 0, 1}})
				}
			case "Commit":
				err = conn.commitInternalTx(ctx, tx)
				require.NoError(t, err, "the server confirmed the commit")
				require.True(t, tx.Closed)
			}
			require.True(t, conn.IsClosed())
			if step != "Commit" {
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, ErrConnClosed)
				require.ErrorIs(t, err, resetErr)
				require.Equal(t, step == "Begin", SafeToRetry(err))
			}
			waitCleanupDone(t, conn)
		})
	}
}

func TestPingDeadlineErrors(t *testing.T) {
	failure := &fbconnError{msg: "deadline failed", safeToRetry: true}
	writeErr := errors.New("ping write failed")
	for _, tt := range []struct {
		name              string
		set, reset, write error
		want              error
	}{
		{name: "late cancellation"},
		{name: "set", set: failure, want: failure},
		{name: "reset", reset: failure, want: failure},
		{name: "preserve write error", reset: failure, write: writeErr, want: writeErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wire := &cancelDeadlineErrorConn{
				cancel: cancel, deadlineSet: make(chan struct{}),
				setErr: tt.set, resetErr: tt.reset, writeErr: tt.write,
			}
			cfg, err := ParseConfig("database=employee")
			require.NoError(t, err)
			conn, err := Construct(&HijackedConn{Conn: wire, Config: cfg, Client: fbproto.NewClient(wire, wire, nil)})
			require.NoError(t, err)
			defer conn.asyncClose()
			conn.peekedMsg = &fbproto.OpResponse{}
			err = conn.Ping(ctx)
			require.ErrorIs(t, err, tt.want)
			require.Equal(t, tt.want != nil, conn.IsClosed())
			require.False(t, SafeToRetry(err))
		})
	}
}

func TestConnectCancelDuringBuildFrontend(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel request"} {
		t.Run(mode, func(t *testing.T) {
			client, server := net.Pipe()
			defer func() { _ = client.Close() }()
			defer func() { _ = server.Close() }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg, err := ParseConfig("host=127.0.0.1 database=employee")
			require.NoError(t, err)
			cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return client, nil }
			if mode == "cancel request" {
				cfg.BuildContextWatcherHandler = func(c *FbConn) ctxwatch.Handler {
					return &CancelRequestContextWatcherHandler{Conn: c}
				}
			}
			build := cfg.BuildFrontend
			cfg.BuildFrontend = func(r io.Reader, w io.Writer) *fbproto.Client {
				timer := time.AfterFunc(time.Second, func() { _ = server.Close() })
				defer timer.Stop()
				cancel()
				_, err := r.Read(make([]byte, 1))
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				return build(r, w)
			}
			conn, err := ConnectConfig(ctx, cfg)
			require.Nil(t, conn)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestConnectDeadlineResetFailure(t *testing.T) {
	for _, tc := range []struct {
		target        connectTarget
		create        bool
		cancelRequest bool
	}{
		{target: connectTargetDatabase},
		{target: connectTargetService},
		{target: connectTargetDatabase, create: true},
		{target: connectTargetDatabase, cancelRequest: true},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		wire := &cancelDeadlineErrorConn{
			cancel: cancel, deadlineSet: make(chan struct{}), resetErr: errors.New("reset failed"),
		}
		cfg, err := ParseConfig("host=127.0.0.1 database=employee user=sysdba")
		require.NoError(t, err)
		cfg.AuthPluginList = []string{"Legacy_Auth"}
		cfg.CreateDatabase = tc.create
		if tc.cancelRequest {
			cfg.BuildContextWatcherHandler = func(c *FbConn) ctxwatch.Handler {
				return &CancelRequestContextWatcherHandler{Conn: c}
			}
		}
		if tc.create {
			cfg.Fallbacks = []*FallbackConfig{{Host: "127.0.0.2", Port: cfg.Port}}
			// A retryable socket error cannot authorize another op_create.
			wire.resetErr = &fbconnError{msg: "reset failed", safeToRetry: true}
		}
		cfg.DialFunc = func(_ context.Context, _, addr string) (net.Conn, error) {
			require.NotContains(t, addr, "127.0.0.2", "must not create a second database")
			return wire, nil
		}
		var replies bytes.Buffer
		w := fbproto.NewXDRWriter(&replies)
		encoding, err := fbproto.NewEncoding("UTF8")
		require.NoError(t, err)
		require.NoError(t, writeAuthenticatedProbeAccept(w, encoding))
		require.NoError(t, writeProbeResponse(w, 42))
		if tc.target == connectTargetDatabase {
			require.NoError(t, writeProbeResponseData(w, 0, []byte{fbproto.Isc_info_end}))
			cfg.ValidateConnect = func(context.Context, *FbConn) error {
				t.Fatal("ValidateConnect received a closed connection")
				return nil
			}
		}
		cfg.BuildFrontend = func(_ io.Reader, out io.Writer) *fbproto.Client {
			return fbproto.NewClient(&replies, out, encoding)
		}
		conn, err := connectConfig(ctx, cfg, tc.target)
		cancel()
		require.Nil(t, conn)
		require.ErrorIs(t, err, wire.resetErr)
		require.False(t, SafeToRetry(err))
		require.Zero(t, replies.Len())
	}
}

func TestConnectClosedDuringUnwatch(t *testing.T) {
	cfg, err := ParseConfig("host=127.0.0.1 database=employee user=sysdba")
	require.NoError(t, err)
	cfg.AuthPluginList = []string{"Legacy_Auth"}
	var replies bytes.Buffer
	w := fbproto.NewXDRWriter(&replies)
	encoding, err := fbproto.NewEncoding("UTF8")
	require.NoError(t, err)
	require.NoError(t, writeAuthenticatedProbeAccept(w, encoding))
	require.NoError(t, writeProbeResponse(w, 42))
	require.NoError(t, writeProbeResponseData(w, 0, []byte{fbproto.Isc_info_end}))
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return &deferredExecuteScriptConn{responses: bytes.NewReader(replies.Bytes())}, nil
	}
	var openAtUnwatch bool
	cfg.BuildContextWatcherHandler = func(c *FbConn) ctxwatch.Handler {
		return &serviceContextHandler{unwatch: func() {
			openAtUnwatch = !c.IsClosed()
			c.asyncClose()
		}}
	}
	cfg.AfterConnect = func(context.Context, *FbConn) error {
		t.Fatal("AfterConnect received a closed connection")
		return nil
	}
	conn, err := ConnectConfig(t.Context(), cfg)
	require.True(t, openAtUnwatch)
	require.Nil(t, conn)
	require.ErrorIs(t, err, ErrConnClosed)
}

func BenchmarkSendCancelOperation(b *testing.B) {
	for _, cancellable := range []bool{false, true} {
		name := "Background"
		if cancellable {
			name = "Cancellable"
		}
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			if cancellable {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
			}
			fbConn := newCancelOperationTestFbConn(&noopConn{})
			b.Cleanup(func() {
				fbConn.asyncClose()
				<-fbConn.CleanupDone()
			})
			b.ReportAllocs()
			for b.Loop() {
				if err := fbConn.sendCancelOperation(ctx, fbproto.Fb_cancel_raise); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
