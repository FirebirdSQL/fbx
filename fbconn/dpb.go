package fbconn

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbproto/auth"
)

type tagType int

const (
	intType tagType = iota
	stringType
	boolType
	flagType
)

// For these tags, the first value wins during server-side parsing dpb if the tag
// appears multiple times. For all other tags, the last value wins.
var firstValueWinsTags = []byte{
	fbproto.Isc_dpb_user_name,
	fbproto.Isc_dpb_password,
	fbproto.Isc_dpb_password_enc,
	fbproto.Isc_dpb_connect_timeout,
	fbproto.Isc_dpb_address_path,
	fbproto.Isc_dpb_trusted_auth,
	fbproto.Isc_dpb_specific_auth_data,
	fbproto.Isc_dpb_auth_plugin_list,
	fbproto.Isc_dpb_auth_plugin_name,
}

func readDPB(buf []byte) (map[byte][]byte, error) {
	if len(buf) < 1 {
		return nil, nil
	}
	params := make(map[byte][]byte)
	if buf[0] != fbproto.Isc_dpb_version2 {
		return nil, errors.New("unexpected dpb version")
	}
	reader := dpbReader{
		buf: buf[1:],
	}
	for len(reader.buf) > 0 {
		key, value, err := reader.readValue()
		if err != nil {
			return nil, err
		}
		if _, ok := params[key]; ok && slices.Contains(firstValueWinsTags, key) {
			continue
		}
		params[key] = value
	}
	return params, nil
}

type dpbReader struct {
	buf []byte
}

func (dpb *dpbReader) readValue() (key byte, value []byte, err error) {
	if len(dpb.buf) < 1 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	k := dpb.buf[0]
	dpb.buf = dpb.buf[1:]

	if len(dpb.buf) < 4 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	length := int(binary.LittleEndian.Uint32(dpb.buf[:4]))
	dpb.buf = dpb.buf[4:]

	if length < 0 || len(dpb.buf) < length {
		return 0, nil, io.ErrUnexpectedEOF
	}
	v := dpb.buf[:length]
	dpb.buf = dpb.buf[length:]
	return k, v, nil
}

