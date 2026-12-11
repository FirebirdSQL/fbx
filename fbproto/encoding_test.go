package fbproto

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
)

func TestEncodeString(t *testing.T) {
	tests := []struct {
		name    string
		charset string
		encoder *encoding.Encoder
		input   string
		want    string
	}{
		{name: "NONE", charset: "NONE", input: "raw\x00\xff", want: "raw\x00\xff"},
		{name: "custom encoder with NONE", charset: "NONE", encoder: charmap.ISO8859_1.NewEncoder(), input: "café", want: "caf\xe9"},
		{name: "UTF8", charset: "UTF8", input: "Привет", want: "Привет"},
		{name: "WIN1251", charset: "WIN1251", encoder: charmap.Windows1251.NewEncoder(), input: "Привет", want: "\xcf\xf0\xe8\xe2\xe5\xf2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enc := &Encoding{Charset: tt.charset, Encoder: tt.encoder}
			if tt.charset != "WIN1251" {
				var err error
				enc, err = NewEncoding(tt.charset)
				if err != nil {
					t.Fatal(err)
				}
				if tt.encoder != nil {
					enc.Encoder = tt.encoder
				}
			}

			got, err := enc.EncodeString(tt.input)
			if err != nil || got != tt.want {
				t.Errorf("EncodeString() = %q, %v; want %q, nil", got, err, tt.want)
			}
			gotBytes, err := enc.EncodeStringBytes(tt.input)
			if err != nil || string(gotBytes) != tt.want {
				t.Errorf("EncodeStringBytes() = %q, %v; want %q, nil", gotBytes, err, tt.want)
			}
		})
	}
}

func TestEncodeStringWithFailingCustomEncoder(t *testing.T) {
	enc, err := NewEncoding("NONE")
	require.NoError(t, err)

	wantErr := errors.New("custom encoder failed")
	transformer := &failingEncoderTransformer{err: wantErr}
	enc.Encoder = &encoding.Encoder{Transformer: transformer}

	got, err := enc.EncodeString("input")
	require.ErrorIs(t, err, wantErr)
	require.Empty(t, got)
	require.Equal(t, 1, transformer.resetCalls, "EncodeString must reset the transformer")

	gotBytes, err := enc.EncodeStringBytes("input")
	require.ErrorIs(t, err, wantErr)
	require.Empty(t, gotBytes)
	require.Equal(t, 2, transformer.resetCalls, "EncodeStringBytes must reset the transformer")
}

type failingEncoderTransformer struct {
	err        error
	resetCalls int
}

func (t *failingEncoderTransformer) Reset() {
	t.resetCalls++
}

func (t *failingEncoderTransformer) Transform(_, _ []byte, _ bool) (int, int, error) {
	return 0, 0, t.err
}

func BenchmarkXDRWriteStringNone(b *testing.B) {
	enc, err := NewEncoding("NONE")
	if err != nil {
		b.Fatal(err)
	}
	value := strings.Repeat("Firebird ", 32)
	var buf bytes.Buffer
	writer := NewXDRWriter(&buf)
	buf.Grow(len(value) + 8)

	b.ReportAllocs()
	for b.Loop() {
		buf.Reset()
		if err := writer.WriteString(value, enc); err != nil {
			b.Fatal(err)
		}
	}
}
