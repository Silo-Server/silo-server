package s3client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// ErrNotModified is returned when a conditional GetObject matched the caller's
// If-None-Match or If-Modified-Since validator (HTTP 304). No body was sent.
var ErrNotModified = errors.New("s3: object not modified")

// ErrRangeNotSatisfiable is returned when a ranged GetObject requested a byte
// range outside the object's size (HTTP 416 / InvalidRange).
var ErrRangeNotSatisfiable = errors.New("s3: range not satisfiable")

// ErrOptionsRejected is returned when GetObjectStreamWith gets a 412, 400 or
// 501: statuses with which a store refuses forwarded preconditions or a range
// it does not support, so a plain GetObject may still succeed. A 5xx or a
// timeout is not wrapped; the SDK has already retried it.
var ErrOptionsRejected = errors.New("s3: get options rejected")

// GetOptions carries HTTP conditional and byte-range headers for GetObject.
type GetOptions struct {
	// IfNoneMatch forwards a single entity tag in the S3 If-None-Match header.
	IfNoneMatch string
	// IfModifiedSince forwards a timestamp in the S3 If-Modified-Since header.
	IfModifiedSince time.Time
	// Range forwards a single byte range (for example "bytes=0-1023").
	Range string
}

// GetStreamResult describes a streaming GetObject response, including partial
// byte-range metadata when S3 returned 206 Partial Content.
type GetStreamResult struct {
	Info ObjectInfo
	// Partial is true when S3 answered with 206 Partial Content for a byte
	// range. Info.SizeBytes then holds the total object size (when S3 reported
	// it in Content-Range), while RangeLength is the length of the returned
	// stream and ContentRange is the raw Content-Range header value.
	Partial      bool
	ContentRange string
	RangeLength  int64
}

// GetObjectStreamWith fetches an object stream with optional HTTP preconditions
// and byte-range selection. When S3 answers 304 Not Modified it returns
// ErrNotModified with any ETag/Last-Modified metadata from the 304 headers and
// a nil reader. When S3 answers 416 InvalidRange it returns
// ErrRangeNotSatisfiable with ContentRange (and Info.SizeBytes when known).
func (c *Client) GetObjectStreamWith(ctx context.Context, bucket, key string, opts GetOptions) (io.ReadCloser, GetStreamResult, error) {
	objectKey := c.prefixedKey(key)
	input := &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objectKey),
	}
	if opts.IfNoneMatch != "" {
		input.IfNoneMatch = aws.String(opts.IfNoneMatch)
	}
	if !opts.IfModifiedSince.IsZero() {
		t := opts.IfModifiedSince.UTC()
		input.IfModifiedSince = &t
	}
	if opts.Range != "" {
		input.Range = aws.String(opts.Range)
	}

	out, err := c.s3Client.GetObject(ctx, input)
	if err != nil {
		if isNotFoundErr(err) {
			return nil, GetStreamResult{}, ErrNotFound
		}
		switch status := httpStatusCode(err); {
		case status == http.StatusNotModified:
			return nil, GetStreamResult{Info: responseErrorObjectInfo(key, err)}, ErrNotModified
		case status == http.StatusRequestedRangeNotSatisfiable || ErrorCode(err) == "InvalidRange":
			info, contentRange := responseErrorRangeInfo(key, err)
			return nil, GetStreamResult{Info: info, ContentRange: contentRange}, ErrRangeNotSatisfiable
		case status == http.StatusPreconditionFailed || status == http.StatusBadRequest || status == http.StatusNotImplemented:
			return nil, GetStreamResult{}, fmt.Errorf("s3 GetObject %s/%s: %w: %w", bucket, key, ErrOptionsRejected, err)
		}
		return nil, GetStreamResult{}, fmt.Errorf("s3 GetObject %s/%s: %w", bucket, key, err)
	}

	info := ObjectInfo{
		Key:          key,
		SizeBytes:    aws.ToInt64(out.ContentLength),
		LastModified: out.LastModified,
		ETag:         aws.ToString(out.ETag),
	}
	res := GetStreamResult{Info: info}
	if cr := strings.TrimSpace(aws.ToString(out.ContentRange)); cr != "" {
		res.Partial = true
		res.ContentRange = cr
		rangeLen, hasRangeLen, total, hasTotal := parseContentRange(cr)
		switch {
		case out.ContentLength != nil && *out.ContentLength >= 0:
			res.RangeLength = *out.ContentLength
		case hasRangeLen:
			res.RangeLength = rangeLen
		default:
			res.RangeLength = -1
		}
		// Content-Length counts the range, not the object.
		res.Info.SizeBytes = -1
		if hasTotal {
			res.Info.SizeBytes = total
		}
	}
	return out.Body, res, nil
}

func responseErrorHeaders(err error) http.Header {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.Response != nil {
		return respErr.Response.Header
	}
	return nil
}

func responseErrorObjectInfo(key string, err error) ObjectInfo {
	info := ObjectInfo{Key: key}
	hdr := responseErrorHeaders(err)
	if hdr == nil {
		return info
	}
	info.ETag = strings.TrimSpace(hdr.Get("ETag"))
	if raw := strings.TrimSpace(hdr.Get("Last-Modified")); raw != "" {
		if t, parseErr := http.ParseTime(raw); parseErr == nil {
			info.LastModified = &t
		}
	}
	return info
}

func responseErrorRangeInfo(key string, err error) (ObjectInfo, string) {
	info := ObjectInfo{Key: key, SizeBytes: -1}
	hdr := responseErrorHeaders(err)
	if hdr == nil {
		return info, ""
	}
	cr := strings.TrimSpace(hdr.Get("Content-Range"))
	if total, ok := parseContentRangeTotal(cr); ok {
		info.SizeBytes = total
	}
	return info, cr
}

// parseContentRange extracts the byte-range length (end-start+1) and total
// object size from a Content-Range header such as "bytes 0-9/100",
// "bytes 0-9/*", or "bytes */100".
func parseContentRange(header string) (rangeLen int64, hasRangeLen bool, total int64, hasTotal bool) {
	spec, totalStr, ok := strings.Cut(header, "/")
	if !ok {
		return 0, false, 0, false
	}
	totalStr = strings.TrimSpace(totalStr)
	if totalStr != "" && totalStr != "*" {
		if n, err := strconv.ParseInt(totalStr, 10, 64); err == nil && n >= 0 {
			total, hasTotal = n, true
		}
	}
	spec = strings.TrimSpace(spec)
	if bytesSpec, hasBytes := strings.CutPrefix(spec, "bytes "); hasBytes {
		startStr, endStr, hasDash := strings.Cut(strings.TrimSpace(bytesSpec), "-")
		if hasDash {
			start, errStart := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
			end, errEnd := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
			if errStart == nil && errEnd == nil && start >= 0 && end >= start {
				rangeLen, hasRangeLen = end-start+1, true
			}
		}
	}
	return rangeLen, hasRangeLen, total, hasTotal
}

// parseContentRangeTotal extracts the total size from a Content-Range header
// such as "bytes 0-9/100" or "bytes */100".
func parseContentRangeTotal(header string) (int64, bool) {
	_, _, total, hasTotal := parseContentRange(header)
	return total, hasTotal
}