func buildDPB(config *Config, authManager *auth.AuthManager, hasBlobInlineCache bool) ([]byte, error) {
	dpb := fbproto.NewDPBWriterV2()
	configDPB, err := readDPB(config.DPB)
	if err != nil {
		return nil, err
	}

	// parameters that are always recorded
	for _, value := range []struct {
		tag          byte
		val          any
		onlyCreateDB bool
	}{
		{
			tag: fbproto.Isc_dpb_sql_dialect,
			val: int32(3),
		},
		{
			tag: fbproto.Isc_dpb_lc_ctype,
			val: config.Encoding,
		},
		{
			tag: fbproto.Isc_dpb_process_id,
			val: int32(os.Getpid()),
		},
		{
			tag: fbproto.Isc_dpb_process_name,
			val: config.ApplicationName,
		},
		{
			tag: fbproto.Isc_dpb_auth_plugin_list,
			val: authManager.BuildList(),
		},
		{
			tag: fbproto.Isc_dpb_utf8_filename,
			val: int32(1),
		},
		{
			tag:          fbproto.Isc_dpb_set_db_sql_dialect,
			val:          int32(3),
			onlyCreateDB: true,
		},
		{
			tag:          fbproto.Isc_dpb_set_db_charset,
			val:          config.SetDbCharset,
			onlyCreateDB: true,
		},
	} {
		if config.CreateDatabase || !value.onlyCreateDB {
			switch v := value.val.(type) {
			case string:
				dpb.PutString(value.tag, v)
			case int32:
				dpb.PutInt32(value.tag, v)
			default:
				panic("unsupported type of dpb tag")
			}
			delete(configDPB, value.tag)
		}
	}

	// string parameters that are recorded if they are not empty
	for _, value := range []struct {
		tag   byte
		field string
	}{
		{
			tag:   fbproto.Isc_dpb_user_name,
			field: config.User,
		},
		{
			tag:   fbproto.Isc_dpb_sql_role_name,
			field: config.Role,
		},
		{
			tag:   fbproto.Isc_dpb_os_user,
			field: config.SystemUser,
		},
		{
			tag:   fbproto.Isc_dpb_host_name,
			field: config.SystemHost,
		},
		{
			tag:   fbproto.Isc_dpb_client_version,
			field: config.ClientVersion,
		},
	} {
		if value.field != "" {
			dpb.PutString(value.tag, value.field)
			delete(configDPB, value.tag)
		}
	}

	// Config.AdditionalParams
	for _, value := range []struct {
		tag              byte
		key              string
		t                tagType
		onlyCreateDB     bool
		defaultBoolValue bool
	}{
		{
			tag: fbproto.Isc_dpb_search_path,
			key: "search_path",
			t:   stringType,
		},
		{
			tag: fbproto.Isc_dpb_session_time_zone,
			key: "timezone",
			t:   stringType,
		},
		{
			tag: fbproto.Isc_dpb_no_db_triggers,
			key: "no_db_triggers",
			t:   boolType,
		},
		{
			tag: fbproto.Isc_dpb_no_garbage_collect,
			key: "no_garbage_collect",
			t:   flagType,
		},
		{
			tag: fbproto.Isc_dpb_nolinger,
			key: "nolinger",
			t:   flagType,
		},
		{
			tag: fbproto.Isc_dpb_num_buffers,
			key: "num_buffers",
			t:   intType,
		},
		{
			tag: fbproto.Isc_dpb_connect_timeout,
			key: "server_connect_timeout",
			t:   intType,
		},
		{
			tag: fbproto.Isc_dpb_dummy_packet_interval,
			key: "dummy_packet_interval",
			t:   intType,
		},
		{
			tag: fbproto.Isc_dpb_parallel_workers,
			key: "parallel_workers",
			t:   intType,
		},
		{
			tag:              fbproto.Isc_dpb_force_write,
			key:              "force_write",
			t:                boolType,
			onlyCreateDB:     true,
			defaultBoolValue: true,
		},
		{
			tag:          fbproto.Isc_dpb_overwrite,
			key:          "overwrite",
			t:            boolType,
			onlyCreateDB: true,
		},
		{
			tag:          fbproto.Isc_dpb_set_page_buffers,
			key:          "set_page_buffers",
			t:            intType,
			onlyCreateDB: true,
		},
	} {
		if s, ok := config.AdditionalParams[value.key]; ok {
			if config.CreateDatabase || !value.onlyCreateDB {
				switch value.t {
				case intType:
					v, err := strconv.ParseInt(s, 10, 32)
					if err != nil {
						return nil, err
					}
					dpb.PutInt32(value.tag, int32(v))
				case stringType:
					dpb.PutString(value.tag, s)
				case boolType:
					if convertToBool(s, value.defaultBoolValue) {
						dpb.PutByte(value.tag, 1)
					} else {
						dpb.PutByte(value.tag, 0)
					}
				case flagType:
					if convertToBool(s, false) {
						dpb.PutTag(value.tag)
						dpb.PutBuffer(nil)
					}
				}
			}
			delete(configDPB, value.tag)
		}
	}

	if config.CreateDatabase && config.PageSize > 0 {
		dpb.PutInt32(fbproto.Isc_dpb_page_size, int32(config.PageSize))
		delete(configDPB, fbproto.Isc_dpb_page_size)
	}
	if authSpecific := authManager.AuthSpecificData(); len(authSpecific) > 0 {
		dpb.PutTag(fbproto.Isc_dpb_specific_auth_data)
		dpb.PutBuffer(authSpecific)
		delete(configDPB, fbproto.Isc_dpb_specific_auth_data)
	}
	if plugin := authManager.GetCurrentPlugin(); plugin != nil {
		dpb.PutString(fbproto.Isc_dpb_auth_plugin_name, plugin.Name())
		delete(configDPB, fbproto.Isc_dpb_auth_plugin_name)
	}
	if hasBlobInlineCache {
		dpb.PutInt32(fbproto.Isc_dpb_max_inline_blob_size, int32(config.MaxInlineBlobSize))
		delete(configDPB, fbproto.Isc_dpb_max_inline_blob_size)
		dpb.PutInt32(fbproto.Isc_dpb_max_blob_cache_size, int32(config.MaxBlobCacheSize))
		delete(configDPB, fbproto.Isc_dpb_max_blob_cache_size)
	}

	for tag, value := range configDPB {
		dpb.PutTag(tag)
		dpb.PutBuffer(value)
	}
	return dpb.Bytes(), nil
}
