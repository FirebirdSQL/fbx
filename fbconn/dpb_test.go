package fbconn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/stretchr/testify/require"
)

func TestConnectConfigDPBParameters(t *testing.T) {
	params := []string{
		"num_buffers=300",
		"server_connect_timeout=30",
		"dummy_packet_interval=15",
		"parallel_workers=3",
		"no_db_triggers=true",
		"nolinger=true",
		"no_garbage_collect=true",
		"force_write=false",
		"overwrite=true",
		"set_page_buffers=100",
	}

	for _, tt := range []struct {
		name       string
		connString string
		opcode     int
	}{
		{
			name:       "attach",
			connString: "firebird://sysdba:masterkey@localhost:3050/employee?page_size=8192&" + strings.Join(params, "&"),
			opcode:     fbproto.Op_attach,
		},
		{
			name:       "create",
			connString: "firebird://sysdba:masterkey@localhost:3050/employee?create_database=true&page_size=8192&" + strings.Join(params, "&"),
			opcode:     fbproto.Op_create,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ParseConfig(tt.connString)
			require.NoError(t, err)
			for _, param := range params {
				key, value, _ := strings.Cut(param, "=")
				require.Equal(t, value, config.AdditionalParams[key], "key=%s", key)
			}

			dpb := captureDPB(t, config, tt.opcode)
			requireDPBInt32(t, dpb, fbproto.Isc_dpb_num_buffers, 300)
			requireDPBInt32(t, dpb, fbproto.Isc_dpb_connect_timeout, 30)
			requireDPBInt32(t, dpb, fbproto.Isc_dpb_dummy_packet_interval, 15)
			requireDPBInt32(t, dpb, fbproto.Isc_dpb_parallel_workers, 3)
			require.Equal(t, []byte{1}, dpb[fbproto.Isc_dpb_no_db_triggers])
			require.Equal(t, []byte{}, dpb[fbproto.Isc_dpb_nolinger])
			require.Equal(t, []byte{}, dpb[fbproto.Isc_dpb_no_garbage_collect])

			if tt.opcode == fbproto.Op_create {
				requireDPBInt32(t, dpb, fbproto.Isc_dpb_page_size, 8192)
				require.Equal(t, []byte{0}, dpb[fbproto.Isc_dpb_force_write])
				require.Equal(t, []byte{1}, dpb[fbproto.Isc_dpb_overwrite])
				requireDPBInt32(t, dpb, fbproto.Isc_dpb_set_page_buffers, 100)
			} else {
				require.NotContains(t, dpb, byte(fbproto.Isc_dpb_page_size))
				require.NotContains(t, dpb, byte(fbproto.Isc_dpb_force_write))
				require.NotContains(t, dpb, byte(fbproto.Isc_dpb_overwrite))
				require.NotContains(t, dpb, byte(fbproto.Isc_dpb_set_page_buffers))
			}
		})
	}
}

func TestConnectConfigOmitsUnsetDPBParameters(t *testing.T) {
	config, err := ParseConfig("firebird://sysdba:masterkey@localhost:3050/employee?create_database=true")
	require.NoError(t, err)

	dpb := captureDPB(t, config, fbproto.Op_create)
	for _, tag := range []byte{
		fbproto.Isc_dpb_num_buffers,
		fbproto.Isc_dpb_connect_timeout,
		fbproto.Isc_dpb_dummy_packet_interval,
		fbproto.Isc_dpb_parallel_workers,
		fbproto.Isc_dpb_no_db_triggers,
		fbproto.Isc_dpb_nolinger,
		fbproto.Isc_dpb_no_garbage_collect,
		fbproto.Isc_dpb_force_write,
		fbproto.Isc_dpb_overwrite,
		fbproto.Isc_dpb_set_page_buffers,
	} {
		require.NotContains(t, dpb, tag)
	}
}

func TestConnectConfigOverridesRawDPBParameters(t *testing.T) {
	config, err := ParseConfig("firebird://sysdba:masterkey@localhost:3050/employee?server_connect_timeout=0&" +
		"no_db_triggers=false&nolinger=false&no_garbage_collect=false&timezone=")
	require.NoError(t, err)

	raw := fbproto.NewDPBWriterV2()
	raw.PutString(fbproto.Isc_dpb_user_name, "other")
	raw.PutString(fbproto.Isc_dpb_session_time_zone, "UTC")
	raw.PutInt32(fbproto.Isc_dpb_connect_timeout, 60)
	raw.PutByte(fbproto.Isc_dpb_no_db_triggers, 1)
	raw.PutTag(fbproto.Isc_dpb_nolinger)
	raw.PutBuffer(nil)
	raw.PutTag(fbproto.Isc_dpb_no_garbage_collect)
	raw.PutBuffer(nil)
	raw.PutString(fbproto.Isc_dpb_lc_messages, "en_US")
	config.DPB = raw.Bytes()
	original := bytes.Clone(config.DPB)

	dpb := captureDPB(t, config, fbproto.Op_attach)
	require.Equal(t, "sysdba", string(dpb[fbproto.Isc_dpb_user_name]))
	require.Equal(t, []byte{}, dpb[fbproto.Isc_dpb_session_time_zone])
	requireDPBInt32(t, dpb, fbproto.Isc_dpb_connect_timeout, 0)
	require.Equal(t, []byte{0}, dpb[fbproto.Isc_dpb_no_db_triggers])
	require.NotContains(t, dpb, byte(fbproto.Isc_dpb_nolinger))
	require.NotContains(t, dpb, byte(fbproto.Isc_dpb_no_garbage_collect))
	require.Equal(t, "en_US", string(dpb[fbproto.Isc_dpb_lc_messages]))
	require.Equal(t, original, config.DPB)
}

