package fbx

import (
	"testing"

	"github.com/firebirdsql/fbx/fbconn"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbtype"
	"github.com/stretchr/testify/require"
)

func TestRowsValuesDecodesArray(t *testing.T) {
	t.Parallel()

	field := fbconn.FieldDescription{
		Name: "ITEMS",
		Type: fbproto.SQL_TYPE_ARRAY,
		ArrayData: &fbconn.Array{
			TypeId:     fbproto.SQL_TYPE_LONG,
			Length:     4,
			Dimensions: []map[string]int{{"Lower": 1, "Upper": 2}},
		},
	}
	rows := &baseRows{
		typeMap:    fbtype.NewMap(),
		fieldDescs: []fbconn.FieldDescription{field, field},
		// The first column holds INTEGER[1:2] values 7 and 42.
		// The second column is SQL NULL.
		values: [][]byte{{0, 0, 0, 7, 0, 0, 0, 42}, nil},
	}

	var scanned, null []int32
	require.NoError(t, rows.Scan(&scanned, &null))
	require.Equal(t, []int32{7, 42}, scanned)
	require.Nil(t, null)

	values, err := rows.Values()
	require.NoError(t, err)
	require.Equal(t, []any{[]any{int32(7), int32(42)}, nil}, values)
}
