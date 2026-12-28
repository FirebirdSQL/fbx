package fbconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firebirdsql/fbx/fbconn/ctxwatch"
	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/fbproto/auth"
)

type AfterConnectFunc func(ctx context.Context, fbconn *FbConn) error
type ValidateConnectFunc func(ctx context.Context, fbconn *FbConn) error
type GetSSLPasswordFunc func(ctx context.Context) string

const DefaultBlobBufferSize = 16384
const DefaultFetchBatchSize = 400

// Config contains settings used to establish a connection to a Firebird/RedDatabase server. It must be created by [ParseConfig] (or [ParseConfigWithOptions]). A
// manually initialized Config will cause ConnectConfig to panic.
type Config struct {
	Host            string
	Port            uint16
	Database        string
	CreateDatabase  bool
	User            string
	Role            string
	SystemUser      string
	SystemHost      string
	ApplicationName string
	Password        string
	ConnectTimeout  time.Duration
	DialFunc        DialFunc   // e.g. net.Dialer.DialContext
	LookupFunc      LookupFunc // e.g. net.Resolver.LookupHost
	BuildFrontend   BuildFrontendFunc
	AuthPluginList  []string
	WireCrypt       bool
	// WireCompression requests zlib wire compression.
	// The connection remains uncompressed if the server declines the request.
	WireCompression bool
	Encoding        string
	// Stores the character set that should be passed when creating the database.
	// Default value is UTF8.
	SetDbCharset string
	// DPB is an optional version 2 database parameter block. When attaching
	// to or creating a database, the driver uses values from [Config] fields
	// and [Config.AdditionalParams] in preference to matching tags in DPB.
	// This includes driver defaults and explicitly supplied zero or false
	// values. Setting nolinger or no_garbage_collect to false removes the tag.
	// If the configuration supplies no value for a tag, the driver sends
	// the value from DPB. The original buffer is left unchanged.
	DPB                        []byte
	ClientVersion              string
	DefaultTransactionReadOnly bool
	// DefaultTransactionIsolation is [Serializable], [RepeatableRead], or
	// [ReadCommitted]. Connection strings also accept "repeatable read" and
	// "read committed", normalized to the corresponding constants.
	// Empty preserves the server default. It applies to
	// implicit transactions (including autocommit) and transaction APIs called
	// without an explicit isolation level. Raw TPBs and SQL transaction commands
	// are passed through unchanged.
	DefaultTransactionIsolation TxIsoLevel
	Autocommit                  bool
	BlobBufferSize              int
	UseStreamBlobs              bool
	MaxInlineBlobSize           int
	MaxBlobCacheSize            int
	FetchBatchSize              int

	// PageSize specifies the requested database page size in bytes.
	// Zero leaves the page size unspecified.
	PageSize int

	// ConstructorOptions allows to pass callbacks for setting parameters to authentication plugins.
	ConstructorOptions map[string][]auth.ConstructorOption

	// BuildContextWatcherHandler is called to create a ContextWatcherHandler for a connection. The handler is called
	// when a context passed to a FbConn method is canceled.
	BuildContextWatcherHandler func(*FbConn) ctxwatch.Handler

	// AdditionalParams contains database parameters for which a zero value
	// and the complete absence of a value are distinct such as search_path,
	// timezone and num_buffers, and settings for higher-level packages such
	// as pool_max_conns and default_query_exec_mode.
	AdditionalParams map[string]string

	Fallbacks []*FallbackConfig

	// ValidateConnect is called during a connection attempt after a successful authentication and server version discovery,
	// before the connection is returned.
	// If this returns an error the connection is closed and the next fallback config is tried.
	ValidateConnect ValidateConnectFunc

	// AfterConnect is called after ValidateConnect. It can be used to set up the connection (e.g. Set session variables
	// or prepare statements). If this returns an error the connection attempt fails.
	AfterConnect AfterConnectFunc

	// OnFbError is called when the server returns a Firebird error. Returning true keeps the connection open, and
	// returning false closes it. [ParseConfig] sets a handler that closes the connection when [IsConnectionFatal]
	// reports true. Replacing the handler overrides this policy; setting OnFbError to nil keeps the connection open
	// for all server errors. The callback must not query the supplied [FbConn].
	OnFbError FbErrorHandler

	// OnFbWarning is a callback function called when a Firebird warning obtained by client with success response
	OnFbWarning FbWarningHandler

	createdByParseConfig bool // Used to enforce created by ParseConfig rule.
}

// defaultPort is the port used when neither the connection string nor the environment supplies a port.
// It is also the per-element fallback for empty entries in a multi-host port list.
const defaultPort = "3050"