func TestReadDPBDuplicateTags(t *testing.T) {
	raw := fbproto.NewDPBWriterV2()
	raw.PutInt32(fbproto.Isc_dpb_connect_timeout, 10)
	raw.PutInt32(fbproto.Isc_dpb_connect_timeout, 20)
	raw.PutInt32(fbproto.Isc_dpb_num_buffers, 50)
	raw.PutInt32(fbproto.Isc_dpb_num_buffers, 100)

	dpb, err := readDPB(raw.Bytes())
	require.NoError(t, err)
	requireDPBInt32(t, dpb, fbproto.Isc_dpb_connect_timeout, 10) // first wins
	requireDPBInt32(t, dpb, fbproto.Isc_dpb_num_buffers, 100)    // last wins
}

func TestReadDPBInvalidBuffer(t *testing.T) {
	_, err := readDPB([]byte{fbproto.Isc_dpb_version1})
	require.Error(t, err)

	for _, buf := range [][]byte{
		{fbproto.Isc_dpb_version2, fbproto.Isc_dpb_nolinger},
		{fbproto.Isc_dpb_version2, fbproto.Isc_dpb_num_buffers, 4, 0, 0, 0, 1},
		{fbproto.Isc_dpb_version2, fbproto.Isc_dpb_num_buffers, 255, 255, 255, 255},
	} {
		_, err := readDPB(buf)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, "buf=%x", buf)
	}
}

func TestValidateConfigDPBParameters(t *testing.T) {
	for _, tt := range []struct {
		key     string
		valid   []string
		invalid []string
	}{
		{"num_buffers", []string{"25", "2147483647"}, []string{"24", "2147483648"}},
		{"set_page_buffers", []string{"0", "50", "2147483646"}, []string{"-1", "49", "2147483647"}},
		{"server_connect_timeout", []string{"0", "2147483647"}, []string{"-1", "2147483648"}},
		{"dummy_packet_interval", []string{"0", "2147483647"}, []string{"-1", "2147483648"}},
		{"parallel_workers", []string{"0", "64"}, []string{"-1", "65"}},
	} {
		t.Run(tt.key, func(t *testing.T) {
			config, err := ParseConfig("firebird://sysdba:masterkey@localhost:3050/employee?create_database=true")
			require.NoError(t, err)
			for _, value := range tt.valid {
				config.AdditionalParams[tt.key] = value
				require.NoError(t, validateConfig(config), "value=%q", value)
			}
			for _, value := range append(tt.invalid, "invalid") {
				config.AdditionalParams[tt.key] = value
				require.ErrorContains(t, validateConfig(config), tt.key, "value=%q", value)
			}
		})
	}
}

func TestValidateConfigDatabaseCreationSettings(t *testing.T) {
	config, err := ParseConfig("firebird://sysdba:masterkey@localhost:3050/employee")
	require.NoError(t, err)
	config.PageSize = 123
	config.SetDbCharset = "INVALID_CHARSET"
	require.NoError(t, validateConfig(config))

	config.CreateDatabase = true
	require.ErrorIs(t, validateConfig(config), errInvalidPageSize)
	config.PageSize = 0
	require.ErrorContains(t, validateConfig(config), "set_db_charset")
}

func TestDPBValidationByConnectionTarget(t *testing.T) {
	t.Setenv("FBTARGETSESSIONATTRS", "")
	config, err := ParseConfig("firebird://sysdba:masterkey@localhost:3050/employee?num_buffers=1&set_page_buffers=49")
	require.NoError(t, err)
	lookupErr := errors.New("lookup reached")
	config.LookupFunc = func(context.Context, string) ([]string, error) {
		return nil, lookupErr
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	_, err = ConnectServiceConfig(ctx, testServiceConfig(config))
	require.ErrorIs(t, err, lookupErr)

	_, err = ConnectConfig(ctx, config)
	require.ErrorContains(t, err, "num_buffers")

	delete(config.AdditionalParams, "num_buffers")
	_, err = ConnectConfig(ctx, config)
	require.ErrorIs(t, err, lookupErr)

	_, err = CreateDatabaseConfig(ctx, config)
	require.ErrorContains(t, err, "set_page_buffers")
}

func captureDPB(t *testing.T, config *Config, opcode int) map[byte][]byte {
	t.Helper()

	result := runAuthNegotiationProbeWithConfig(t, config, fbproto.Op_accept_data, probeSrpServerData())
	require.Equal(t, opcode, result.opcode)
	return readProbeDPB(t, result.dpb)
}

func requireDPBInt32(t *testing.T, dpb map[byte][]byte, tag byte, want int32) {
	t.Helper()

	require.Len(t, dpb[tag], 4, "DPB tag %d", tag)
	require.Equal(t, want, int32(binary.LittleEndian.Uint32(dpb[tag])), "DPB tag %d", tag)
}
