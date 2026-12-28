// Package httpreaderat implements io.ReaderAt that makes HTTP Range Requests.
//
// It can be used for example with "archive/zip" package in Go standard
// library. Together they can be used to access remote (HTTP accessible)
// ZIP archives without needing to download the whole archive file.
//
// HTTP Range Requests (see RFC 9110) are used to retrieve the requested
// byte range.
package httpreaderat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/snabb/httpreaderat/pkg/contentrange"
)

// HTTPReaderAt is io.ReaderAt implementation that makes HTTP Range Requests.
// New instances must be created with the New() function.
// It is safe for concurrent use.
type HTTPReaderAt struct {
	client *http.Client
	req    *http.Request
	meta   meta

	bs    Store
	usebs bool
}

var _ io.ReaderAt = (*HTTPReaderAt)(nil)

// ErrValidationFailed error is returned if the file changed under
// our feet.
var ErrValidationFailed = errors.New("validation failed")

// ErrNoRange error is returned if the server does not support range
// requests and there is no Store defined for buffering the file.
var ErrNoRange = errors.New("server does not support range requests")

// New creates a new HTTPReaderAt. If nil is passed as http.Client, then
// http.DefaultClient is used. The supplied http.Request is used as a
// prototype for requests. It is copied before making the actual request.
// It is an error to specify any other HTTP method than "GET".
//
// The request should not contain conditional headers such as
// If-Modified-Since or If-Range, because they can cause the server to not
// return the requested range. "Accept-Encoding: identity" is sent unless the
// request already has an Accept-Encoding header. If the server applies a
// content coding, the size and offsets refer to the encoded data, which is
// returned as is.
//
// A Store can be supplied to enable fallback mechanism in case
// the server does not support HTTP Range Requests. The caller is responsible
// for closing the Store, also when New returns an error.
func New(client *http.Client, req *http.Request, bs Store) (ra *HTTPReaderAt, err error) {
	if req == nil {
		return nil, errors.New("nil HTTP request")
	}
	if client == nil {
		client = http.DefaultClient
	}
	if req.Method != "GET" {
		return nil, errors.New("invalid HTTP method")
	}
	ra = &HTTPReaderAt{
		client: client,
		req:    req,
		bs:     bs,
	}
	if err = ra.initialize(); err != nil {
		return nil, err
	}
	return ra, nil
}

// ContentType returns "Content-Type" header contents.
func (ra *HTTPReaderAt) ContentType() string {
	return ra.meta.contentType
}

// LastModified returns "Last-Modified" header contents.
func (ra *HTTPReaderAt) LastModified() string {
	return ra.meta.lastModified
}

// Size returns the size of the file, or -1 if the server supports range
// requests but does not report the total size.
func (ra *HTTPReaderAt) Size() int64 {
	return ra.meta.size
}

// ReadAt reads len(p) bytes from the remote file starting at byte offset
// off. It returns the number of bytes read and the error, if any. ReadAt
// always returns a non-nil error when n < len(p). At end of file, that
// error is io.EOF. If a response ends prematurely, it is
// io.ErrUnexpectedEOF. It is safe for concurrent use.
//
// If the server returns a shorter range than requested, additional requests
// are made to retrieve the rest.
//
// It tries to notice if the file changes by comparing the size as well as
// Last-Modified, ETag and Content-Encoding headers of each response to those
// received in New. A size first reported during a ReadAt call is used for the
// rest of that call. In case any change is detected, ErrValidationFailed is
// returned. This is reliable only if the server provides a strong ETag.
// Otherwise a change may go unnoticed, and the returned data may then be a mix
// of the old and the new contents.
func (ra *HTTPReaderAt) ReadAt(p []byte, off int64) (n int, err error) {
	return ra.ReadAtContext(ra.req.Context(), p, off)
}