// ParseConfigOptions contains options that control how a config is built.
type ParseConfigOptions struct {
	// GetSSLPassword returns the password to decrypt a client private key / certificate,
	// when encrypted transport is used (if supported).
	GetSSLPassword GetSSLPasswordFunc

	// ConnStringAllowedKeys restricts which parameter keys may appear in connString when the slice is non-nil.
	//
	// This is useful when accepting a connection string from an untrusted source and only a known subset of parameters
	// should be allowed.
	//
	// A nil slice means no restriction. An empty non-nil slice rejects every key in connString. Only keys explicitly
	// present in connString are checked; environment variables and built-in defaults are not checked.
	//
	// Keys are compared after applying the same aliases that ParseConfig applies to connString keys, so aliases and
	// canonical names are both accepted. For example, "dbname" and "database" both allow the database parameter.
	ConnStringAllowedKeys []string
}

var connStringKeyAliases = map[string]string{
	"dbname":                       "database",
	"createdb":                     "create_database",
	"create_db":                    "create_database",
	"blob_buffer_size":             "blob_buffer_size",
	"use_stream_blobs":             "use_stream_blobs",
	"useStreamBlobs":               "use_stream_blobs",
	"max_inline_blob_size":         "max_inline_blob_size",
	"max_blob_cache_size":          "max_blob_cache_size",
	"isc_dpb_max_inline_blob_size": "max_inline_blob_size",
	"isc_dpb_max_blob_cache_size":  "max_blob_cache_size",
	"wire_compress":                "wire_compression",
	"wireCompression":              "wire_compression",
}

func canonicalConnStringKey(k string) string {
	if c, ok := connStringKeyAliases[k]; ok {
		return c
	}
	return k
}

// Copy returns a copy of the config that is safe to use and modify.
func (c *Config) Copy() *Config {
	newConf := new(Config)
	*newConf = *c
	if newConf.DPB != nil {
		newConf.DPB = append([]byte(nil), c.DPB...)
	}
	if newConf.AdditionalParams != nil {
		newConf.AdditionalParams = make(map[string]string, len(c.AdditionalParams))
		for k, v := range c.AdditionalParams {
			newConf.AdditionalParams[k] = v
		}
	}
	if newConf.ConstructorOptions != nil {
		newConf.ConstructorOptions = make(map[string][]auth.ConstructorOption, len(c.ConstructorOptions))
		for k, v := range c.ConstructorOptions {
			newSlice := make([]auth.ConstructorOption, len(v))
			copy(newSlice, v)
			newConf.ConstructorOptions[k] = newSlice
		}
	}
	if len(newConf.AuthPluginList) > 0 {
		newList := make([]string, len(c.AuthPluginList))
		copy(newList, c.AuthPluginList)
		newConf.AuthPluginList = newList
	}
	if len(newConf.Fallbacks) > 0 {
		fbs := make([]*FallbackConfig, len(c.Fallbacks))
		for i, fb := range c.Fallbacks {
			if fb == nil {
				continue
			}
			cp := *fb
			fbs[i] = &cp
		}
		newConf.Fallbacks = fbs
	}
	return newConf
}

// SetPluginConstructorOptions allows to specify a list
// of [auth.ConstructorOptions] for the specified authentication plugin.
// If the option is nil, the method will return an error.
func (conf *Config) SetPluginConstructorOptions(plugin string, opts ...auth.ConstructorOption) error {
	if conf.ConstructorOptions == nil {
		conf.ConstructorOptions = make(map[string][]auth.ConstructorOption)
	}
	newOpts := make([]auth.ConstructorOption, 0, len(opts))
	for _, opt := range opts {
		if opt == nil {
			return fmt.Errorf("plugin option must not be nil")
		}
		newOpts = append(newOpts, opt)
	}
	conf.ConstructorOptions[strings.ToLower(strings.TrimSpace(plugin))] = newOpts
	return nil
}

// FallbackConfig contains additional host/port pairs to try when the primary address fails
type FallbackConfig struct {
	Host string // host (e.g. localhost) or absolute path (see NetworkAddress)
	Port uint16
}

// connectOneConfig is the configuration for a single attempt to connect to a single host.
type connectOneConfig struct {
	network          string
	address          string
	originalHostname string // original hostname before resolving
}

// isAbsolutePath checks if the provided value is an absolute path either
// beginning with a forward slash (as on Linux-based systems) or with a capital
// letter A-Z followed by a colon and a backslash, e.g., "C:\", (as on Windows).
func isAbsolutePath(path string) bool {
	isWindowsPath := func(p string) bool {
		if len(p) < 3 {
			return false
		}
		drive := p[0]
		colon := p[1]
		backslash := p[2]
		if drive >= 'A' && drive <= 'Z' && colon == ':' && backslash == '\\' {
			return true
		}
		return false
	}
	return strings.HasPrefix(path, "/") || isWindowsPath(path)
}

// NetworkAddress converts host and port into network and address suitable for use with net.Dial.
// An absolute host path identifies a Unix domain socket.
func NetworkAddress(host string, port uint16) (network, address string) {
	if isAbsolutePath(host) {
		return "unix", host
	}
	return "tcp", net.JoinHostPort(host, strconv.Itoa(int(port)))
}

