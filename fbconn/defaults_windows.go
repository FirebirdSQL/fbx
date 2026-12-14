package fbconn

import (
	"os"
	"os/user"
	"runtime/debug"
	"strings"

	"github.com/firebirdsql/fbx/fbproto/auth"
)

// currentOSUser resolves the current OS user account. It is a seam so tests
// can simulate os/user.Current failing -- including the unrecoverable
// crashes reported in some restricted/broken-NSS container environments --
// without needing such an environment.
var currentOSUser = user.Current

func defaultSettings() map[string]string {
	settings := make(map[string]string)

	settings["host"] = defaultHost()
	settings["port"] = defaultPort
	settings["auth_plugin_list"] = auth.DefaultPluginListString()
	settings["wire_crypt"] = "true"
	settings["wire_compression"] = "false"
	settings["encoding"] = "UTF8"
	settings["set_db_charset"] = "UTF8"
	settings["blob_buffer_size"] = "16384"
	settings["use_stream_blobs"] = "true"
	settings["max_inline_blob_size"] = "65536"
	settings["max_blob_cache_size"] = "10485760"

	hostname, err := os.Hostname()
	if err == nil {
		settings["system_host"] = hostname
	}

	processname, err := os.Executable()
	if err == nil {
		if len(processname) > 255 {
			processname = processname[:255]
		}
	} else {
		processname = "fbx"
	}
	settings["application_name"] = processname

	if bi, ok := debug.ReadBuildInfo(); ok {
		settings["client_version"] = bi.Main.Version
	}

	settings["target_session_attrs"] = "any"

	return settings
}

// osUser returns the default system_user derived from the current
// OS account name. This is independent of the database user.
//
// Resolving this requires looking up the OS user account, which can be slow
// or, in some restricted container environments (e.g. distroless images
// with a broken NSS/CGO setup), crash the process. Callers must only call
// osUser when system_user is empty after parsing the connection string.
func osUser() (string, error) {
	user, err := currentOSUser()
	if err != nil {
		return "", err
	}
	username := user.Username
	if i := strings.LastIndexByte(username, '\\'); i >= 0 {
		username = username[i+1:]
	}
	return username, err
}

func defaultHost() string {
	return "localhost"
}
