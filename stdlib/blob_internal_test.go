package stdlib

import (
	"io"
	"strings"
	"testing"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func TestBlobTextRepairsTruncatedUTF8(t *testing.T) {
	t.Parallel()

	enc, err := fbproto.NewEncoding("UTF8")
	require.NoError(t, err)
	blob := Blob{
		rc:       io.NopCloser(strings.NewReader("a\xe2\x82")),
		encoding: enc,
	}

	got, err := blob.Text()
	require.NoError(t, err)
	require.Equal(t, "a\uFFFD", got)
}
