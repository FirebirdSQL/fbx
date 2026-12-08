package fbproto

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

func TestEncodingDecodeStringUsesReplacementDecoder(t *testing.T) {
	t.Parallel()

	enc, err := NewEncoding("UTF8")
	require.NoError(t, err)
	enc.Decoder = charmap.ISO8859_1.NewDecoder()

	// These bytes are also valid UTF-8, where they would decode to one rune.
	got, err := enc.DecodeString([]byte("\xc3\xa9"))
	require.NoError(t, err)
	require.Equal(t, "\u00C3\u00A9", got)
}
