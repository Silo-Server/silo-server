package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/netguard"
)

// PackageError is an install or update refused because of the plugin package
// itself or the catalog that lists it: a failed download, a checksum
// mismatch, an unsupported platform or API version, or a binary that is not
// the plugin its catalog lists. Message is written for the admin who asked for
// the install and names no URL or checksum; Err keeps the detail for logs.
// Transient marks a failure to reach the catalog or download host, which the
// same request may get past later; every other PackageError recurs until the
// package or catalog changes.
type PackageError struct {
	Message   string
	Transient bool
	Err       error
}

func (e *PackageError) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *PackageError) Unwrap() error { return e.Err }

func packageError(err error, format string, args ...any) error {
	return &PackageError{Message: fmt.Sprintf(format, args...), Err: err}
}

func transientPackageError(err error, format string, args ...any) error {
	return &PackageError{Message: fmt.Sprintf(format, args...), Transient: true, Err: err}
}

// AsPackageError returns err's PackageError, if it has one.
func AsPackageError(err error) (*PackageError, bool) {
	var packageErr *PackageError
	if !errors.As(err, &packageErr) {
		return nil, false
	}
	return packageErr, true
}

// maxPluginDownloadBytes caps a downloaded plugin archive or binary, as an
// upload is.
const maxPluginDownloadBytes = 256 << 20

// fetchPackageResource GETs a plugin archive of up to maxPluginDownloadBytes.
// subject names it for the admin, such as "the plugin". An unreachable host,
// 429, 5xx or a cut-off body is a transient PackageError; an address that
// isn't a valid http or https link, any other status, or a body over the
// limit is a permanent one. A body that sends nothing for
// packageFetchReadIdleTimeout counts as cut off. A canceled ctx returns its
// own error, not a PackageError.
func fetchPackageResource(ctx context.Context, client *http.Client, rawURL, subject string) ([]byte, error) {
	data, err := fetchPackageResourceLimited(ctx, client, rawURL, subject, maxPluginDownloadBytes)
	return data, pluginDownloadError(err, subject)
}

// pluginDownloadError names the limit when err is a plugin download over
// maxPluginDownloadBytes, and is err otherwise.
func pluginDownloadError(err error, subject string) error {
	if errors.Is(err, errPackageResourceTooLarge) {
		return packageError(err, "The download of %s exceeds the %d MiB size limit.", subject, maxPluginDownloadBytes>>20)
	}
	return err
}

// errPackageResourceTooLarge is the cause when a body exceeds the limit given
// to fetchPackageResourceLimited.
var errPackageResourceTooLarge = errors.New("response body exceeds the size limit")

// fetchPackageResourceLimited is fetchPackageResource with the caller's
// limit: a body longer than maxBytes stops the read and returns
// errPackageResourceTooLarge, which the caller turns into its own
// PackageError.
func fetchPackageResourceLimited(ctx context.Context, client *http.Client, rawURL, subject string, maxBytes int64) ([]byte, error) {
	return fetchPackageResourceWithIdle(ctx, client, rawURL, subject, packageFetchReadIdleTimeout, maxBytes)
}

// packageResourceValidator is an ETag and the URL that answered with it. A
// repository that redirects to another URL can meet the same ETag there, so
// the validator goes only to its own URL, and only a 304 from that URL
// counts.
type packageResourceValidator struct {
	etag string
	url  string
}

// condition sets If-None-Match on req when req goes to v's URL, and removes
// it otherwise.
func (v packageResourceValidator) condition(req *http.Request) {
	if req.URL.String() == v.url {
		req.Header.Set("If-None-Match", v.etag)
	} else {
		req.Header.Del("If-None-Match")
	}
}

