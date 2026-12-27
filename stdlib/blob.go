package stdlib

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbtype"
)

// Blob is a BLOB reader returned from database/sql scans when using stdlib.
// Its contents are materialized before the database connection is released.
type Blob struct {
	rc      io.ReadCloser
	SubType int32
	Charset string

	encoding *fbproto.Encoding
}

type blobMemoryReader struct {
	*bytes.Reader
	data []byte
}

func (*blobMemoryReader) Close() error {
	return nil
}

func buildBlobValue(data []byte, fd *fbconn.FieldDescription) (Blob, error) {
	if data == nil {
		data = []byte{}
	}
	blob := Blob{
		rc: &blobMemoryReader{
			Reader: bytes.NewReader(data),
			data:   data,
		},
		SubType: fd.Subtype,
	}
	if fd.Subtype == fbproto.BLOB_SUB_TYPE_TEXT {
		encoding, charset, err := blobTextEncoding(fd)
		if err != nil {
			return Blob{}, err
		}
		blob.encoding = encoding
		blob.Charset = charset
	}
	return blob, nil
}

func blobTextEncoding(fd *fbconn.FieldDescription) (*fbproto.Encoding, string, error) {
	charsetID := fbtype.CharacterSetForType(fd.Type, fd.Subtype, fd.Scale)
	charset, err := fbproto.CharacterSetIdIntoName(charsetID)
	if err != nil {
		return nil, "", fmt.Errorf("blob text charset: %w", err)
	}
	encoding, err := fbproto.NewEncoding(charset)
	if err != nil {
		return nil, "", err
	}
	return encoding, charset, nil
}

// Read implements io.Reader.
func (b Blob) Read(p []byte) (int, error) {
	if b.rc == nil {
		return 0, io.EOF
	}
	return b.rc.Read(p)
}

// Close implements io.Closer.
func (b Blob) Close() error {
	if b.rc == nil {
		return nil
	}
	return b.rc.Close()
}

// Bytes reads the entire blob into memory and closes the underlying reader.
func (b Blob) Bytes() ([]byte, error) {
	if b.rc == nil {
		return nil, nil
	}
	if mr, ok := b.rc.(*blobMemoryReader); ok && mr.Size() == int64(mr.Len()) {
		closeErr := b.rc.Close()
		_, _ = mr.Seek(0, io.SeekEnd)
		return mr.data, closeErr
	}
	data, err := io.ReadAll(b.rc)
	closeErr := b.rc.Close()
	if err == nil {
		err = closeErr
	}
	return data, err
}

// Text reads the entire blob, decodes it using the configured charset (if any),
// and closes the underlying reader.
func (b Blob) Text() (string, error) {
	data, err := b.Bytes()
	if err != nil {
		return "", err
	}
	if b.encoding == nil {
		return string(data), nil
	}
	decoded, err := b.encoding.Decoder.Bytes(data)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

// Seek forwards seek requests when the underlying reader supports io.Seeker.
func (b Blob) Seek(offset int64, whence int) (int64, error) {
	if b.rc == nil {
		return 0, errors.New("blob is nil")
	}
	seeker, ok := b.rc.(io.Seeker)
	if !ok {
		return 0, errors.New("blob reader does not support seek")
	}
	return seeker.Seek(offset, whence)
}

// Scan implements database/sql.Scanner for BLOB values.
func (b *Blob) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*b = Blob{}
		return nil
	case Blob:
		*b = v
		return nil
	case *Blob:
		if v == nil {
			*b = Blob{}
		} else {
			*b = *v
		}
		return nil
	case io.ReadCloser:
		*b = Blob{rc: v}
		return nil
	case []byte:
		copied := bytes.Clone(v)
		*b = Blob{rc: &blobMemoryReader{
			Reader: bytes.NewReader(copied),
			data:   copied,
		}}
		return nil
	case string:
		*b = Blob{rc: io.NopCloser(strings.NewReader(v))}
		return nil
	default:
		return fmt.Errorf("cannot scan %T into Blob", src)
	}
}
