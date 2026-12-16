package objstoretest

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/objstore"
)

func TestFake_GetAndConditionalPut(t *testing.T) {
	s := New(t)
	c := s.Client()
	ctx := t.Context()

	_, _, err := c.Get(ctx, "k")
	assert.ErrorIs(t, err, objstore.ErrNotFound)

	v1, err := c.Put(ctx, "k", []byte("one"), "")
	require.NoError(t, err)
	assert.Equal(t, ETag([]byte("one")), v1)
	_, err = c.Put(ctx, "k", []byte("again"), "")
	assert.ErrorIs(t, err, objstore.ErrConflict, "create-only on an existing object")

	_, err = c.Put(ctx, "k", []byte("x"), `"stale"`)
	assert.ErrorIs(t, err, objstore.ErrConflict, "If-Match mismatch")
	v2, err := c.Put(ctx, "k", []byte("two"), v1)
	require.NoError(t, err, "If-Match match")
	assert.NotEqual(t, v1, v2, "the ETag changes with the content")

	data, version, err := c.Get(ctx, "k")
	require.NoError(t, err)
	assert.Equal(t, "two", string(data))
	assert.Equal(t, v2, version)

	stored, ok := s.Object("k")
	assert.True(t, ok)
	assert.Equal(t, "two", string(stored))
}

func TestFake_SetAndDeleteObject(t *testing.T) {
	s := New(t)
	c := s.Client()
	s.SetObject("k", []byte("set"))
	data, version, err := c.Get(t.Context(), "k")
	require.NoError(t, err)
	assert.Equal(t, "set", string(data))

	s.DeleteObject("k")
	_, ok := s.Object("k")
	assert.False(t, ok)
	_, err = c.Put(t.Context(), "k", []byte("x"), version)
	assert.ErrorIs(t, err, objstore.ErrConflict, "If-Match on a deleted object is 404 NoSuchKey")
}

func TestFake_Switches(t *testing.T) {
	s := New(t)
	c := s.Client()
	ctx := t.Context()

	s.Fail(http.StatusServiceUnavailable)
	_, _, err := c.Get(ctx, "k")
	assert.ErrorContains(t, err, "503")
	_, err = c.Put(ctx, "k", []byte("x"), "")
	assert.ErrorContains(t, err, "InternalError")

	s.FailMethod(http.MethodGet, http.StatusInternalServerError)
	_, err = c.Put(ctx, "k", []byte("x"), "")
	require.NoError(t, err, "only GETs fail")
	_, _, err = c.Get(ctx, "k")
	assert.ErrorContains(t, err, "500")
	s.Fail(0)

	s.ConflictNext(2)
	_, err = c.Put(ctx, "other", []byte("x"), "")
	assert.ErrorIs(t, err, objstore.ErrConflict)
	_, err = c.Put(ctx, "other", []byte("x"), "")
	assert.ErrorIs(t, err, objstore.ErrConflict)
	_, err = c.Put(ctx, "other", []byte("x"), "")
	assert.NoError(t, err, "conflicts used up")

	before := s.Requests()
	s.Delay(50 * time.Millisecond)
	start := time.Now()
	_, _, err = c.Get(ctx, "other")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.Equal(t, before+1, s.Requests())
}

func TestFake_RejectsBadRequests(t *testing.T) {
	s := New(t)
	url := s.URL + "/" + Bucket + "/" + Prefix + "k"
	auth := "AWS4-HMAC-SHA256 Credential=" + AccessKey + "/x"
	cases := []struct {
		name, method, authorization, sha string
		want                             int
	}{
		{"unsigned", http.MethodGet, "", "", http.StatusForbidden},
		{"wrong key", http.MethodGet, "AWS4-HMAC-SHA256 Credential=other/x", "", http.StatusForbidden},
		{"body hash mismatch", http.MethodPut, auth, "deadbeef", http.StatusBadRequest},
		{"unsupported method", http.MethodDelete, auth, "", http.StatusMethodNotAllowed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), c.method, url, strings.NewReader("body"))
			require.NoError(t, err)
			if c.authorization != "" {
				req.Header.Set("Authorization", c.authorization)
			}
			if c.sha != "" {
				req.Header.Set("X-Amz-Content-Sha256", c.sha)
			}
			res, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			assert.Equal(t, c.want, res.StatusCode)
		})
	}
}

func TestFake_FailPutsAfter(t *testing.T) {
	s := New(t)
	c := s.Client()
	s.FailPutsAfter(1, http.StatusInternalServerError)
	_, err := c.Put(t.Context(), "a", []byte("x"), "")
	require.NoError(t, err, "the first PUT goes through")
	_, err = c.Put(t.Context(), "b", []byte("x"), "")
	assert.ErrorContains(t, err, "500")
	_, _, err = c.Get(t.Context(), "a")
	assert.NoError(t, err, "GETs are not affected")
	s.FailPutsAfter(0, 0)
	_, err = c.Put(t.Context(), "b", []byte("x"), "")
	assert.NoError(t, err)
}

func TestFake_CreateBeforePut(t *testing.T) {
	s := New(t)
	c := s.Client()
	s.CreateBeforePut(2, "k", []byte("theirs"))
	_, err := c.Put(t.Context(), "other", []byte("x"), "")
	require.NoError(t, err, "the first PUT is not affected")
	_, ok := s.Object("k")
	assert.False(t, ok)
	_, err = c.Put(t.Context(), "k", []byte("mine"), "")
	assert.ErrorIs(t, err, objstore.ErrConflict, "the object appeared just before the create")
	data, _ := s.Object("k")
	assert.Equal(t, "theirs", string(data))
}
