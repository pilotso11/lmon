package objstore_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/objstore"
	"lmon/objstore/objstoretest"
)

func TestNew(t *testing.T) {
	cases := []struct {
		name, url, region            string
		endpoint, bucket, prefix, rg string
		wantErr                      bool
	}{
		{name: "prefix gets slash", url: "https://acct.r2.example/bk/lmon", endpoint: "https://acct.r2.example", bucket: "bk", prefix: "lmon/", rg: "auto"},
		{name: "prefix kept", url: "https://h/bk/a/b/", region: "eu-west-1", endpoint: "https://h", bucket: "bk", prefix: "a/b/", rg: "eu-west-1"},
		{name: "no prefix", url: "http://h:9000/bk", endpoint: "http://h:9000", bucket: "bk", prefix: "", rg: "auto"},
		{name: "no bucket", url: "https://h/", wantErr: true},
		{name: "bad scheme", url: "ftp://h/bk", wantErr: true},
		{name: "no host", url: "https:///bk", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := objstore.New(c.url, "ak", "sk", c.region)
			if c.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.endpoint, got.Endpoint)
			assert.Equal(t, c.bucket, got.Bucket)
			assert.Equal(t, c.prefix, got.Prefix)
			assert.Equal(t, c.rg, got.Region)
		})
	}
	_, err := objstore.New("https://h/bk/", "", "sk", "")
	assert.ErrorContains(t, err, "AWS_ACCESS_KEY_ID")
}

func TestFromEnv(t *testing.T) {
	t.Setenv("LMON_STATE_S3_URL", "")
	c, ok, err := objstore.FromEnv()
	assert.Nil(t, c)
	assert.False(t, ok)
	assert.NoError(t, err)

	t.Setenv("LMON_STATE_S3_URL", "https://h/bk/p/")
	t.Setenv("AWS_ACCESS_KEY_ID", "ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "sk")
	t.Setenv("AWS_REGION", "")
	c, ok, err = objstore.FromEnv()
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "auto", c.Region)
	assert.Equal(t, "s3://bk/p/", c.String())

	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	_, ok, err = objstore.FromEnv()
	assert.False(t, ok)
	assert.Error(t, err)
}

func TestClient_GetPut(t *testing.T) {
	fake := objstoretest.New(t)
	c := fake.Client()
	ctx := t.Context()

	_, _, err := c.Get(ctx, "a.json")
	assert.ErrorIs(t, err, objstore.ErrNotFound)

	v1, err := c.Put(ctx, "a.json", []byte("one"), "")
	require.NoError(t, err)
	assert.Equal(t, objstoretest.ETag([]byte("one")), v1)

	_, err = c.Put(ctx, "a.json", []byte("again"), "")
	assert.ErrorIs(t, err, objstore.ErrConflict, "create-only fails when the object exists")

	v2, err := c.Put(ctx, "a.json", []byte("two"), v1)
	require.NoError(t, err)

	_, err = c.Put(ctx, "a.json", []byte("stale"), v1)
	assert.ErrorIs(t, err, objstore.ErrConflict, "If-Match with an old ETag")

	data, version, err := c.Get(ctx, "a.json")
	require.NoError(t, err)
	assert.Equal(t, "two", string(data))
	assert.Equal(t, v2, version)

	stored, ok := fake.Object("a.json")
	assert.True(t, ok)
	assert.Equal(t, "two", string(stored))
}

func TestClient_EmptyBody(t *testing.T) {
	c := objstoretest.New(t).Client()
	_, err := c.Put(t.Context(), "empty", []byte{}, "")
	require.NoError(t, err)
	data, _, err := c.Get(t.Context(), "empty")
	require.NoError(t, err)
	assert.Empty(t, data)
}

func TestClient_ErrorsNameStatusAndCode(t *testing.T) {
	fake := objstoretest.New(t)
	c := fake.Client()
	fake.Fail(http.StatusInternalServerError)

	_, _, err := c.Get(t.Context(), "a.json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
	assert.Contains(t, err.Error(), "InternalError")
	assert.NotContains(t, err.Error(), "secret")

	_, err = c.Put(t.Context(), "a.json", []byte("x"), "")
	assert.ErrorContains(t, err, "InternalError")

	bad := *c
	bad.AccessKey = "wrong"
	fake.Fail(0)
	_, _, err = bad.Get(t.Context(), "a.json")
	assert.ErrorContains(t, err, "AccessDenied")
}

func TestClient_Unreachable(t *testing.T) {
	fake := objstoretest.New(t)
	c := fake.Client()
	fake.Close()
	_, _, err := c.Get(t.Context(), "a.json")
	assert.Error(t, err)
	_, err = c.Put(t.Context(), "a.json", nil, "")
	assert.Error(t, err)
}

func TestObject_Backend(t *testing.T) {
	fake := objstoretest.New(t)
	var b objstore.Backend = fake.Client().Object("users.json")
	v, err := b.Save(t.Context(), []byte("{}"), "")
	require.NoError(t, err)
	data, got, err := b.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, v, got)
	assert.Equal(t, "{}", string(data))
}

func TestClient_PutIfMatchOnDeletedObjectConflicts(t *testing.T) {
	fake := objstoretest.New(t)
	c := fake.Client()
	v, err := c.Put(t.Context(), "a.json", []byte("one"), "")
	require.NoError(t, err)
	fake.DeleteObject("a.json")
	_, err = c.Put(t.Context(), "a.json", []byte("two"), v)
	assert.ErrorIs(t, err, objstore.ErrConflict, "the version we hold is gone")
}