// availableParams is a list of available config parameters. If the value is true, the parameter is added to Config.AdditionalParams;
// if false, it is added directly to Config.
var availableParams = map[string]bool{
	"host":                          false,
	"port":                          false,
	"database":                      false,
	"create_database":               false,
	"user":                          false,
	"password":                      false,
	"connect_timeout":               false,
	"auth_plugin_list":              false,
	"system_user":                   false,
	"wire_crypt":                    false,
	"wire_compression":              false,
	"system_host":                   false,
	"client_version":                false,
	"encoding":                      false,
	"default_transaction_read_only": false,
	"autocommit":                    false,
	"blob_buffer_size":              false,
	"use_stream_blobs":              false,
	"max_inline_blob_size":          false,
	"max_blob_cache_size":           false,
	"fetch_batch_size":              false,
	"target_session_attrs":          false,
	"role":                          false,
	"application_name":              false,
	"page_size":                     false,
	"set_db_charset":                false,
	"default_transaction_isolation": false,
	// Parameters for which the explicitly specified empty value differs from the unspecified value
	"search_path":            true,
	"timezone":               true,
	"num_buffers":            true,
	"force_write":            true,
	"overwrite":              true,
	"dummy_packet_interval":  true,
	"set_page_buffers":       true,
	"no_db_triggers":         true,
	"nolinger":               true,
	"parallel_workers":       true,
	"no_garbage_collect":     true,
	"server_connect_timeout": true,
	// fbx.Config Parameters
	"default_query_exec_mode":   true,
	"statement_cache_capacity":  true,
	"batch_insert_pending_size": true,
	// fbxpool.Config Parameters
	"pool_min_idle_conns":           true,
	"pool_max_conn_lifetime":        true,
	"pool_max_conn_idle_time":       true,
	"pool_health_check_period":      true,
	"pool_max_conn_lifetime_jitter": true,
	"pool_ping_timeout":             true,
	"pool_max_conns":                true,
	"pool_min_conns":                true,
}

