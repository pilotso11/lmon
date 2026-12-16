package objstore

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// The GET Object example from the AWS Signature Version 4 documentation.
func TestSign_AWSExample(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	require.NoError(t, err)
	req.Header.Set("Range", "bytes=0-9")
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

	sign(req, emptySHA256, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", now)

	assert.Equal(t, "20130524T000000Z", req.Header.Get("X-Amz-Date"))
	assert.Equal(t, emptySHA256, req.Header.Get("X-Amz-Content-Sha256"))
	assert.Equal(t, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,"+
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,"+
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41",
		req.Header.Get("Authorization"))
}

func TestURIEncode(t *testing.T) {
	cases := []struct{ in, slash, noSlash string }{
		{"a-b_c.d~e", "a-b_c.d~e", "a-b_c.d~e"},
		{"/bucket/lmon/config.yaml", "%2Fbucket%2Flmon%2Fconfig.yaml", "/bucket/lmon/config.yaml"},
		{"a b+c=d", "a%20b%2Bc%3Dd", "a%20b%2Bc%3Dd"},
		{"é", "%C3%A9", "%C3%A9"},
	}
	for _, c := range cases {
		assert.Equal(t, c.slash, uriEncode(c.in, true), c.in)
		assert.Equal(t, c.noSlash, uriEncode(c.in, false), c.in)
	}
}

func TestSign_QueryAndHeaderSpaces(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://h.example/b/k?z=1&a=x%20y", nil)
	require.NoError(t, err)
	req.Header.Set("If-Match", `  "abc"   "def" `)
	sign(req, emptySHA256, "AK", "SK", "auto", time.Unix(0, 0))
	assert.Contains(t, req.Header.Get("Authorization"), "SignedHeaders=host;if-match;x-amz-content-sha256;x-amz-date,")
	assert.Equal(t, "a=x%20y&z=1", canonicalQuery(req.URL.Query()))
}
