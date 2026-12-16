package fbconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"syscall"

	"github.com/firebirdsql/fbx/fbproto"
	"github.com/firebirdsql/fbx/internal/operationerror"
)

// SafeToRetry reports whether the failed call is guaranteed not to have sent its
// SQL or transaction command. For a call that executes SQL and then commits or
// cleans up resources, the decision covers the complete call. False means that
// safe retry is not guaranteed; it does not prove that the command executed.
func SafeToRetry(err error) bool {
	var retryableErr interface{ SafeToRetry() bool }
	if errors.As(err, &retryableErr) {
		return retryableErr.SafeToRetry()
	}
	return false
}

// Timeout reports whether err contains a context deadline or network timeout
// detected by fbconn. Manual cancellation alone returns false.
// Timeouts from application code such as ValidateConnect, AfterConnect or a
// service output writer count only if a nested fbconn call marked them.
func Timeout(err error) bool {
	var timeoutErr *errTimeout
	return errors.As(err, &timeoutErr)
}

type FbError struct {
	Object   int
	BlobId   int64
	GdsCodes []int
	SqlErr   int
	Code     string
	Message  string
	Line     int
	Position int
}

// IsConnectionFatal reports whether a server error makes the connection unsafe for further use.
// Transport and protocol errors are handled separately and do not produce an [FbError].
func IsConnectionFatal(err *FbError) bool {
	if err == nil {
		return false
	}

	// readStatusVector supplies a fallback SQLSTATE when the server omits it. A non-empty malformed value therefore
	// indicates an unexpected server or protocol condition.
	if err.Code != "" && len(err.Code) != 5 {
		return true
	}

	if len(err.Code) == 5 && err.Code[:2] == "08" {
		return true
	}

	switch err.Code {
	case "2E000", // Invalid connection name.
		"HY001", // Memory allocation error.
		"HYT00", // Timeout expired.
		"HYT01": // Connection timeout expired.
		return true
	}

	for _, code := range err.GdsCodes {
		if isConnectionFatalGDSCode(code) {
			return true
		}
	}

	return false
}

func isConnectionFatalGDSCode(code int) bool {
	switch code {
	case fbproto.Isc_bad_db_handle,
		fbproto.Isc_network_error,
		fbproto.Isc_net_read_err,
		fbproto.Isc_net_write_err,
		fbproto.Isc_lost_db_connection,
		fbproto.Isc_io_error,
		fbproto.Isc_req_sync,
		fbproto.Isc_unavailable,
		fbproto.Isc_shutdown,
		fbproto.Isc_att_shutdown,
		fbproto.Isc_net_server_shutdown,
		fbproto.Isc_att_shut_killed,
		fbproto.Isc_att_shut_idle,
		fbproto.Isc_att_shut_db_down,
		fbproto.Isc_att_shut_engine,
		fbproto.Isc_ses_reset_failed,
		fbproto.Isc_exception_stack_overflow:
		return true
	default:
		return false
	}
}

func (e *FbError) SQLState() string {
	return e.Code
}

func (e *FbError) Error() string {
	return e.Message + "\nSQLSTATE " + e.Code
}

func ErrorResponseToFbError(errorResponse *fbproto.ErrorResponse) *FbError {
	gdsCodes := append([]int(nil), errorResponse.GdsCodes...)
	return &FbError{
		Object:   errorResponse.Object,
		BlobId:   errorResponse.BlobId,
		GdsCodes: gdsCodes,
		SqlErr:   errorResponse.SqlErr,
		Code:     errorResponse.SqlState,
		Message:  errorResponse.Message,
		Line:     errorResponse.Line,
		Position: errorResponse.Position,
	}
}

// ConnectError is the error returned when a connection attempt fails.
type ConnectError struct {
	Config *Config // The configuration that was used in the connection attempt.
	err    error
}

func (e *ConnectError) Error() string {
	prefix := fmt.Sprintf("failed to connect to `user=%s database=%s`:", e.Config.User, e.Config.Database)
	details := e.err.Error()
	if strings.Contains(details, "\n") {
		return prefix + "\n\t" + strings.ReplaceAll(details, "\n", "\n\t")
	} else {
		return prefix + " " + details
	}
}

func (e *ConnectError) Unwrap() error {
	return e.err
}