// ParseConfig builds a [*Config] from connString.
//
// connString may be:
//
//   - URL format (firebird:// or firebirdsql://)
//   - keyword/value format (key=value pairs separated by spaces)
//
// connString may also be empty to only read from the environment and defaults.
// Connection string values override environment variables, which override built-in defaults.
//
// # Connection Settings
//
// ParseConfig recognizes the following connection parameters:
//
//   - host: database server IPv4 or IPv6 address or hostname (default localhost).
//     Multiple hosts may be separated by commas. Enclose IPv6 addresses in square
//     brackets in the URL authority. Use an unbracketed IPv6 address in the host
//     query parameter.
//     An absolute path selects a Unix domain socket. The driver ignores port
//     for socket connections.
//
//   - port: integer from 1 to 65535 (default 3050). A single port value in keyword/value
//     format or in the URL query applies to all hosts. A comma-separated port list must
//     have one entry per host. In a multi-host URL, a port written next to a host applies
//     only to that host. When the URL authority lists multiple hosts, omitted ports
//     use 3050 even when FBPORT is set. A single-host URL with no port uses FBPORT
//     when set. A port query parameter overrides the ports specified next to the hosts.
//
//   - database (alias dbname): database file path on the server or database alias.
//
//   - create_database (aliases createdb, create_db): boolean (default false).
//     If true, create the database instead of attaching to an existing database.
//
//   - page_size: requested database page size in bytes: 4096, 8192, 16384, or 32768.
//     Only used when creating a database. When both page_size and the page size
//     tag in [Config.DPB] are omitted, the server uses its default page size.
//
//   - set_page_buffers: database page cache size in pages, either 0 or an
//     integer from 50 to 2147483646. Only used when creating a database.
//     Zero uses the server's default cache size.
//
//   - force_write: boolean. Only used when creating a database. Set to true
//     for synchronous writes or false for asynchronous writes.
//
//   - overwrite: boolean. Only used when creating a database. If true, allow
//     the new database to replace an existing one, destroying its contents.
//
//   - num_buffers: requested page cache size for this connection, in pages,
//     from 25 to 2147483647.
//
//   - user: database username.
//
//   - password: database user password.
//
//   - connect_timeout: non-negative integer number of seconds, from 0 to 9223372036 (default 0).
//     Zero adds no connection timeout; the caller's context still applies.
//
//   - server_connect_timeout: connection timeout sent to the server in seconds,
//     from 0 to 2147483647. The driver's connect_timeout applies independently.
//
//   - dummy_packet_interval: requested interval between dummy packets on an
//     idle connection in seconds, from 0 to 2147483647.
//
//   - auth_plugin_list: ordered list of authentication plugins, separated by commas,
//     semicolons, or whitespace (default Srp256,Srp,Srp224,Srp384,Srp512,Legacy_Auth).
//     Additional authentication plugins can be added.
//
//   - system_user: client OS username (default the current OS account name).
//     On Windows, the default username has its DOMAIN\ or machine-name prefix removed.
//
//   - wire_crypt: boolean allowing wire encryption negotiation (default true).
//     Encryption depends on the negotiated authentication and cryptographic plugins.
//
//   - wire_compression (aliases wire_compress, wireCompression): boolean requesting
//     network traffic compression (default false). Compression is enabled if negotiated with the server.
//
//   - system_host: client machine name reported to the server (default the name returned by [os.Hostname]).
//
//   - client_version: client version reported to the server (default the build version
//     of the application's main Go module).
//
//   - encoding: case-sensitive connection character set: NONE, ASCII, UNICODE_FSS, UTF8 (default UTF8).
//     The parser also accepts OCTETS and CS_dynamic. Firebird rejects these values
//     as connection character sets.
//
//   - set_db_charset: case-sensitive default character set for a database being
//     created (default UTF8). Supported values are NONE, OCTETS, ASCII, UNICODE_FSS,
//     and UTF8. This setting is independent of the connection character set.
//
//   - default_transaction_read_only: boolean (default false). If true, automatically
//     created internal transactions use READ ONLY mode. Explicit Begin/BeginTx transactions are unaffected.
//
//   - default_transaction_isolation: default isolation level for implicit
//     transactions, including autocommit, and for explicit transactions started
//     without an isolation level. Supported values are read_committed,
//     repeatable_read, and serializable. The aliases "read committed" and
//     "repeatable read" are also accepted. An empty value (the default) uses the
//     server's default isolation level. An explicitly specified isolation level
//     takes precedence. Raw TPBs and SQL transaction commands are passed through
//     unchanged.
//
//   - autocommit: boolean (default true). Automatically commit successful internal
//     transactions. For queries that return a [ResultReader], the transaction is
//     committed when [ResultReader.Close] succeeds. Call it even after [ResultReader.NextRow] returns false.
//     If false, use [FbConn.Commit] or [FbConn.Rollback]. Explicit transactions are unaffected.
//     The database/sql adapter requires autocommit=true; use [database/sql.Tx] for explicit transactions there.
//
//   - blob_buffer_size: BLOB chunk buffer size in bytes, from 1 to 65535 (default 16384).
//
//   - use_stream_blobs (alias useStreamBlobs): boolean selecting stream BLOBs when true
//     and segmented BLOBs when false (default true).
//
//   - max_inline_blob_size (alias isc_dpb_max_inline_blob_size): maximum inline BLOB
//     size in bytes, from 0 to 2147483647 (default 65536). Zero disables inline BLOBs.
//     Requires server support for inline BLOBs; server limits may further restrict the size.
//
//   - max_blob_cache_size (alias isc_dpb_max_blob_cache_size): maximum total size of
//     cached inline BLOB contents per connection in bytes, from 0 to 2147483647 (default 10485760).
//     Zero disables the cache. New BLOBs are not cached when there is insufficient space.
//
//   - fetch_batch_size: number of rows requested in a single fetch, from 1 to 2147483647 (default 400).
//
//   - target_session_attrs: connection attribute check: primary, replica, prefer-replica,
//     read-only, read-write, or any (default any). The primary and replica values require
//     the corresponding replication role. Prefer-replica falls back to a primary if no replica is available.
//     These replication checks require replication to be configured on the server.
//     read-only and read-write check the current transaction's access mode; they do not change it.
//     any disables the attribute check.
//
//   - parallel_workers: requested number of workers for parallel operations,
//     from 0 to 64. The server may limit this to its MaxParallelWorkers setting.
//
//   - no_db_triggers: boolean. If true, disable database triggers for this
//     connection. Attaching with this option requires permission to ignore
//     database triggers.
//
//   - nolinger: boolean. If true, skip the database's LINGER delay when
//     the last connection closes.
//
//   - no_garbage_collect: boolean. If true, disable garbage collection by
//     this connection.
//
//   - role: SQL role requested for the connection.
//
//   - application_name: client application name reported to the server (default the
//     executable path from [os.Executable], truncated to 255 bytes, or "fbx" if the path is unavailable).
//
//   - search_path: comma-separated list of schemas used to resolve unqualified object names.
//     Supported by server version 6 or later. Earlier server versions silently
//     ignore this parameter during connection setup without causing an error.
//
//   - timezone: session time zone, specified as an offset such as +03:00 or a time zone
//     name recognized by the server, such as America/New_York. The default is determined by the server.
//     Supported by server version 4 or later.
//
// An explicit empty value for search_path or timezone is sent as an empty
// string in the DPB. If either parameter is omitted, ParseConfig leaves it
// unset and the driver skips adding its DPB tag.
//
// Boolean parameters accept the forms supported by [strconv.ParseBool]. Invalid boolean
// values fall back to the corresponding parameter's default.
//
// In keyword/value connection strings, enclose values containing spaces in
// single quotes.
//
//	default_transaction_isolation='read committed'
//
// In URL connection strings, encode spaces as %20.
//
//	firebird://sysdba:masterkey@localhost:3050/employee.fdb?default_transaction_isolation=read%20committed
//
// Recognized parameters intended for the higher-level [github.com/firebirdsql/fbx.ParseConfig]
// and [github.com/firebirdsql/fbx/fbxpool.ParseConfig] are preserved in [Config.AdditionalParams]
// for those parsers to consume. Unknown parameters return an error.
//
// Multiple hosts/ports may be specified using comma-separated values; they will be tried in order.
// This is exposed via [Config.Fallbacks] and can be used for HA / failover.
//
// # Examples
//
//	# Keyword/Value
//	user=sysdba password=masterkey host=localhost port=3050 database=employee.fdb
//	user=sysdba password=masterkey host=/run/firebird/firebird.sock database=employee
//	user=sysdba password=masterkey host=localhost port=3050 database=new.fdb create_database=true set_db_charset=UTF8 page_size=8192
//
//	# URL
//	firebird://sysdba:masterkey@localhost:3050/employee.fdb
//	firebird://sysdba:masterkey@/employee?host=/run/firebird/firebird.sock
//	firebird://sysdba:masterkey@localhost:3050/new.fdb?create_database=true&set_db_charset=UTF8&page_size=8192
//
// # Environment Variables
//
// ParseConfig recognizes the following environment variables (and their equivalents in the connection string):
//
//	FBHOST, FBPORT, FBDATABASE, FBUSER, FBPASSWORD
//	FBAPPNAME, FBTZ, FBCONNECT_TIMEOUT, FBFETCH_BATCH_SIZE, FBWIRECOMPRESSION
//	FBTARGETSESSIONATTRS, FBSEARCHPATH
func ParseConfig(connString string) (*Config, error) {
	var parseConfigOptions ParseConfigOptions
	return ParseConfigWithOptions(connString, parseConfigOptions)
}