// conditionalClient returns client set to condition every redirect with v,
// since a redirect otherwise copies the first request's If-None-Match.
func (v packageResourceValidator) conditionalClient(client *http.Client) *http.Client {
	conditional := *client
	checkRedirect := client.CheckRedirect
	conditional.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		v.condition(req)
		if checkRedirect != nil {
			return checkRedirect(req, via)
		}
		if len(via) >= 10 { // the http.Client default
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &conditional
}

type packageResourceFetchResult struct {
	data []byte
	// validator is the response's ETag and the URL that answered, after any
	// redirect.
	validator   packageResourceValidator
	notModified bool
	// noStore reports a Cache-Control: no-store response.
	noStore bool
}

// hasNoStore reports whether h carries the Cache-Control no-store directive.
func hasNoStore(h http.Header) bool {
	for _, value := range h.Values("Cache-Control") {
		for directive := range strings.SplitSeq(value, ",") {
			name, _, _ := strings.Cut(directive, "=")
			if strings.EqualFold(strings.TrimSpace(name), "no-store") {
				return true
			}
		}
	}
	return false
}

// fetchPackageFile downloads rawURL to an unlinked temporary file in dir, so a
// plugin of any size takes no memory, and returns it with its SHA-256. The
// caller closes the file, which frees its space. It caps the body as
// fetchPackageResource does.
func fetchPackageFile(ctx context.Context, client *http.Client, rawURL, subject, dir string) (_ *os.File, _ [sha256.Size]byte, err error) {
	var checksum [sha256.Size]byte
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, checksum, fmt.Errorf("create plugin directory %q: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, "download-")
	if err != nil {
		return nil, checksum, fmt.Errorf("create plugin download file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()
	if err := os.Remove(file.Name()); err != nil {
		return nil, checksum, fmt.Errorf("unlink plugin download file: %w", err)
	}
	hash := sha256.New()
	if _, err := fetchPackageBody(ctx, client, rawURL, subject, packageFetchReadIdleTimeout, maxPluginDownloadBytes, packageResourceValidator{}, io.MultiWriter(file, hash)); err != nil {
		return nil, checksum, pluginDownloadError(err, subject)
	}
	hash.Sum(checksum[:0])
	return file, checksum, nil
}

// packageStoreError is a failure to store a downloaded body, as opposed to
// one of the download, which a retry could mend.
type packageStoreError struct{ err error }

func (e *packageStoreError) Error() string { return "store the download: " + e.err.Error() }
func (e *packageStoreError) Unwrap() error { return e.err }

// packageStoreWriter marks the errors of the writer a body is stored to.
type packageStoreWriter struct{ w io.Writer }

func (s packageStoreWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		err = &packageStoreError{err}
	}
	return n, err
}

// fetchPackageResourceWithIdle fetches rawURL; maxBytes > 0 caps the body.
func fetchPackageResourceWithIdle(ctx context.Context, client *http.Client, rawURL, subject string, readIdle time.Duration, maxBytes int64) ([]byte, error) {
	res, err := fetchPackageResourceConditional(ctx, client, rawURL, subject, readIdle, maxBytes, packageResourceValidator{})
	if err != nil {
		return nil, err
	}
	return res.data, nil
}

// fetchPackageResourceConditional fetches rawURL, sending validator's ETag as
// If-None-Match to validator's URL when the request or a redirect reaches it.
// A 304 from that URL returns notModified with any refreshed ETag; a 304 from
// any other URL is an unexpected status.
func fetchPackageResourceConditional(ctx context.Context, client *http.Client, rawURL, subject string, readIdle time.Duration, maxBytes int64, validator packageResourceValidator) (packageResourceFetchResult, error) {
	var body bytes.Buffer
	res, err := fetchPackageBody(ctx, client, rawURL, subject, readIdle, maxBytes, validator, &body)
	if err != nil {
		return packageResourceFetchResult{}, err
	}
	res.data = body.Bytes()
	return res, nil
}

// fetchPackageBody is fetchPackageResourceConditional writing the body to
// into, which on an error may hold part of it.
func fetchPackageBody(ctx context.Context, client *http.Client, rawURL, subject string, readIdle time.Duration, maxBytes int64, validator packageResourceValidator, into io.Writer) (packageResourceFetchResult, error) {
	fetchCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Only admins add repositories, and a repository on the server's own
	// network is a supported setup. The netguard transport still refuses
	// blocked addresses on every dial and redirect.
	req, err := http.NewRequestWithContext(netguard.WithPrivateAccess(fetchCtx), http.MethodGet, rawURL, nil)
	if err != nil {
		return packageResourceFetchResult{}, invalidPackageAddressError(fmt.Errorf("build request for %q: %w", rawURL, err), subject)
	}
	// The transport refuses any other address before connecting, and a retry
	// can't change that.
	if (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
		return packageResourceFetchResult{}, invalidPackageAddressError(fmt.Errorf("fetch %q: not an http or https address", rawURL), subject)
	}
	if validator.etag != "" {
		validator.condition(req)
		client = validator.conditionalClient(client)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return packageResourceFetchResult{}, fmt.Errorf("fetch %q: %w", rawURL, ctx.Err())
		}
		// A refused address stays refused, so retrying can't help.
		if errors.Is(err, netguard.ErrBlockedDestination) || errors.Is(err, netguard.ErrPrivateDestination) {
			return packageResourceFetchResult{}, refusedPackageAddressError(fmt.Errorf("fetch %q: %w", rawURL, err), subject)
		}
		return packageResourceFetchResult{}, transientPackageError(fmt.Errorf("fetch %q: %w", rawURL, err),
			"Silo couldn't reach the host for %s. Check that this server can reach it, then try again.", subject)
	}
	defer func() { _ = resp.Body.Close() }()
	answered := packageResourceValidator{
		etag: strings.TrimSpace(resp.Header.Get("ETag")),
		url:  resp.Request.URL.String(),
	}
	if resp.StatusCode == http.StatusNotModified && validator.etag != "" && answered.url == validator.url {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return packageResourceFetchResult{validator: answered, notModified: true, noStore: hasNoStore(resp.Header)}, nil
	}
	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("fetch %q: unexpected status %d", rawURL, resp.StatusCode)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			return packageResourceFetchResult{}, transientPackageError(statusErr, "Silo couldn't download %s: its host answered HTTP %d. Try again in a moment.", subject, resp.StatusCode)
		}
		return packageResourceFetchResult{}, packageError(statusErr, "Silo couldn't download %s: its host answered HTTP %d.", subject, resp.StatusCode)
	}
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return packageResourceFetchResult{}, fmt.Errorf("read %q: %w (%d bytes)", rawURL, errPackageResourceTooLarge, maxBytes)
	}
	body := newIdleTimeoutReader(resp.Body, readIdle, cancel)
	defer body.stop()
	var reader io.Reader = body
	if maxBytes > 0 {
		reader = io.LimitReader(body, maxBytes+1)
	}
	size, err := io.Copy(packageStoreWriter{into}, reader)
	if err != nil {
		if ctx.Err() != nil {
			return packageResourceFetchResult{}, fmt.Errorf("read %q: %w", rawURL, ctx.Err())
		}
		if stored, ok := errors.AsType[*packageStoreError](err); ok {
			return packageResourceFetchResult{}, fmt.Errorf("read %q: %w", rawURL, stored)
		}
		if cause := context.Cause(fetchCtx); errors.Is(cause, errPackageReadStalled) {
			err = cause
		}
		return packageResourceFetchResult{}, transientPackageError(fmt.Errorf("read %q: %w", rawURL, err), "The download of %s was interrupted. Try again.", subject)
	}
	if maxBytes > 0 && size > maxBytes {
		return packageResourceFetchResult{}, fmt.Errorf("read %q: %w (%d bytes)", rawURL, errPackageResourceTooLarge, maxBytes)
	}
	return packageResourceFetchResult{validator: answered, noStore: hasNoStore(resp.Header)}, nil
}

func unsupportedAPIVersionError(version, supported string) error {
	return packageError(fmt.Errorf("plugin silo_api_version %q is not supported", version),
		"This plugin needs Silo plugin API %q, and this server supports %q.", version, supported)
}

func invalidPackageAddressError(err error, subject string) error {
	return packageError(err, "Silo can't download %s: its address isn't a valid http or https link.", subject)
}

// refusedPackageAddressError reports an address the netguard transport
// refused, such as a link-local or cloud metadata address. Like an invalid
// address it is permanent.
func refusedPackageAddressError(err error, subject string) error {
	return packageError(err, "Silo can't download %s: its address is in a range this server never connects to.", subject)
}