type perDialConnectError struct {
	address          string
	originalHostname string
	err              error
}

func (c *connectOneConfig) wrapError(msg string, err error) *perDialConnectError {
	return &perDialConnectError{
		address:          c.address,
		originalHostname: c.originalHostname,
		err:              fmt.Errorf("%s: %w", msg, err),
	}
}

func (e *perDialConnectError) Error() string {
	return fmt.Sprintf("%s (%s): %s", e.address, e.originalHostname, e.err.Error())
}

func (e *perDialConnectError) Unwrap() error {
	return e.err
}

type connLockError struct {
	status string
}

// ErrConnClosed is returned, possibly wrapped, when an operation is attempted on a closed connection.
var ErrConnClosed = errors.New("conn closed")

func (e *connLockError) SafeToRetry() bool {
	return true // a lock failure by definition happens before the connection is used.
}

func (e *connLockError) Error() string {
	return e.status
}

func (e *connLockError) Unwrap() error {
	if e.status == "conn closed" {
		return ErrConnClosed
	}
	return nil
}

// ParseConfigError is the error returned when a connection string cannot be parsed.
type ParseConfigError struct {
	ConnString string // The connection string that could not be parsed.
	msg        string
	err        error
}

func NewParseConfigError(conn, msg string, err error) error {
	return &ParseConfigError{
		ConnString: conn,
		msg:        msg,
		err:        err,
	}
}

func (e *ParseConfigError) Error() string {
	// Now that ParseConfigError is public and ConnString is available to the developer, perhaps it would be better only
	// return a static string. That would ensure that the error message cannot leak a password. The ConnString field would
	// allow access to the original string if desired and Unwrap would allow access to the underlying error.
	connString := redactPW(e.ConnString)
	if e.err == nil {
		return fmt.Sprintf("cannot parse `%s`: %s", connString, e.msg)
	}
	return fmt.Sprintf("cannot parse `%s`: %s (%s)", connString, e.msg, e.err.Error())
}

func (e *ParseConfigError) Unwrap() error {
	return e.err
}

// withContextError preserves the original failure and retry policy. Only the
// request's own deadline can add a timeout marker to a callback error.
func withContextError(err, ctxErr error) error {
	if err == nil || ctxErr == nil {
		return err
	}
	if !errors.Is(err, ctxErr) {
		err = operationerror.Join(err, ctxErr)
	}
	if ctxErr == context.DeadlineExceeded && !Timeout(err) {
		return &errTimeout{err: err}
	}
	return err
}

// networkContextError keeps the original network failure and its retry policy
// when the context also ends. Classify each attempt before joining failures.
func networkContextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return withContextError(err, ctxErr)
	}
	if isNetworkTimeout(err) && !Timeout(err) {
		return &errTimeout{err: err}
	}
	return err
}

func isNetworkTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func normalizeTimeoutError(ctx context.Context, err error) error {
	if isNetworkTimeout(err) {
		switch ctx.Err() {
		case context.Canceled:
			// Since the timeout was caused by a context cancellation, the actual error is context.Canceled not the timeout error.
			return context.Canceled
		case context.DeadlineExceeded:
			return &errTimeout{err: ctx.Err()}
		default:
			return &errTimeout{err: err}
		}
	}
	return err
}

// normalizeConnClosedError converts transport-level connection breakage (EOF / reset / closed socket)
// into an FbError with SQLSTATE 08006 so callers don't have to special-case io.EOF.
//
// It intentionally does not convert timeout errors; those are handled by normalizeTimeoutError.
func normalizeConnClosedError(err error) error {
	if err == nil {
		return nil
	}

	// Keep timeout errors intact.
	if isNetworkTimeout(err) {
		return err
	}

	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return &FbError{
			Message: fmt.Sprintf("Connection failure: %s\n", err.Error()),
			Code:    "08006",
		}
	}

	return err
}

type fbconnError struct {
	msg         string
	err         error
	safeToRetry bool
}

func (e *fbconnError) Error() string {
	if e.msg == "" {
		return e.err.Error()
	}
	if e.err == nil {
		return e.msg
	}
	return fmt.Sprintf("%s: %s", e.msg, e.err.Error())
}

func (e *fbconnError) SafeToRetry() bool {
	return e.safeToRetry
}

func (e *fbconnError) Unwrap() error {
	return e.err
}