// ParseConfigWithOptions builds a *Config from connString and options
func ParseConfigWithOptions(connString string, options ParseConfigOptions) (*Config, error) {
	defaultSettings := defaultSettings()
	envSettings := parseEnvSettings()

	connStringSettings := make(map[string]string)
	var isEmptyPortList bool
	if connString != "" {
		var err error
		// connString may be a database URL or in keyword/value format
		if strings.HasPrefix(connString, "firebird://") || strings.HasPrefix(connString, "firebirdsql://") {
			connStringSettings, isEmptyPortList, err = parseURLSettings(connString)
			if err != nil {
				return nil, &ParseConfigError{ConnString: connString, msg: "failed to parse as URL", err: err}
			}
		} else {
			connStringSettings, err = parseKeywordValueSettings(connString)
			if err != nil {
				return nil, &ParseConfigError{ConnString: connString, msg: "failed to parse as keyword/value", err: err}
			}
		}
	}

	settings := mergeSettings(defaultSettings, envSettings, connStringSettings)

	// Fall back to the OS account name when system_user is empty after parsing
	// the connection string.
	if _, ok := settings["system_user"]; !ok {
		username, err := osUser()
		// Ignore lookup errors and leave system_user without a default. Applications
		// can supply system_user explicitly in the connection string.
		if err == nil {
			settings["system_user"] = username
		}
	}

	encoding, err := fbproto.NewEncoding(settings["encoding"])
	if err != nil {
		return nil, err
	}

	if options.ConnStringAllowedKeys != nil {
		allowed := make(map[string]struct{}, len(options.ConnStringAllowedKeys))
		for _, k := range options.ConnStringAllowedKeys {
			allowed[canonicalConnStringKey(k)] = struct{}{}
		}
		for k := range connStringSettings {
			if k == "port" && isEmptyPortList {
				continue
			}
			if _, ok := allowed[k]; !ok {
				return nil, &ParseConfigError{ConnString: connString, msg: fmt.Sprintf("connection string key %q is not in ConnStringAllowedKeys", k)}
			}
		}
	}

	rawPluginList := settings["auth_plugin_list"]
	pluginList := parseAuthPluginList(rawPluginList)
	if len(pluginList) == 0 {
		pluginList = auth.DefaultPluginSequence()
	}

	config := &Config{
		createdByParseConfig: true,
		Database:             settings["database"],
		CreateDatabase:       convertToBool(settings["create_database"], false),
		User:                 settings["user"],
		Password:             settings["password"],
		Role:                 settings["role"],
		AdditionalParams:     make(map[string]string),
		BuildFrontend: func(r io.Reader, w io.Writer) *fbproto.Client {
			return fbproto.NewClient(r, w, encoding)
		},
		BuildContextWatcherHandler: func(fbConn *FbConn) ctxwatch.Handler {
			if fbConn.target == connectTargetService {
				// op_cancel can end a service with a successful response.
				return &DeadlineContextWatcherHandler{Conn: fbConn.conn}
			}
			return &CancelRequestContextWatcherHandler{Conn: fbConn}
		},
		OnFbError:                  defaultOnFbError,
		AuthPluginList:             pluginList,
		WireCrypt:                  convertToBool(settings["wire_crypt"], true),
		WireCompression:            convertToBool(settings["wire_compression"], false),
		SystemUser:                 settings["system_user"],
		SystemHost:                 settings["system_host"],
		ApplicationName:            settings["application_name"],
		ClientVersion:              settings["client_version"],
		Encoding:                   settings["encoding"],
		SetDbCharset:               settings["set_db_charset"],
		DefaultTransactionReadOnly: convertToBool(settings["default_transaction_read_only"], false),
		Autocommit:                 convertToBool(settings["autocommit"], true),
		UseStreamBlobs:             convertToBool(settings["use_stream_blobs"], true),
		FetchBatchSize:             DefaultFetchBatchSize,
	}
	if s, ok := settings["default_transaction_isolation"]; ok {
		isolation := TxIsoLevel(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "_"))
		if _, err := defaultTransactionTPB(isolation, false); err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid default_transaction_isolation", err: err}
		}
		config.DefaultTransactionIsolation = isolation
	}
	if s, ok := settings["page_size"]; ok {
		value, err := parsePositiveIntSetting(s)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid page_size", err: err}
		}
		if !isValidPageSize(value) {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid page_size", err: errInvalidPageSize}
		}
		config.PageSize = value
	}
	if s, ok := settings["max_inline_blob_size"]; ok {
		value, err := parsePositiveIntSetting(s)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid max_inline_blob_size", err: err}
		}
		config.MaxInlineBlobSize = value
	}
	config.BlobBufferSize = DefaultBlobBufferSize
	if s, ok := settings["blob_buffer_size"]; ok {
		value, err := parsePositiveIntSetting(s)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid blob_buffer_size", err: err}
		}
		if value <= 0 || value > blobSegmentSizeMax {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid blob_buffer_size", err: fmt.Errorf("outside range 1..%d", blobSegmentSizeMax)}
		}
		config.BlobBufferSize = value
	}
	if s, ok := settings["max_blob_cache_size"]; ok {
		value, err := parsePositiveIntSetting(s)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid max_blob_cache_size", err: err}
		}
		config.MaxBlobCacheSize = value
	}
	if s, ok := settings["fetch_batch_size"]; ok {
		value, err := parsePositiveIntSetting(s)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid fetch_batch_size", err: err}
		}
		if value <= 0 {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid fetch_batch_size", err: errors.New("outside range 1..2147483647")}
		}
		config.FetchBatchSize = value
	}

	if connectTimeoutSetting, present := settings["connect_timeout"]; present {
		connectTimeout, err := parseConnectTimeoutSetting(connectTimeoutSetting)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid connect_timeout", err: err}
		}
		config.ConnectTimeout = connectTimeout
		config.DialFunc = makeConnectTimeoutDialFunc(connectTimeout)
	} else {
		defaultDialer := makeDefaultDialer()
		config.DialFunc = defaultDialer.DialContext
	}

	config.LookupFunc = makeDefaultResolver().LookupHost

	for k, v := range settings {
		isAdditional, present := availableParams[k]
		if !present {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid parameter", err: fmt.Errorf("%q is unknown", k)}
		}
		if isAdditional {
			config.AdditionalParams[k] = v
		}

	}

	hosts := strings.Split(settings["host"], ",")
	ports := strings.Split(settings["port"], ",")
	fallbacks := []*FallbackConfig{}

	if len(ports) > 1 && len(ports) != len(hosts) {
		return nil, &ParseConfigError{ConnString: connString, msg: fmt.Sprintf("could not match %d port numbers to %d hosts", len(ports), len(hosts))}
	}

	for i, host := range hosts {
		var portStr string
		if i < len(ports) {
			portStr = ports[i]
		} else {
			portStr = ports[0]
		}

		if host == "" {
			host = defaultHost()
		}
		if portStr == "" {
			portStr = defaultPort
		}

		port, err := parsePort(portStr)
		if err != nil {
			return nil, &ParseConfigError{ConnString: connString, msg: "invalid port"}
		}

		fallbacks = append(fallbacks, &FallbackConfig{
			Host: host,
			Port: port,
		})

	}

	config.Host = fallbacks[0].Host
	config.Port = fallbacks[0].Port
	config.Fallbacks = fallbacks[1:]

	switch tsa := settings["target_session_attrs"]; tsa {
	case "primary":
		config.ValidateConnect = ValidateConnectTargetSessionAttrsPrimary
	case "replica":
		config.ValidateConnect = ValidateConnectTargetSessionAttrsReplica
	case "prefer-replica":
		config.ValidateConnect = ValidateConnectTargetSessionAttrsPreferReplica
	case "read-only":
		config.ValidateConnect = ValidateConnectTargetSessionAttrsReadOnly
	case "read-write":
		config.ValidateConnect = ValidateConnectTargetSessionAttrsReadWrite
	case "any":
		// do nothing
	default:
		return nil, &ParseConfigError{ConnString: connString, msg: fmt.Sprintf("unknown target_session_attrs value: %v", tsa)}
	}

	return config, nil
}

