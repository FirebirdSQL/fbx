package fbproto

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/transform"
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

func TestEncodingDecodeStringUsesReplacementTransformer(t *testing.T) {
	t.Parallel()

	enc, err := NewEncoding("UTF8")
	require.NoError(t, err)
	enc.Decoder.Transformer = charmap.ISO8859_1.NewDecoder().Transformer

	got, err := enc.DecodeString([]byte("\xc3\xa9"))
	require.NoError(t, err)
	require.Equal(t, "\u00C3\u00A9", got)
}

func TestEncodingDecodeStringReturnsReplacementTransformerError(t *testing.T) {
	t.Parallel()

	enc, err := NewEncoding("UTF8")
	require.NoError(t, err)
	wantErr := errors.New("replacement transformer failed")
	enc.Decoder.Transformer = failingTransformer{err: wantErr}

	got, err := enc.DecodeString([]byte("hello world"))
	require.ErrorIs(t, err, wantErr)
	require.Empty(t, got)
}

type failingTransformer struct {
	transform.NopResetter
	err error
}

func (t failingTransformer) Transform(_, _ []byte, _ bool) (int, int, error) {
	return 0, 0, t.err
}