// ReadAtContext is like ReadAt but uses ctx for the HTTP requests instead of
// the context of the http.Request passed to New. ctx has no effect when
// reading from the fallback Store.
func (ra *HTTPReaderAt) ReadAtContext(ctx context.Context, p []byte, off int64) (n int, err error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if ra.usebs {
		return ra.bs.ReadAt(p, off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off > math.MaxInt64-int64(len(p))+1 {
		return 0, errors.New("requested range overflows int64")
	}

	// Servers may return only a part of the requested range (RFC 9110,
	// section 15.3.7). Every successful readRange returns at least one byte.
	m := ra.meta
	for n < len(p) {
		pos := off + int64(n)
		chunk := p[n:]
		if m.size != -1 {
			if pos >= m.size {
				return n, io.EOF
			}
			// Clamp down the requested range because some servers return
			// "416 Range Not Satisfiable" if trying to read past the end of the file.
			chunk = chunk[:min(int64(len(chunk)), m.size-pos)]
		}
		nn, err := ra.readRange(ctx, chunk, pos, &m)
		n += nn
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// initialize makes a 1 byte range request to find out if the server supports
// them and stores the file metadata. If ranges are not supported, the file is
// buffered to the Store. It is not safe for concurrent use.
func (ra *HTTPReaderAt) initialize() error {
	resp, err := ra.get(ra.req.Context(), 0, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	ra.meta = getMeta(resp)

	switch resp.StatusCode {
	case http.StatusPartialContent:
		_, err = readPartial(resp, make([]byte, 1), 0)
		return err

	case http.StatusRequestedRangeNotSatisfiable:
		if ra.meta.size == 0 {
			return nil
		}
		return statusError(resp)

	case http.StatusOK:
		// No range of an empty file is satisfiable, so some servers ignore
		// the Range header for them even if they support range requests.
		if resp.ContentLength == 0 {
			return nil
		}
		if ra.bs == nil {
			return ErrNoRange
		}
		ra.meta.size, err = ra.bs.ReadFrom(resp.Body)
		if err != nil {
			return err
		}
		ra.usebs = true
		return nil

	default:
		return statusError(resp)
	}
}

// readRange makes a single range request for len(p) bytes at off. The server
// may return fewer bytes, in which case n < len(p) with a nil error.
//
// The response is validated against m, which is local to a ReadAt call. If
// m.size is unknown, it is set when the response reports it.
func (ra *HTTPReaderAt) readRange(ctx context.Context, p []byte, off int64, m *meta) (n int, err error) {
	resp, err := ra.get(ctx, off, off+int64(len(p))-1)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	got := getMeta(resp)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusRequestedRangeNotSatisfiable:
		if m.size != -1 {
			if got.size != -1 && got.size != m.size {
				return 0, ErrValidationFailed
			}
			return 0, statusError(resp)
		}
		// When the size is not known, this is the only indication of having
		// reached the end of the file. The server may also reject a range
		// which is within the file.
		if got.size > off {
			return 0, statusError(resp)
		}
		return 0, io.EOF
	default:
		return 0, statusError(resp)
	}

	if m.changed(got) {
		return 0, ErrValidationFailed
	}
	if m.size == -1 {
		m.size = got.size
	}
	if resp.StatusCode == http.StatusOK {
		if ra.bs == nil {
			return 0, ErrNoRange
		}
		return 0, errors.New("server suddenly stopped supporting range requests")
	}
	return readPartial(resp, p, off)
}

// readPartial reads the body of a 206 response to a request for len(p) bytes
// at off.
func readPartial(resp *http.Response, p []byte, off int64) (n int, err error) {
	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		return 0, errors.New("no content-range header in partial response")
	}
	first, last, _, err := contentrange.Parse(contentRange)
	if err != nil {
		return 0, fmt.Errorf("http request: %w", err)
	}
	reqLast := off + int64(len(p)) - 1
	if first != off || last > reqLast {
		return 0, fmt.Errorf(
			"received different range than requested (req=%d-%d, resp=%d-%d)",
			off, reqLast, first, last)
	}
	length := last - first + 1
	if resp.ContentLength != -1 && resp.ContentLength != length {
		return 0, errors.New("content-length mismatch in http response")
	}

	n, err = io.ReadFull(resp.Body, p[:length])
	if err == io.EOF {
		// io.EOF would falsely indicate the end of the file.
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (ra *HTTPReaderAt) get(ctx context.Context, first, last int64) (*http.Response, error) {
	req := ra.copyReq(ctx)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", first, last))

	resp, err := ra.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	return resp, nil
}

func statusError(resp *http.Response) error {
	return fmt.Errorf("http request error: %s", resp.Status)
}

func (ra *HTTPReaderAt) copyReq(ctx context.Context) *http.Request {
	out := ra.req.Clone(ctx)
	out.Body = nil
	out.GetBody = nil
	out.ContentLength = 0
	if out.Header == nil {
		out.Header = make(http.Header)
	}
	// Without the header any content coding is acceptable (RFC 9110, section
	// 12.5.3) and ranges would refer to the encoded data.
	if len(out.Header.Values("Accept-Encoding")) == 0 {
		out.Header.Set("Accept-Encoding", "identity")
	}
	return out
}

type meta struct {
	size            int64 // -1 if unknown
	lastModified    string
	etag            string
	contentType     string
	contentEncoding string
}

// changed reports whether m and other are known to describe different versions
// of the file.
func (m meta) changed(other meta) bool {
	// The server may report the total size in only some of the responses.
	sizeChanged := m.size != -1 && other.size != -1 && m.size != other.size

	return sizeChanged ||
		m.lastModified != other.lastModified ||
		m.etag != other.etag ||
		m.contentEncoding != other.contentEncoding
}

func getMeta(resp *http.Response) (meta meta) {
	meta.lastModified = resp.Header.Get("Last-Modified")
	meta.etag = resp.Header.Get("ETag")
	meta.contentType = resp.Header.Get("Content-Type")
	// Content codings are case-insensitive and may be on several header lines.
	meta.contentEncoding = strings.ToLower(
		strings.Join(resp.Header.Values("Content-Encoding"), ", "))
	meta.size = -1

	switch resp.StatusCode {
	case http.StatusOK:
		meta.size = resp.ContentLength
	case http.StatusPartialContent:
		_, _, meta.size, _ = contentrange.Parse(resp.Header.Get("Content-Range"))
	case http.StatusRequestedRangeNotSatisfiable:
		// Only the unsatisfied form ("bytes */1234") is valid in a 416 response.
		first, _, size, _ := contentrange.Parse(resp.Header.Get("Content-Range"))
		if first == -1 {
			meta.size = size
		}
	}
	return meta
}