func mergeSettings(settingSets ...map[string]string) map[string]string {
	settings := make(map[string]string)

	for _, s2 := range settingSets {
		for k, v := range s2 {
			settings[k] = v
		}
	}

	return settings
}

func parseEnvSettings() map[string]string {
	settings := make(map[string]string)

	nameMap := map[string]string{
		"FBHOST":               "host",
		"FBPORT":               "port",
		"FBDATABASE":           "database",
		"FBUSER":               "user",
		"FBPASSWORD":           "password",
		"FBAPPNAME":            "application_name",
		"FBCONNECT_TIMEOUT":    "connect_timeout",
		"FBTARGETSESSIONATTRS": "target_session_attrs",
		"FBFETCH_BATCH_SIZE":   "fetch_batch_size",
		"FBWIRECOMPRESSION":    "wire_compression",
		"FBTZ":                 "timezone",
		"FBSEARCHPATH":         "search_path",
	}

	for envname, realname := range nameMap {
		value := os.Getenv(envname)
		if value != "" {
			settings[realname] = value
		}
	}

	return settings
}

func parseAuthPluginList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	splitFn := func(r rune) bool {
		switch r {
		case ',', ';', ' ', '\t', '\n', '\r':
			return true
		default:
			return false
		}
	}

	parts := strings.FieldsFunc(raw, splitFn)
	if len(parts) == 0 {
		return nil
	}

	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

