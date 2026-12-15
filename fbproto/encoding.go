package fbproto

import (
	"fmt"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

type Encoding struct {
	Charset         string
	Encoder         *encoding.Encoder
	Decoder         *encoding.Decoder
	MaxBytesPerChar uint32
	CharacterSetId  int32
}

type utf8TextDecoder struct{ transform.Transformer }

// The UTF-8 transformer in x/text is stateless. Share its marker while keeping
// each Decoder independently replaceable.
var utf8TextTransformer = &utf8TextDecoder{unicode.UTF8.NewDecoder().Transformer}

func newUTF8TextDecoder() *encoding.Decoder {
	return &encoding.Decoder{Transformer: utf8TextTransformer}
}

// DecodeString decodes a complete text value using the configured decoder.
func (e *Encoding) DecodeString(src []byte) (string, error) {
	// Identify the transformer so a caller-supplied decoder is still used.
	if e.Decoder.Transformer == utf8TextTransformer && utf8.Valid(src) {
		return string(src), nil
	}
	if _, ok := e.Decoder.Transformer.(*DummyTranscoder); ok {
		return string(src), nil
	}
	decoded, err := e.Decoder.Bytes(src)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

// EncodeString encodes src in the configured character set.
func (e *Encoding) EncodeString(src string) (string, error) {
	if _, ok := e.Encoder.Transformer.(*DummyTranscoder); ok {
		return src, nil
	}
	return e.Encoder.String(src)
}

// EncodeStringBytes encodes src into a byte slice.
func (e *Encoding) EncodeStringBytes(src string) ([]byte, error) {
	if _, ok := e.Encoder.Transformer.(*DummyTranscoder); ok {
		return []byte(src), nil
	}
	return e.Encoder.Bytes([]byte(src))
}

type DummyTranscoder struct {
}

func (*DummyTranscoder) Transform(dst, src []byte, atEOF bool) (nDst, nSrc int, err error) {
	n := len(src)
	copy(dst[:], src[:])
	return n, n, nil
}

func (*DummyTranscoder) Reset() {}

func (*DummyTranscoder) Bytes(src []byte) ([]byte, error) {
	return src, nil
}
func (*DummyTranscoder) String(src string) (string, error) {
	return src, nil
}

func CharacterSetIdIntoName(id int32) (cs string, err error) {
	switch id {
	case 0:
		cs = "NONE"
	case 1:
		cs = "OCTETS"
	case 2:
		cs = "ASCII"
	case 3:
		cs = "UNICODE_FSS"
	case 4:
		cs = "UTF8"
	case 127:
		cs = "CS_dynamic"
	default:
		return "", fmt.Errorf("unknown or unsupported charset id: %d", id)
	}
	return
}

func NewDummyEncoder() *encoding.Encoder {
	return &encoding.Encoder{Transformer: &DummyTranscoder{}}
}

func NewDummyDecoder() *encoding.Decoder {
	return &encoding.Decoder{Transformer: &DummyTranscoder{}}
}

func NewEncoding(charset string) (*Encoding, error) {
	e := &Encoding{Charset: charset}
	switch charset {
	case "NONE":
		e.Encoder = NewDummyEncoder()
		e.Decoder = NewDummyDecoder()
		e.MaxBytesPerChar = 1
		e.CharacterSetId = 0
	case "OCTETS":
		e.Encoder = NewDummyEncoder()
		e.Decoder = NewDummyDecoder()
		e.MaxBytesPerChar = 1
		e.CharacterSetId = 1
	case "ASCII":
		e.Encoder = NewDummyEncoder()
		e.Decoder = NewDummyDecoder()
		e.MaxBytesPerChar = 1
		e.CharacterSetId = 2
	case "UNICODE_FSS":
		e.Encoder = unicode.UTF8.NewEncoder()
		e.Decoder = newUTF8TextDecoder()
		e.MaxBytesPerChar = 3
		e.CharacterSetId = 3
	case "UTF8", "CS_dynamic":
		e.Encoder = unicode.UTF8.NewEncoder()
		e.Decoder = newUTF8TextDecoder()
		e.MaxBytesPerChar = 4
		e.CharacterSetId = 4
	//case "SJIS_0208":
	//	encoding.Encoder = japanese.ShiftJIS.NewEncoder()
	//	encoding.Decoder = japanese.ShiftJIS.NewDecoder()
	//case "EUCJ_0208":
	//	encoding.Encoder = japanese.EUCJP.NewEncoder()
	//	encoding.Decoder = japanese.EUCJP.NewDecoder()
	//case "ISO8859_1":
	//	encoding.Encoder = charmap.ISO8859_1.NewEncoder()
	//	encoding.Decoder = charmap.ISO8859_1.NewDecoder()
	//case "ISO8859_2":
	//	dec := charmap.ISO8859_2.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_3":
	//	dec := charmap.ISO8859_3.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_4":
	//	dec := charmap.ISO8859_5.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_5":
	//	dec := charmap.ISO8859_5.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_6":
	//	dec := charmap.ISO8859_6.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_7":
	//	dec := charmap.ISO8859_7.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_8":
	//	dec := charmap.ISO8859_8.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_9":
	//	dec := charmap.ISO8859_9.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "ISO8859_13":
	//	dec := charmap.ISO8859_13.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "KSC_5601":
	//	dec := korean.EUCKR.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1250":
	//	dec := charmap.Windows1250.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1251":
	//	dec := charmap.Windows1251.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1252":
	//	dec := charmap.Windows1252.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1253":
	//	dec := charmap.Windows1252.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1254":
	//	dec := charmap.Windows1252.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "BIG_5":
	//	dec := traditionalchinese.Big5.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "GB_2312":
	//	dec := simplifiedchinese.HZGB2312.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1255":
	//	dec := charmap.Windows1255.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1256":
	//	dec := charmap.Windows1256.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1257":
	//	dec := charmap.Windows1257.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "KOI8R":
	//	dec := charmap.KOI8R.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "KOI8U":
	//	dec := charmap.KOI8U.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	//case "WIN1258":
	//	dec := charmap.Windows1258.NewDecoder()
	//	v, _ := dec.Bytes(raw_value)
	//	return string(v)
	default:
		return nil, fmt.Errorf("unknown or unsupported charset: %s", charset)
	}
	return e, nil
}
