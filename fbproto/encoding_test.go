package fbproto

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/transform"
)

func TestEncodingDecodeStringDummyIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		charset string
		src     []byte
		want    string
	}{
		{name: "NONE empty", charset: "NONE", src: nil, want: ""},
		{name: "NONE empty slice", charset: "NONE", src: []byte{}, want: ""},
		{name: "NONE raw bytes", charset: "NONE", src: []byte("raw\x00\xff"), want: "raw\x00\xff"},
		{name: "ASCII raw bytes", charset: "ASCII", src: []byte("raw\x00\xff"), want: "raw\x00\xff"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enc, err := NewEncoding(tt.charset)
			require.NoError(t, err)

			got, err := enc.DecodeString(tt.src)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestEncodingDecodeStringCustomDecoderSkipsDummyFastPath(t *testing.T) {
	t.Parallel()

	enc, err := NewEncoding("NONE")
	require.NoError(t, err)
	enc.Decoder = charmap.ISO8859_1.NewDecoder()

	got, err := enc.DecodeString([]byte("\xe9"))
	require.NoError(t, err)
	require.Equal(t, "é", got)
}

func TestEncodingDecodeStringCustomTransformerSkipsDummyFastPath(t *testing.T) {
	t.Parallel()

	enc, err := NewEncoding("ASCII")
	require.NoError(t, err)
	transformer := &countingTransformer{}
	enc.Decoder.Transformer = transformer

	got, err := enc.DecodeString([]byte("hi"))
	require.NoError(t, err)
	require.Equal(t, "hi", got)
	require.Positive(t, transformer.transformCalls, "custom transformer must be used")
}

type countingTransformer struct {
	transform.NopResetter
	transformCalls int
}

func (t *countingTransformer) Transform(dst, src []byte, atEOF bool) (int, int, error) {
	t.transformCalls++
	n := copy(dst, src)
	return n, n, nil
}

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
		{name: "UTF8", charset: "UTF8", input: "café €", want: "café €"},
		{name: "WIN1251", charset: "WIN1251", encoder: charmap.Windows1251.NewEncoder(), input: "Price: €10", want: "Price: \x8810"},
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
