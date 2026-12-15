// Package s3test is an in-memory S3 endpoint for tests. It speaks the path-style subset the s3 package uses:
// GetObject with a range, HeadObject, PutObject, and multipart uploads.
package s3test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3api "github.com/aws/aws-sdk-go-v2/service/s3"
)

type Server struct {
	*httptest.Server
	Bucket string

	mu      sync.Mutex
	objects map[string][]byte
	uploads map[string]map[int][]byte // upload id -> part number -> bytes
	nextID  int
	// commits counts the objects made visible per key, by PutObject or CompleteMultipartUpload.
	commits map[string]int
	aborts  int
	// fail, if set, answers a request instead of the fake: it returns a status and an S3 error code, or 0.
	fail func(r *http.Request) (int, string)
}

func NewServer(t *testing.T, bucket string) *Server {
	t.Helper()
	s := &Server{Bucket: bucket, objects: map[string][]byte{}, uploads: map[string]map[int][]byte{}, commits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Client returns an SDK client for this endpoint that does not retry, so injected failures surface at once.
func (s *Server) Client() *s3api.Client {
	return s3api.New(s3api.Options{
		BaseEndpoint: aws.String(s.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
		Retryer:      aws.NopRetryer{},
		HTTPClient:   s.Server.Client(),
	})
}

// Fail makes fn answer every request first. A zero status from fn lets the request through.
func (s *Server) Fail(fn func(r *http.Request) (status int, code string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fn
}

func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	return b, ok
}

func (s *Server) PutObject(key string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = b
}

func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.objects))
}

// Commits returns how many times each key was made visible.
func (s *Server) Commits() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.commits)
}

// Pending returns the multipart uploads neither completed nor aborted.
func (s *Server) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

func (s *Server) Aborts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aborts
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		if status, code := s.fail(r); status != 0 {
			writeError(w, r, status, code)
			return
		}
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != s.Bucket {
		writeError(w, r, http.StatusNotFound, "NoSuchBucket")
		return
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.nextID++
		id := strconv.Itoa(s.nextID)
		s.uploads[id] = map[int][]byte{}
		writeXML(w, struct {
			XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
			Bucket   string
			Key      string
			UploadId string
		}{Bucket: bucket, Key: key, UploadId: id})
	case r.Method == http.MethodPut && q.Has("uploadId"):
		parts, ok := s.uploads[q.Get("uploadId")]
		if !ok {
			writeError(w, r, http.StatusNotFound, "NoSuchUpload")
			return
		}
		n, _ := strconv.Atoi(q.Get("partNumber"))
		parts[n] = readBody(r)
		w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, n))
		if c := r.Header.Get("X-Amz-Checksum-Crc32"); c != "" {
			w.Header().Set("X-Amz-Checksum-Crc32", c)
		}
	case r.Method == http.MethodPost && q.Has("uploadId"):
		id := q.Get("uploadId")
		parts, ok := s.uploads[id]
		if !ok {
			writeError(w, r, http.StatusNotFound, "NoSuchUpload")
			return
		}
		var done struct {
			Part []struct{ PartNumber int } `xml:"Part"`
		}
		if err := xml.Unmarshal(readBody(r), &done); err != nil {
			writeError(w, r, http.StatusBadRequest, "MalformedXML")
			return
		}
		var obj []byte
		for i, p := range done.Part {
			b, ok := parts[p.PartNumber]
			if !ok || p.PartNumber != i+1 {
				writeError(w, r, http.StatusBadRequest, "InvalidPart")
				return
			}
			obj = append(obj, b...)
		}
		delete(s.uploads, id)
		s.objects[key] = obj
		s.commits[key]++
		writeXML(w, struct {
			XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
			Key     string
		}{Key: key})
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(s.uploads, q.Get("uploadId"))
		s.aborts++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		s.objects[key] = readBody(r)
		s.commits[key]++
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		b, ok := s.objects[key]
		if !ok {
			writeError(w, r, http.StatusNotFound, "NoSuchKey")
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	default:
		writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func readBody(r *http.Request) []byte {
	b, _ := io.ReadAll(r.Body)
	return b
}

func writeXML(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/xml")
	b, _ := xml.Marshal(v)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
	}
}