// errTimeout marks a timeout detected by fbconn.
type errTimeout struct {
	err error
}

func (e *errTimeout) Error() string {
	return fmt.Sprintf("timeout: %s", e.err.Error())
}

func (e *errTimeout) SafeToRetry() bool {
	return SafeToRetry(e.err)
}

func (e *errTimeout) Unwrap() error {
	return e.err
}

type contextAlreadyDoneError struct {
	err error
}

func (e *contextAlreadyDoneError) Error() string {
	return fmt.Sprintf("context already done: %s", e.err.Error())
}

func (e *contextAlreadyDoneError) SafeToRetry() bool {
	return true
}

func (e *contextAlreadyDoneError) Unwrap() error {
	return e.err
}

// newContextAlreadyDoneError marks a request stopped before it was sent.
func newContextAlreadyDoneError(ctx context.Context) error {
	ctxErr := ctx.Err()
	err := &contextAlreadyDoneError{err: ctxErr}
	if ctxErr == context.DeadlineExceeded {
		return &errTimeout{err: err}
	}
	return err
}

func redactPW(connString string) string {
	if strings.HasPrefix(connString, "firebird://") || strings.HasPrefix(connString, "firebirdsql://") {
		return redactURLPassword(connString)
	}
	quotedKV := regexp.MustCompile(`password='[^']*'`)
	connString = quotedKV.ReplaceAllLiteralString(connString, "password=xxxxx")
	plainKV := regexp.MustCompile(`password=[^ ]*`)
	connString = plainKV.ReplaceAllLiteralString(connString, "password=xxxxx")
	brokenURL := regexp.MustCompile(`:[^:@]+?@`)
	connString = brokenURL.ReplaceAllLiteralString(connString, ":xxxxx@")
	return connString
}

// redactURLPassword masks recognizable password values in a connection URI.
// For a URI that parses cleanly the component boundaries are certain, and
// every password position -- the userinfo password and password
// query values -- is reliably masked with the rest of the string left intact.
// It is also deliberately usable without a successful parse -- the strings
// that reach ParseConfigError are often exactly the ones that failed to parse
// -- but malformed syntax can make component boundaries ambiguous, so for
// such input redaction is best-effort and may over-mask.
//
// For URI shapes it recognizes, it mirrors parseURLSettings structurally
// rather than pattern-matching the raw text: the userinfo password is whatever
// follows the first ':' before the terminating '@' (found with the parser's
// lookahead), and a query value is masked when its percent-decoded key
// canonicalizes to password. This uses the same decoding as the
// parser, so encoded spellings like pass%77ord are caught and the whole
// recognized raw value is masked no matter what bytes it contains.
func redactURLPassword(connString string) string {
	const mask = "xxxxx"
	var b strings.Builder
	b.Grow(len(connString))

	p := connString
	for _, prefix := range []string{"firebirdsql://", "firebird://"} {
		if rest, ok := strings.CutPrefix(connString, prefix); ok {
			b.WriteString(prefix)
			p = rest
			break
		}
	}

	if i := strings.IndexAny(p, "@/"); i >= 0 && p[i] == '@' {
		user, _, hasPassword := strings.Cut(p[:i], ":")
		p = p[i+1:]
		b.WriteString(user)
		if hasPassword {
			b.WriteString(":" + mask)
		}
		b.WriteByte('@')
	}

	// Malformed URIs may leave password text outside the parsed userinfo.
	// Apply the following heuristics only when uriStructureUnambiguous fails.
	//
	// If findParametersStart identifies a candidate query suffix, preserve it
	// for password-key masking below and process only the preceding text.
	// In that prefix, mask colon-to-'@' spans when an '@' is present;
	// otherwise, replace colon-to-'/' spans with ":xxxxx@".
	//
	// Without a candidate query suffix, mask colon-to-'@' spans only when the
	// last '@' precedes the last '/', or when no '/' remains. Each span extends
	// through embedded colons so that colon-containing passwords are masked
	// together. These rules are best effort: malformed input can have ambiguous
	// component boundaries, so masking may be incomplete or include other data.
	if ind := findParametersStart(p); ind != -1 {
		tmp := p[:ind]
		if !uriStructureUnambiguous(connString) {
			if strings.IndexByte(tmp, '@') >= 0 {
				brokenUserinfo := regexp.MustCompile(`:[^@]+@`)
				tmp = brokenUserinfo.ReplaceAllLiteralString(tmp, ":xxxxx@")
			} else {
				brokenUserinfo := regexp.MustCompile(`:[^/]+/`)
				tmp = brokenUserinfo.ReplaceAllLiteralString(tmp, ":xxxxx@")
			}
		}
		p = tmp + p[ind:]
	} else if strings.IndexByte(p, '@') >= 0 && !uriStructureUnambiguous(connString) &&
		(strings.LastIndexByte(p, '@') < strings.LastIndexByte(p, '/') || 0 > strings.LastIndexByte(p, '/')) {
		brokenUserinfo := regexp.MustCompile(`:[^@]+@`)
		p = brokenUserinfo.ReplaceAllLiteralString(p, ":xxxxx@")

	}

	qi := uriQueryStart(p)
	if qi < 0 {
		b.WriteString(p)
		return b.String()
	}
	b.WriteString(p[:qi])
	query := p[qi+1:]
	b.WriteByte('?')

	for i, pair := range strings.Split(query, "&") {
		if i > 0 {
			b.WriteByte('&')
		}
		rawKey, _, hasValue := strings.Cut(pair, "=")
		if !hasValue {
			b.WriteString(pair)
			continue
		}
		switch canonicalConnStringKey(uriDecodeLenient(rawKey)) {
		case "password":
			b.WriteString(rawKey)
			b.WriteByte('=')
			b.WriteString(mask)
		default:
			b.WriteString(pair)
		}
	}
	return b.String()
}

