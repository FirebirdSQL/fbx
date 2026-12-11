package fbtype

import (
	"errors"
	"testing"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"
)

func TestEncodeFBString(t *testing.T) {
	enc, err := fbproto.NewEncoding("NONE")
	require.NoError(t, err)

	const byteCount = 256
	var allBytes [byteCount]byte
	for i := range allBytes {
		allBytes[i] = byte(i)
	}

	t.Run("empty input at zero limit", func(t *testing.T) {
		got, err := encodeFBString("", 0, enc)
		require.NoError(t, err)
		require.Equal(t, []byte{}, got)
	})

	t.Run("all byte values at exact limit", func(t *testing.T) {
		got, err := encodeFBString(string(allBytes[:]), byteCount, enc)
		require.NoError(t, err)
		require.Equal(t, allBytes[:], got)
	})

	t.Run("one byte over limit", func(t *testing.T) {
		got, err := encodeFBString(string(allBytes[:]), byteCount-1, enc)
		require.EqualError(t, err, "string truncation")
		require.Nil(t, got)
	})

	t.Run("encoder error takes precedence over truncation", func(t *testing.T) {
		encoderErr := errors.New("custom encoder failed")
		custom := *enc
		custom.Encoder = &encoding.Encoder{Transformer: failingStringTransformer{err: encoderErr}}

		got, err := encodeFBString("too long", 1, &custom)
		require.ErrorIs(t, err, encoderErr)
		require.Nil(t, got)
	})
}

type failingStringTransformer struct {
	transform.NopResetter
	err error
}

func (t failingStringTransformer) Transform(_, _ []byte, _ bool) (int, int, error) {
	return 0, 0, t.err
}
