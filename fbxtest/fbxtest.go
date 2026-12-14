// Package fbxtest provides utilities for testing fbx and packages that integrate with fbx.
package fbxtest

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/firebirdsql/fbx"
	"github.com/firebirdsql/fbx/fbconn"
	"github.com/stretchr/testify/require"
)

// RequireUnixSocketDatabase returns the Unix socket test DSN for a server
// supporting Unix sockets. If present, FBX_TEST_DATABASE must point to the
// same server and is used to check its version before trying the socket.
func RequireUnixSocketDatabase(ctx context.Context, t testing.TB) string {
	t.Helper()
	connString := os.Getenv("FBX_TEST_UNIX_SOCKET_DATABASE")
	if connString == "" {
		t.Skip("set FBX_TEST_UNIX_SOCKET_DATABASE to test Unix socket connections")
	}

	probe := os.Getenv("FBX_TEST_DATABASE")
	if probe == "" {
		probe = connString
	}
	conn, err := fbconn.Connect(ctx, probe)
	require.NoError(t, err)
	version := conn.ServerVersion()
	require.NoError(t, conn.Close(ctx))
	if version.Major < 6 {
		t.Skipf("Unix domain sockets require server version 6 or later, found %s", version)
	}
	return connString
}

var AllQueryExecModes = []fbx.QueryExecMode{
	fbx.QueryExecModeCacheStatement,
	fbx.QueryExecModeExec,
}

// KnownTypeIDQueryExecModes is a slice of all query exec modes where the param and result TypeIDs are known before sending the query.
var KnownTypeIDQueryExecModes = []fbx.QueryExecMode{
	fbx.QueryExecModeCacheStatement,
}

// ConnTestRunner controls how a *fbx.Conn is created and closed by tests. All fields are required. Use DefaultConnTestRunner to get a
// ConnTestRunner with reasonable default values.
type ConnTestRunner struct {
	// CreateConfig returns a *fbx.ConnConfig suitable for use with fbx.ConnectConfig.
	CreateConfig func(ctx context.Context, t testing.TB) *fbx.ConnConfig

	// AfterConnect is called after conn is established. It allows for arbitrary connection setup before a test begins.
	AfterConnect func(ctx context.Context, t testing.TB, conn *fbx.Conn)

	// AfterTest is called after the test is run. It allows for validating the state of the connection before it is closed.
	AfterTest func(ctx context.Context, t testing.TB, conn *fbx.Conn)

	// CloseConn closes conn.
	CloseConn func(ctx context.Context, t testing.TB, conn *fbx.Conn)
}

// DefaultConnTestRunner returns a new ConnTestRunner with all fields set to reasonable default values.
func DefaultConnTestRunner() ConnTestRunner {
	return ConnTestRunner{
		CreateConfig: func(ctx context.Context, t testing.TB) *fbx.ConnConfig {
			config, err := fbx.ParseConfig("")
			if err != nil {
				t.Fatalf("ParseConfig failed: %v", err)
			}
			return config
		},
		AfterConnect: func(ctx context.Context, t testing.TB, conn *fbx.Conn) {},
		AfterTest:    func(ctx context.Context, t testing.TB, conn *fbx.Conn) {},
		CloseConn: func(ctx context.Context, t testing.TB, conn *fbx.Conn) {
			err := conn.Close(ctx)
			if err != nil {
				t.Errorf("Close failed: %v", err)
			}
		},
	}
}

func (ctr *ConnTestRunner) RunTest(ctx context.Context, t testing.TB, f func(ctx context.Context, t testing.TB, conn *fbx.Conn)) {
	t.Helper()

	config := ctr.CreateConfig(ctx, t)
	conn, err := fbx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("ConnectConfig failed: %v", err)
	}
	defer ctr.CloseConn(ctx, t, conn)

	ctr.AfterConnect(ctx, t, conn)
	f(ctx, t, conn)
	ctr.AfterTest(ctx, t, conn)
}

// RunWithQueryExecModes runs a f in a new test for each element of modes with a new connection created using connector.
// If modes is nil all fbx.QueryExecModes are tested.
func RunWithQueryExecModes(ctx context.Context, t *testing.T, ctr ConnTestRunner, modes []fbx.QueryExecMode, f func(ctx context.Context, t testing.TB, conn *fbx.Conn)) {
	if modes == nil {
		modes = AllQueryExecModes
	}

	for _, mode := range modes {
		ctrWithMode := ctr
		ctrWithMode.CreateConfig = func(ctx context.Context, t testing.TB) *fbx.ConnConfig {
			config := ctr.CreateConfig(ctx, t)
			config.DefaultQueryExecMode = mode
			return config
		}

		t.Run(mode.String(),
			func(t *testing.T) {
				ctrWithMode.RunTest(ctx, t, f)
			},
		)
	}
}

type ValueRoundTripTest struct {
	Param  any
	Result any
	Test   func(any) bool
}

func RunValueRoundTripTests(
	ctx context.Context,
	t testing.TB,
	ctr ConnTestRunner,
	modes []fbx.QueryExecMode,
	fbTypeName string,
	tests []ValueRoundTripTest,
) {
	t.Helper()

	if modes == nil {
		modes = AllQueryExecModes
	}

	ctr.RunTest(ctx, t, func(ctx context.Context, t testing.TB, conn *fbx.Conn) {
		t.Helper()

		sql := fmt.Sprintf("select cast(? as %s) from rdb$database", fbTypeName)

		for i, tt := range tests {
			for _, mode := range modes {
				err := conn.QueryRow(ctx, sql, mode, tt.Param).Scan(tt.Result)
				if err != nil {
					require.NoError(t, err, "%d. %v: %v", i, mode, err)
				}

				result := reflect.ValueOf(tt.Result)
				if result.Kind() == reflect.Pointer {
					result = result.Elem()
				}

				if !tt.Test(result.Interface()) {
					t.Errorf("%d. %v: unexpected result for %v: %v", i, mode, tt.Param, result.Interface())
				}
			}
		}
	})
}