func findParametersStart(p string) (ind int) {
	ind = strings.LastIndex(p, "?")
	if ind == -1 {
		return
	}
	ind2 := strings.Index(p[ind:], "=")
	if ind2 == -1 {
		return -1
	}
	ind3 := strings.LastIndex(p[:ind2+ind], "/")
	if ind3 == -1 {
		return -1
	}
	return

}

// uriStructureUnambiguous reports whether connString parses as a connection
// URI whose component boundaries are certain, meaning redactURLPassword's
// structural walk is exact and no password bytes can sit outside the two
// positions it masks (the userinfo password and password-keyed query values).
// That requires parseURLSettings to accept the string and every port element
// to be numeric or empty: the parser accepts arbitrary text in the port slot
// (firebird://a@u:sec:ret@h parses with port "sec:ret@h"), so a non-numeric
// port may be a mislaid password and keeps the string in best-effort
// territory.
func uriStructureUnambiguous(connString string) bool {
	settings, _, err := parseURLSettings(connString)
	if err != nil {
		return false
	}
	for part := range strings.SplitSeq(settings["port"], ",") {
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// uriQueryStart returns the index of the '?' that begins the query component
// of p (the post-scheme, post-userinfo part of a connection URI), or -1 if
// there is none. It follows parseURLSettings' structure: '[' at the start of
// a netloc element opens an IPv6 bracket whose contents -- deliberately
// unvalidated -- may contain a literal '?' that is host data, not the query
// delimiter. On an unterminated bracket (the parser errors there) it falls
// back to the first '?' anywhere. With no valid structure to follow,
// over-including text gives the best-effort redactor more candidate pairs to
// inspect.
func uriQueryStart(p string) int {
	i := 0
	for {
		if i < len(p) && p[i] == '[' {
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				return strings.IndexByte(p, '?')
			}
			i += end + 1
		}
		// Host and port data: everything up to a '/', '?', or ','.
		for i < len(p) && p[i] != '/' && p[i] != '?' && p[i] != ',' {
			i++
		}
		if i < len(p) && p[i] == ',' {
			i++
			continue
		}
		break
	}
	if i == len(p) {
		return -1
	}
	if p[i] == '?' {
		return i
	}
	// p[i] == '/': a path follows; the first '?' after it starts the query.
	if j := strings.IndexByte(p[i:], '?'); j >= 0 {
		return i + j
	}
	return -1
}

type NotPreferredError struct {
	err         error
	safeToRetry bool
}

func (e *NotPreferredError) Error() string {
	return fmt.Sprintf("standby server not found: %s", e.err.Error())
}

func (e *NotPreferredError) SafeToRetry() bool {
	return e.safeToRetry
}

func (e *NotPreferredError) Unwrap() error {
	return e.err
}