var asciiSpace = [256]uint8{'\t': 1, '\n': 1, '\v': 1, '\f': 1, '\r': 1, ' ': 1}

func parseKeywordValueSettings(s string) (map[string]string, error) {
	settings := make(map[string]string)

	s = strings.TrimLeft(s, " \t\n\r\v\f")
	for len(s) > 0 {
		var key, val string
		eqIdx := strings.IndexRune(s, '=')
		if eqIdx < 0 {
			return nil, errors.New("invalid keyword/value")
		}

		key = strings.Trim(s[:eqIdx], " \t\n\r\v\f")
		s = strings.TrimLeft(s[eqIdx+1:], " \t\n\r\v\f")
		switch {
		case len(s) == 0:
		case s[0] != '\'':
			end := 0
			for ; end < len(s); end++ {
				if asciiSpace[s[end]] == 1 {
					break
				}
				if s[end] == '\\' {
					end++
					if end == len(s) {
						return nil, errors.New("invalid backslash")
					}
				}
			}
			val = strings.ReplaceAll(strings.ReplaceAll(s[:end], "\\\\", "\\"), "\\'", "'")
			s = strings.TrimLeft(s[end:], " \t\n\r\v\f")
		default: // quoted string
			s = s[1:]
			end := 0
			for ; end < len(s); end++ {
				if s[end] == '\'' {
					break
				}
				if s[end] == '\\' {
					end++
					if end == len(s) {
						return nil, errors.New("unterminated quoted string in connection info string")
					}
				}
			}
			if end == len(s) {
				return nil, errors.New("unterminated quoted string in connection info string")
			}
			val = strings.ReplaceAll(strings.ReplaceAll(s[:end], "\\\\", "\\"), "\\'", "'")
			s = strings.TrimLeft(s[end+1:], " \t\n\r\v\f")
		}

		key = canonicalConnStringKey(key)

		if key == "" {
			return nil, errors.New("invalid keyword/value")
		}

		settings[key] = val
	}

	return settings, nil
}

func parsePort(s string) (uint16, error) {
	port, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, err
	}
	if port < 1 || port > math.MaxUint16 {
		return 0, errors.New("outside range")
	}
	return uint16(port), nil
}

func makeDefaultDialer() *net.Dialer {
	// rely on GOLANG KeepAlive settings
	return &net.Dialer{}
}

func makeDefaultResolver() *net.Resolver {
	return net.DefaultResolver
}

func parseConnectTimeoutSetting(s string) (time.Duration, error) {
	timeout, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if timeout < 0 {
		return 0, errors.New("negative timeout")
	}
	return time.Duration(timeout) * time.Second, nil
}

func parsePositiveIntSetting(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return 0, err
	}
	if value < 0 {
		return 0, errors.New("negative value")
	}
	return int(value), nil
}

func makeConnectTimeoutDialFunc(timeout time.Duration) DialFunc {
	d := makeDefaultDialer()
	d.Timeout = timeout
	return d.DialContext
}

var (
	// ErrReadOnlyConnection is returned when a read-write connection is required but the connection is read-only.
	ErrReadOnlyConnection = errors.New("read only connection")
	// ErrReadWriteConnection is returned when a read-only connection is required but the connection is read-write.
	ErrReadWriteConnection = errors.New("connection is not read only")
	// ErrPrimaryConnection is returned when a replica connection is required but the connection is primary.
	ErrPrimaryConnection = errors.New("not replica")
	// ErrReplicaConnection is returned when a primary connection is required but the connection is replica.
	ErrReplicaConnection = errors.New("not primary")
	// ErrReplicationNotConfigured is returned when replication not configured on host.
	ErrReplicationNotConfigured = errors.New("replication is not configured")
)

// ValidateConnectTargetSessionAttrsReadWrite is a ValidateConnectFunc that implements libpq compatible
// target_session_attrs=read-write.
func ValidateConnectTargetSessionAttrsReadWrite(ctx context.Context, fbConn *FbConn) error {
	res := fbConn.Exec(ctx, "select mon$read_only from mon$transactions where mon$transaction_id = current_transaction").Read()
	if res.Err != nil {
		return res.Err
	}

	if res.Rows[0][0][3] == 1 {
		return ErrReadOnlyConnection
	}

	return nil
}

