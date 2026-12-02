package fbconn

import (
	"testing"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func TestParseServerVersion(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		expected ServerVersion
	}{
		{
			name: "Firebird",
			raw:  "WI-V5.0.3.1683 Firebird 5.0",
			expected: ServerVersion{
				Major: 5,
				Minor: 0,
				Patch: 3,
				Build: 1683,
			},
		},
		{
			name: "RedDatabase",
			raw:  "LI-V6.0.1.42 RedDatabase 6.0",
			expected: ServerVersion{
				Major: 6,
				Minor: 0,
				Patch: 1,
				Build: 42,
			},
		},
		{
			name:     "snapshot",
			raw:      "LI-T6.0.0.2459 Firebird 6.0 2f725cf",
			expected: ServerVersion{Major: 6, Build: 2459},
		},
		{
			name:     "experimental",
			raw:      "LI-X6.1.2.3456 Firebird 6.1",
			expected: ServerVersion{Major: 6, Minor: 1, Patch: 2, Build: 3456},
		},
		{
			name:     "development suffix",
			raw:      "LI-T6.0.0.2459-dev Firebird 6.0",
			expected: ServerVersion{Major: 6, Build: 2459},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := parseServerVersion(tt.raw)
			require.NoError(t, err)
			require.Equal(t, tt.expected, actual)
			require.Equal(t, tt.expected.String(), actual.String())

			serviceVersion, err := parseServiceServerVersion(serviceVersionReply(tt.raw))
			require.NoError(t, err)
			require.Equal(t, tt.expected, serviceVersion)
		})
	}
}

func TestParseServerVersionRejectsInvalidValue(t *testing.T) {
	_, err := parseServerVersion("Firebird version unknown")
	require.EqualError(t, err, `server version string parsing error: "Firebird version unknown"`)
	for _, raw := range []string{"WI-V4 Firebird", "LI-V4.0.0.0", "junk LI-V4.0.0.0 Firebird 4.0"} {
		_, err := parseServerVersion(raw)
		require.Error(t, err, "%q", raw)
	}
}

func TestParseDatabaseInfoVersionEntries(t *testing.T) {
	first := "LI-T6.0.0.2459-dev Firebird 6.0"
	second := "LI-V4.0.6.3221 Firebird 4.0/tcp/server/P17:C"
	entries := append([]byte{2, byte(len(first))}, first...)
	entries = append(entries, byte(len(second)))
	entries = append(entries, second...)
	info := append(tagBufferValue(fbproto.Isc_info_firebird_version, entries), fbproto.Isc_info_end)

	var conn FbConn
	require.NoError(t, conn.parseDatabaseInfo(info))
	require.Equal(t, ServerVersion{Major: 6, Build: 2459}, conn.serverVersion)
	require.Equal(t, 6, conn.serverMajorVersion)
}

func TestParseDatabaseInfoRejectsMalformedVersionEntries(t *testing.T) {
	for name, entries := range map[string][]byte{
		"missing count":         nil,
		"zero count":            {0},
		"missing entry":         {1},
		"truncated entry":       {1, 2, 'x'},
		"trailing bytes":        {1, 1, 'x', 'y'},
		"invalid first version": append([]byte{2, 1, 'x', byte(len("LI-V4.0.0.0 Firebird 4.0"))}, "LI-V4.0.0.0 Firebird 4.0"...),
	} {
		t.Run(name, func(t *testing.T) {
			info := append(tagBufferValue(fbproto.Isc_info_firebird_version, entries), fbproto.Isc_info_end)
			var conn FbConn
			require.Error(t, conn.parseDatabaseInfo(info))
		})
	}
}

func TestServerVersionCompare(t *testing.T) {
	version := ServerVersion{Major: 5, Minor: 0, Patch: 3}

	require.Equal(t, "5.0.3.0", version.String())
	require.Equal(t, -1, version.Compare(5, 0, 4))
	require.Equal(t, 0, version.Compare(5, 0, 3))
	require.Equal(t, 1, version.Compare(4, 99, 99))
	require.True(t, version.AtLeast(5, 0, 3))
	require.False(t, version.AtLeast(5, 1, 0))
}
