package httpreaderat_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/snabb/httpreaderat"
	"github.com/stretchr/testify/suite"
)

type readerAtFixture struct {
	suite.Suite
	server *httptest.Server
}

func (ra *readerAtFixture) AfterTest(suiteName, testName string) {
	if ra.server != nil {
		ra.server.Close()
	}
}

func (ra *readerAtFixture) reader() (*httpreaderat.HTTPReaderAt, error) {
	req, err := http.NewRequest("GET", ra.server.URL+"/file.zip", nil)
	ra.Nil(err)
	return httpreaderat.New(nil, req, nil)
}

func TestReaderAtFixture(t *testing.T) {
	suite.Run(t, new(readerAtFixture))
}

func (ra *readerAtFixture) TestRangeNotSupported() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ra.Equal(r.Method, "GET")
		ra.Equal(r.URL.String(), "/file.zip")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"content":{"data": [1,2,3]}}`))
	}))

	reader, err := ra.reader()
	ra.EqualError(err, "server does not support range requests")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestNonGetRequestMethod() {
	req, err := http.NewRequest("POST", "http://not-valid.url/file.zip", nil)
	ra.Nil(err)
	reader, err := httpreaderat.New(nil, req, nil)
	ra.EqualError(err, "invalid HTTP method")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestNilRequest() {
	reader, err := httpreaderat.New(nil, nil, nil)
	ra.EqualError(err, "nil HTTP request")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestRequestWithNilHeaders() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("a"))
	}))

	req, err := http.NewRequest(http.MethodGet, ra.server.URL, nil)
	ra.NoError(err)
	req.Header = nil

	reader, err := httpreaderat.New(nil, req, nil)
	ra.NoError(err)
	ra.Equal(int64(1), reader.Size())
}

func (ra *readerAtFixture) TestEmptyFile() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ra.Equal("bytes=0-0", r.Header.Get("Range"))
		w.Header().Set("Content-Range", "bytes */0")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))

	reader, err := ra.reader()
	ra.NoError(err)
	ra.Equal(int64(0), reader.Size())

	n, err := reader.ReadAt(make([]byte, 1), 0)
	ra.Equal(0, n)
	ra.ErrorIs(err, io.EOF)
}

func (ra *readerAtFixture) TestRangeSupportInitial() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rnge := r.Header.Get("Range")
		ra.Equal(rnge, "bytes=0-0")
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
		w.Header().Set("Content-Range", fmt.Sprintf(" bytes 0-0/%d", 1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte{17})
	}))

	reader, err := ra.reader()
	ra.Nil(err)
	ra.NotNil(reader)
	ra.Equal("application/zip", reader.ContentType())
	ra.Equal("Wed, 21 Oct 2015 07:28:00 GMT", reader.LastModified())
	ra.Equal(int64(1), reader.Size())
}

func (ra *readerAtFixture) TestRangeSupportInitialEmptyResponse() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rnge := r.Header.Get("Range")
		ra.Equal(rnge, "bytes=0-0")
		w.Header().Set("Content-Range", fmt.Sprintf(" bytes 0-0/%d", 1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte{})
	}))

	reader, err := ra.reader()
	ra.EqualError(err, "content-length mismatch in http response")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestRangeSupportInitialTooMuchResponse() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rnge := r.Header.Get("Range")
		ra.Equal(rnge, "bytes=0-0")
		w.Header().Set("Content-Range", fmt.Sprintf(" bytes 0-0/%d", 1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte{17, 18, 19}) // should be 1
	}))

	reader, err := ra.reader()
	ra.EqualError(err, "content-length mismatch in http response")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestChunkedPartialResponse() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		w.Write([]byte{17})
	}))

	reader, err := ra.reader()
	ra.NoError(err)
	ra.Equal(int64(1), reader.Size())
}

func (ra *readerAtFixture) TestShortResponseReturnsPartialCount() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=0-0":
			w.Header().Set("Content-Range", "bytes 0-0/3")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("a"))
		case "bytes=1-2":
			w.Header().Set("Content-Range", "bytes 1-2/3")
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("b"))
		default:
			ra.FailNow("unexpected range", r.Header.Get("Range"))
		}
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	buf := make([]byte, 2)
	n, err := reader.ReadAt(buf, 1)
	ra.Equal(1, n)
	ra.ErrorIs(err, io.ErrUnexpectedEOF)
	ra.Equal("b", string(buf[:n]))
}

func (ra *readerAtFixture) TestFile() {
	ra.server = httptest.NewServer(http.FileServer(http.Dir("./fixtures")))

	reader, err := ra.reader()
	ra.Nil(err)
	ra.NotNil(reader)

	zfile, err := zip.NewReader(reader, reader.Size())
	ra.NoError(err)
	ra.Len(zfile.File, 4)

	txtfile, err := zfile.Open("test2")
	ra.NoError(err)
	defer txtfile.Close()

	content, err := io.ReadAll(txtfile)
	ra.NoError(err)

	ra.Equal(http.DetectContentType(content), "text/plain; charset=utf-8")
}

func (ra *readerAtFixture) TestParallelFiles() {
	ra.server = httptest.NewServer(http.FileServer(http.Dir("./fixtures")))

	reader, err := ra.reader()
	ra.Nil(err)
	ra.NotNil(reader)

	zfile, err := zip.NewReader(reader, reader.Size())
	ra.NoError(err)
	ra.Len(zfile.File, 4)

	var wg sync.WaitGroup

	testread := func(f *zip.File) {
		defer wg.Done()
		file, err := f.Open()
		ra.NoError(err)
		defer file.Close()

		content, err := io.ReadAll(file)
		ra.NoError(err)
		ra.NotEmpty(content, "name", f.Name)
	}

	for _, f := range zfile.File {
		wg.Add(1)
		go testread(f)
	}

	wg.Wait()

}

func (ra *readerAtFixture) TestReadAtEOFClamp() {
	content := []byte("hello")
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=0-0":
			w.Header().Set("Content-Range", "bytes 0-0/5")
			w.WriteHeader(http.StatusPartialContent)
			w.Write(content[:1])
		case "bytes=3-4":
			w.Header().Set("Content-Range", "bytes 3-4/5")
			w.WriteHeader(http.StatusPartialContent)
			w.Write(content[3:])
		default:
			ra.FailNow("unexpected range", r.Header.Get("Range"))
		}
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	buf := make([]byte, 4)
	n, err := reader.ReadAt(buf, 3)
	ra.Equal(2, n)
	ra.ErrorIs(err, io.EOF)
	ra.Equal("lo", string(buf[:n]))
}

func (ra *readerAtFixture) TestReadAtPastEOF() {
	content := []byte("hello")
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ra.Equal("bytes=0-0", r.Header.Get("Range"))
		w.Header().Set("Content-Range", "bytes 0-0/5")
		w.WriteHeader(http.StatusPartialContent)
		w.Write(content[:1])
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	n, err := reader.ReadAt(make([]byte, 1), int64(len(content)))
	ra.Equal(0, n)
	ra.ErrorIs(err, io.EOF)
}

func (ra *readerAtFixture) TestReadAtRejectsInvalidOffsets() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ra.Equal("bytes=0-0", r.Header.Get("Range"))
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("a"))
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	n, err := reader.ReadAt(make([]byte, 1), -1)
	ra.Equal(0, n)
	ra.EqualError(err, "negative offset")

	n, err = reader.ReadAt(make([]byte, 2), math.MaxInt64)
	ra.Equal(0, n)
	ra.EqualError(err, "requested range overflows int64")
}

func (ra *readerAtFixture) TestValidationFailure() {
	etag := `"v1"`
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=0-0":
			w.Header().Set("Content-Range", "bytes 0-0/5")
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("h"))
		case "bytes=1-1":
			w.Header().Set("Content-Range", "bytes 1-1/5")
			w.Header().Set("ETag", `"v2"`)
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("e"))
		default:
			ra.FailNow("unexpected range", r.Header.Get("Range"))
		}
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	n, err := reader.ReadAt(make([]byte, 1), 1)
	ra.Equal(0, n)
	ra.ErrorIs(err, httpreaderat.ErrValidationFailed)
}

func (ra *readerAtFixture) TestMissingContentRange() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("h"))
	}))

	reader, err := ra.reader()
	ra.EqualError(err, "no content-range header in partial response")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestMalformedContentRange() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "banana")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("h"))
	}))

	reader, err := ra.reader()
	ra.EqualError(err, "http request: unsupported unit")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestDifferentRangeThanRequested() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 1-1/5")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("h"))
	}))

	reader, err := ra.reader()
	ra.EqualError(err, "received different range than requested (req=0-0, resp=1-1)")
	ra.Nil(reader)
}

func (ra *readerAtFixture) TestHTTPRequestFailure() {
	req, err := http.NewRequest("GET", "http://127.0.0.1:1/file.zip", nil)
	ra.NoError(err)

	reader, err := httpreaderat.New(&http.Client{}, req, nil)
	ra.Nil(reader)
	ra.Error(err)
}

func (ra *readerAtFixture) TestServerStopsSupportingRangeRequests() {
	requests := 0
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.Header().Set("Content-Range", "bytes 0-0/5")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("h"))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("hello"))
	}))

	req, err := http.NewRequest("GET", ra.server.URL+"/file.zip", nil)
	ra.NoError(err)

	reader, err := httpreaderat.New(nil, req, httpreaderat.NewStoreMemory())
	ra.NoError(err)

	n, err := reader.ReadAt(make([]byte, 1), 1)
	ra.Equal(0, n)
	ra.EqualError(err, "server suddenly stopped supporting range requests")
}

func (ra *readerAtFixture) TestFallbackStoreWhenRangeNotSupported() {
	content := []byte("hello")
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
		w.WriteHeader(http.StatusOK)
		w.Write(content)
	}))

	req, err := http.NewRequest("GET", ra.server.URL+"/file.zip", nil)
	ra.NoError(err)

	reader, err := httpreaderat.New(nil, req, httpreaderat.NewStoreMemory())
	ra.NoError(err)
	ra.Equal("text/plain", reader.ContentType())
	ra.Equal("Wed, 21 Oct 2015 07:28:00 GMT", reader.LastModified())
	ra.Equal(int64(len(content)), reader.Size())

	buf := make([]byte, len(content))
	n, err := reader.ReadAt(buf, 0)
	ra.NoError(err)
	ra.Equal(len(content), n)
	ra.Equal(content, buf)
}

// serveCapped serves content in ranges of at most limit bytes. The total size
// is reported as size, which can be "*".
func serveCapped(content []byte, limit int, size string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var first, last int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if first >= len(content) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		last = min(last, first+limit-1, len(content)-1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", first, last, size))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(content[first : last+1])
	}
}

func (ra *readerAtFixture) TestShortRangeIsContinued() {
	content := []byte("hello world")
	ra.server = httptest.NewServer(serveCapped(content, 3, "11"))

	reader, err := ra.reader()
	ra.NoError(err)

	got, err := io.ReadAll(io.NewSectionReader(reader, 0, reader.Size()))
	ra.NoError(err)
	ra.Equal(content, got)

	buf := make([]byte, 10)
	n, err := reader.ReadAt(buf, 4)
	ra.ErrorIs(err, io.EOF)
	ra.Equal("o world", string(buf[:n]))
}

func (ra *readerAtFixture) TestUnknownSize() {
	content := []byte("hello world")
	ra.server = httptest.NewServer(serveCapped(content, 100, "*"))

	reader, err := ra.reader()
	ra.NoError(err)
	ra.Equal(int64(-1), reader.Size())

	buf := make([]byte, 5)
	n, err := reader.ReadAt(buf, 6)
	ra.NoError(err)
	ra.Equal("world", string(buf[:n]))

	n, err = reader.ReadAt(buf, 8)
	ra.ErrorIs(err, io.EOF)
	ra.Equal("rld", string(buf[:n]))

	n, err = reader.ReadAt(buf, 11)
	ra.Equal(0, n)
	ra.ErrorIs(err, io.EOF)
}

func (ra *readerAtFixture) TestEmptyFileStatusOK() {
	// http.ServeContent ignores the Range header if the file is empty.
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file.zip", time.Time{}, bytes.NewReader(nil))
	}))
	ra.checkEmptyFile(nil)
	ra.checkEmptyFile(httpreaderat.NewStoreMemory())
}

func (ra *readerAtFixture) TestEmptyFileChunkedFallback() {
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
	}))
	ra.checkEmptyFile(httpreaderat.NewStoreMemory())
}

func (ra *readerAtFixture) checkEmptyFile(bs httpreaderat.Store) {
	req, err := http.NewRequest("GET", ra.server.URL, nil)
	ra.NoError(err)
	reader, err := httpreaderat.New(nil, req, bs)
	ra.Require().NoError(err)
	ra.Equal(int64(0), reader.Size())

	n, err := reader.ReadAt(make([]byte, 1), 0)
	ra.Equal(0, n)
	ra.ErrorIs(err, io.EOF)
}

func (ra *readerAtFixture) TestReadAtContext() {
	content := []byte("hello")
	ra.server = httptest.NewServer(serveCapped(content, 100, "5"))

	reader, err := ra.reader()
	ra.NoError(err)

	ctx, cancel := context.WithCancel(context.Background())
	buf := make([]byte, 5)
	n, err := reader.ReadAtContext(ctx, buf, 0)
	ra.NoError(err)
	ra.Equal(content, buf[:n])

	cancel()
	n, err = reader.ReadAtContext(ctx, buf, 0)
	ra.Equal(0, n)
	ra.ErrorIs(err, context.Canceled)

	_, err = reader.ReadAt(buf, 0)
	ra.NoError(err)
}

func (ra *readerAtFixture) TestSizeReportedInSomeResponses() {
	content := []byte("hello")
	for _, sizes := range [][2]string{{"*", "5"}, {"5", "*"}} {
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			size := sizes[min(requests, 1)]
			requests++
			serveCapped(content, 100, size)(w, r)
		}))
		req, err := http.NewRequest("GET", srv.URL, nil)
		ra.NoError(err)
		reader, err := httpreaderat.New(nil, req, nil)
		ra.Require().NoError(err)

		buf := make([]byte, len(content))
		n, err := reader.ReadAt(buf, 0)
		ra.NoError(err)
		ra.Equal(content, buf[:n])
		srv.Close()
	}
}

func (ra *readerAtFixture) TestSizeChange() {
	content := []byte("hello")
	size := "5"
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveCapped(content, 100, size)(w, r)
		size = "6"
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	n, err := reader.ReadAt(make([]byte, 1), 0)
	ra.Equal(0, n)
	ra.ErrorIs(err, httpreaderat.ErrValidationFailed)
}

func (ra *readerAtFixture) TestAcceptEncoding() {
	var got []string
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values("Accept-Encoding")
		serveCapped([]byte("hello"), 100, "5")(w, r)
	}))

	_, err := ra.reader()
	ra.NoError(err)
	ra.Equal([]string{"identity"}, got)

	req, err := http.NewRequest("GET", ra.server.URL, nil)
	ra.NoError(err)
	req.Header.Set("Accept-Encoding", "gzip")
	_, err = httpreaderat.New(nil, req, nil)
	ra.NoError(err)
	ra.Equal([]string{"gzip"}, got)
	ra.Equal([]string{"gzip"}, req.Header.Values("Accept-Encoding"))
}

func (ra *readerAtFixture) TestContentEncodingChange() {
	requests := 0
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests > 1 {
			w.Header().Set("Content-Encoding", "gzip")
		}
		serveCapped([]byte("hello"), 100, "5")(w, r)
	}))

	reader, err := ra.reader()
	ra.NoError(err)

	n, err := reader.ReadAt(make([]byte, 1), 0)
	ra.Equal(0, n)
	ra.ErrorIs(err, httpreaderat.ErrValidationFailed)
}

func (ra *readerAtFixture) TestRangeNotSatisfiable() {
	const statusErr = "http request error: 416 Requested Range Not Satisfiable"
	tests := []struct {
		size         string // in the initial response
		contentRange string // in the 416 response to a read at offset 10
		wantErr      string
	}{
		{"*", "", io.EOF.Error()},
		{"*", "bytes */10", io.EOF.Error()},
		{"*", "bytes */11", statusErr},
		{"1000", "", statusErr},
		{"1000", "bytes */1000", statusErr},
		{"1000", "bytes */5", httpreaderat.ErrValidationFailed.Error()},
		{"1000", "bytes 0-4/5", statusErr},
	}
	for _, tt := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") == "bytes=0-0" {
				serveCapped([]byte("a"), 1, tt.size)(w, r)
				return
			}
			if tt.contentRange != "" {
				w.Header().Set("Content-Range", tt.contentRange)
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}))
		req, err := http.NewRequest("GET", srv.URL, nil)
		ra.NoError(err)
		reader, err := httpreaderat.New(nil, req, nil)
		ra.Require().NoError(err)

		n, err := reader.ReadAt(make([]byte, 5), 10)
		ra.Equal(0, n)
		ra.EqualError(err, tt.wantErr, "size %s, %q", tt.size, tt.contentRange)
		srv.Close()
	}
}

func (ra *readerAtFixture) TestSizeLearnedDuringRead() {
	content := []byte("hello")
	var sizes, ranges []string
	ra.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size := sizes[min(len(ranges), len(sizes)-1)]
		ranges = append(ranges, r.Header.Get("Range"))
		serveCapped(content, 3, size)(w, r)
	}))

	sizes = []string{"*", "5"}
	reader, err := ra.reader()
	ra.NoError(err)
	buf := make([]byte, 8)
	n, err := reader.ReadAt(buf, 0)
	ra.ErrorIs(err, io.EOF)
	ra.Equal(content, buf[:n])
	ra.Equal([]string{"bytes=0-0", "bytes=0-7", "bytes=3-4"}, ranges)
	ra.Equal(int64(-1), reader.Size())

	sizes, ranges = []string{"*", "5", "6"}, nil
	reader, err = ra.reader()
	ra.NoError(err)
	n, err = reader.ReadAt(buf, 0)
	ra.ErrorIs(err, httpreaderat.ErrValidationFailed)
	ra.Equal(3, n)
}
