package fbservice_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/firebirdsql/fbx/fbservice"
	"github.com/firebirdsql/fbx/fbxtest"
	"github.com/stretchr/testify/require"
)

func TestManagerUnixSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	connString := fbxtest.RequireUnixSocketDatabase(ctx, t)

	manager, err := fbservice.NewManager(connString)
	require.NoError(t, err)
	require.NoError(t, manager.TraceList(ctx, fbservice.TraceOptions{Output: io.Discard}))
}