// ValidateConnectTargetSessionAttrsReadOnly is a ValidateConnectFunc that implements libpq compatible
// target_session_attrs=read-only.
func ValidateConnectTargetSessionAttrsReadOnly(ctx context.Context, fbConn *FbConn) error {
	res := fbConn.Exec(ctx, "select mon$read_only from mon$transactions where mon$transaction_id = current_transaction").Read()
	if res.Err != nil {
		return res.Err
	}

	if res.Rows[0][0][3] != 1 {
		return ErrReadWriteConnection
	}

	return nil
}

func checkSessionAttrIsPrimary(ctx context.Context, fbConn *FbConn) (bool, error) {
	res := fbConn.Exec(ctx, "select rdb$get_context('SYSTEM', 'REPLICATING'), rdb$get_context('SYSTEM', 'REPLICA_MODE') from rdb$database").Read()
	if res.Err != nil {
		return false, res.Err
	}

	if len(res.Rows[0][1]) == 0 && string(res.Rows[0][0]) == "TRUE" {
		return true, nil
	} else if len(res.Rows[0][1]) != 0 {
		return false, nil
	}

	return false, ErrReplicationNotConfigured
}

// ValidateConnectTargetSessionAttrsReplica is a [ValidateConnectFunc] that implements
// target_session_attrs=replica.
func ValidateConnectTargetSessionAttrsReplica(ctx context.Context, fbConn *FbConn) error {
	isPrimary, err := checkSessionAttrIsPrimary(ctx, fbConn)

	if err != nil {
		return err
	}

	if isPrimary {
		return ErrPrimaryConnection
	}

	return nil
}

// ValidateConnectTargetSessionAttrsPrimary is a [ValidateConnectFunc] that implements
// target_session_attrs=primary.
func ValidateConnectTargetSessionAttrsPrimary(ctx context.Context, fbConn *FbConn) error {
	isPrimary, err := checkSessionAttrIsPrimary(ctx, fbConn)

	if err != nil {
		return err
	}

	if !isPrimary {
		return ErrReplicaConnection
	}

	return nil
}

// ValidateConnectTargetSessionAttrsPreferReplica is a [ValidateConnectFunc] that implements
// target_session_attrs=prefer-replica.
func ValidateConnectTargetSessionAttrsPreferReplica(ctx context.Context, fbConn *FbConn) error {
	isPrimary, err := checkSessionAttrIsPrimary(ctx, fbConn)

	if err != nil {
		return err
	}

	if isPrimary {
		return &NotPreferredError{err: ErrPrimaryConnection}
	}

	return nil
}

func convertToBool(s string, defaultValue bool) bool {
	v, err := strconv.ParseBool(s)
	if err != nil {
		v = defaultValue
	}
	return v
}

var validPageSizeValues = []int{4096, 8192, 16384, 32768}
var errInvalidPageSize = fmt.Errorf("only the following values are accepted: %v", validPageSizeValues)

func isValidPageSize(size int) bool {
	return slices.Contains(validPageSizeValues, size)
}

func validateConfig(config *Config) error {
	if config.CreateDatabase {
		if !isValidPageSize(config.PageSize) && config.PageSize != 0 {
			return errInvalidPageSize
		}
		_, err := fbproto.NewEncoding(config.SetDbCharset)
		if err != nil {
			return fmt.Errorf("set_db_charset error %w", err)
		}
		if s, ok := config.AdditionalParams["set_page_buffers"]; ok {
			value, err := strconv.ParseInt(s, 10, 32)
			if err != nil {
				return fmt.Errorf("set_page_buffers error %w", err)
			}
			if value != 0 && (value < 50 || value == math.MaxInt32) {
				return errors.New("set_page_buffers must be 0 or in range 50..2147483646")
			}
		}
	}

	if s, ok := config.AdditionalParams["num_buffers"]; ok {
		value, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return fmt.Errorf("num_buffers error %w", err)
		}
		if value < 25 {
			return errors.New("num_buffers must be in range 25..2147483647")
		}
	}
	if s, ok := config.AdditionalParams["server_connect_timeout"]; ok {
		value, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return fmt.Errorf("server_connect_timeout error %w", err)
		}
		if value < 0 {
			return errors.New("server_connect_timeout must not be negative")
		}
	}
	if s, ok := config.AdditionalParams["dummy_packet_interval"]; ok {
		value, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return fmt.Errorf("dummy_packet_interval error %w", err)
		}
		if value < 0 {
			return errors.New("dummy_packet_interval must not be negative")
		}
	}
	if s, ok := config.AdditionalParams["parallel_workers"]; ok {
		value, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return fmt.Errorf("parallel_workers error %w", err)
		}
		if value < 0 || value > 64 {
			return errors.New("parallel_workers must be in range 0..64")
		}
	}
	return nil
}
