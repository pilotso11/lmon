// Package objstoretest provides a fake S3 server for tests.
package objstoretest

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lmon/objstore"
)

const (
	Bucket    = "bucket"
	Prefix    = "lmon/"
	AccessKey = "AKIDTEST"
)

// Server stores objects in memory. It supports GET, and PUT with If-Match and
// If-None-Match: *, the way S3 and R2 do. ETags are quoted MD5 sums.
type Server struct {
	*httptest.Server
	mu        sync.Mutex
	objects   map[string][]byte // by "bucket/prefix/key"
	fail      int
	failOnly  string // method that fails; "" means all
	conflicts int
	delay     time.Duration
	requests  int
	// While putFail is set, putsLeft PUTs are handled normally and later
	// PUTs return putFail.
	putsLeft int
	putFail  int
	// create, if set, is written just before the createAt-th PUT from now.
	createAt   int
	createKey  string
	createData []byte
}

func New(t testing.TB) *Server {
	s := &Server{objects: map[string][]byte{}}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// Client returns a client for the fake's bucket and prefix.
func (s *Server) Client() *objstore.Client {
	c, err := objstore.New(s.URL+"/"+Bucket+"/"+Prefix, AccessKey, "secret", "")
	if err != nil {
		panic(err)
	}
	return c
}

// Fail makes every request return code. 0 turns failing off.
func (s *Server) Fail(code int) { s.FailMethod("", code) }

// FailMethod makes requests with method ("" for any) return code.
func (s *Server) FailMethod(method string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail, s.failOnly = code, method
}

// Delay makes every request wait d before it is handled, like a slow store.
func (s *Server) Delay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = d
}

// Requests returns how many requests have arrived, including ones still in
// their delay.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// FailPutsAfter lets the next n PUTs through and makes every later PUT
// return code; n 0 fails every PUT. A code of 0 turns it off.
func (s *Server) FailPutsAfter(n, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putsLeft, s.putFail = n, code
}

// CreateBeforePut writes data at key just before the n-th PUT from now is
// handled, as another instance writing between this one's requests.
func (s *Server) CreateBeforePut(n int, key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.createAt, s.createKey, s.createData = n, Bucket+"/"+Prefix+key, data
}

// ConflictNext makes the next n PUTs return 412 as if another writer won.
func (s *Server) ConflictNext(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conflicts = n
}

// Object returns the object at key under the client prefix.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[Bucket+"/"+Prefix+key]
	return data, ok
}

// SetObject writes an object as another instance would.
func (s *Server) SetObject(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[Bucket+"/"+Prefix+key] = data
}

// DeleteObject removes an object, as an operator might.
func (s *Server) DeleteObject(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, Bucket+"/"+Prefix+key)
}

func ETag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>fake</Message></Error>`, code)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	delay := s.delay
	s.mu.Unlock()
	time.Sleep(delay)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != 0 && (s.failOnly == "" || s.failOnly == r.Method) {
		writeError(w, s.fail, "InternalError")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+AccessKey+"/") {
		writeError(w, http.StatusForbidden, "AccessDenied")
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	switch r.Method {
	case http.MethodGet:
		s.get(w, key)
	case http.MethodPut:
		s.put(w, r, key)
	default:
		writeError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

// get serves a GET. The caller holds s.mu.
func (s *Server) get(w http.ResponseWriter, key string) {
	cur, exists := s.objects[key]
	if !exists {
		writeError(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("ETag", ETag(cur))
	_, _ = w.Write(cur)
}

// put serves a PUT, after the switches that act on PUTs. The caller holds s.mu.
func (s *Server) put(w http.ResponseWriter, r *http.Request, key string) {
	if s.createAt > 0 {
		if s.createAt--; s.createAt == 0 {
			s.objects[s.createKey] = s.createData
		}
	}
	if s.putFail != 0 {
		if s.putsLeft == 0 {
			writeError(w, s.putFail, "InternalError")
			return
		}
		s.putsLeft--
	}
	body, _ := io.ReadAll(r.Body)
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		writeError(w, http.StatusBadRequest, "XAmzContentSHA256Mismatch")
		return
	}
	if s.conflicts > 0 {
		s.conflicts--
		writeError(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}
	if status, code := s.precondition(r, key); status != 0 {
		writeError(w, status, code)
		return
	}
	s.objects[key] = body
	w.Header().Set("ETag", ETag(body))
}

// precondition checks If-None-Match: * and If-Match against the object at
// key, as S3 does. It returns 0 when the PUT may go ahead.
func (s *Server) precondition(r *http.Request, key string) (int, string) {
	cur, exists := s.objects[key]
	if r.Header.Get("If-None-Match") == "*" && exists {
		return http.StatusPreconditionFailed, "PreconditionFailed"
	}
	m := r.Header.Get("If-Match")
	switch {
	case m == "":
		return 0, ""
	case !exists:
		return http.StatusNotFound, "NoSuchKey"
	case m != ETag(cur):
		return http.StatusPreconditionFailed, "PreconditionFailed"
	}
	return 0, ""
}
