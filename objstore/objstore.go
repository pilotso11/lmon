// Package objstore reads and writes single objects in an S3-compatible store
// such as Cloudflare R2. It signs requests with AWS Signature Version 4 and
// uses conditional PUTs so that several lmon instances can share objects.
package objstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

var (
	ErrNotFound  = errors.New("object not found")
	ErrConflict  = errors.New("changed by another lmon instance; try again")
	ErrNotLoaded = errors.New("the state store is unavailable; changes are refused until it can be read")
)

// Backend is where a store keeps its data: a local file or an object.
// version is the object's ETag; a file backend always uses "".
type Backend interface {
	// Load returns ErrNotFound when there is no data yet.
	Load(ctx context.Context) (data []byte, version string, err error)
	// Save writes data if the stored version is still version ("" means
	// create only), and returns ErrConflict if it is not.
	Save(ctx context.Context, data []byte, version string) (newVersion string, err error)
}

const (
	requestTimeout = 10 * time.Second
	maxObjectSize  = 16 << 20
)

// Client reads and writes objects in one bucket under one prefix.
type Client struct {
	Endpoint  string // scheme and host, e.g. https://<account>.r2.cloudflarestorage.com
	Bucket    string
	Prefix    string // "" or ends in "/"
	AccessKey string
	SecretKey string
	Region    string
	HTTP      *http.Client
}

// FromEnv builds a client from LMON_STATE_S3_URL, AWS_ACCESS_KEY_ID,
// AWS_SECRET_ACCESS_KEY and AWS_REGION. It returns false when
// LMON_STATE_S3_URL is unset.
func FromEnv() (*Client, bool, error) {
	raw := os.Getenv("LMON_STATE_S3_URL")
	if raw == "" {
		return nil, false, nil
	}
	c, err := New(raw, os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), os.Getenv("AWS_REGION"))
	if err != nil {
		return nil, false, err
	}
	return c, true, nil
}

// New builds a client from a path-style URL: https://host/bucket/prefix/.
func New(rawURL, accessKey, secretKey, region string) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("LMON_STATE_S3_URL: want https://<host>/<bucket>/<prefix>/")
	}
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if bucket == "" {
		return nil, errors.New("LMON_STATE_S3_URL: no bucket; want https://<host>/<bucket>/<prefix>/")
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("LMON_STATE_S3_URL is set, so AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY must be set too")
	}
	if region == "" {
		region = "auto"
	}
	return &Client{
		Endpoint:  u.Scheme + "://" + u.Host,
		Bucket:    bucket,
		Prefix:    prefix,
		AccessKey: accessKey,
		SecretKey: secretKey,
		Region:    region,
		HTTP:      &http.Client{Timeout: requestTimeout},
	}, nil
}

// String names the bucket and prefix for logs. It holds no credentials.
func (c *Client) String() string { return "s3://" + c.Bucket + "/" + c.Prefix }

// Get returns an object and its ETag, or ErrNotFound.
func (c *Client) Get(ctx context.Context, key string) ([]byte, string, error) {
	resp, err := c.do(ctx, http.MethodGet, key, nil, nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		_, err := responseError(http.MethodGet, key, resp)
		return nil, "", err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxObjectSize+1))
	if err != nil {
		return nil, "", fmt.Errorf("s3 GET %s: %w", key, err)
	}
	if len(data) > maxObjectSize {
		return nil, "", fmt.Errorf("s3 GET %s: object is larger than %d bytes", key, maxObjectSize)
	}
	return data, resp.Header.Get("ETag"), nil
}

// Put writes an object and returns its new ETag. An empty ifMatch creates
// the object only if it does not exist; otherwise the stored ETag must equal
// ifMatch. Either precondition failing returns ErrConflict.
func (c *Client) Put(ctx context.Context, key string, data []byte, ifMatch string) (string, error) {
	h := http.Header{}
	if ifMatch == "" {
		h.Set("If-None-Match", "*")
	} else {
		h.Set("If-Match", ifMatch)
	}
	if data == nil {
		data = []byte{}
	}
	resp, err := c.do(ctx, http.MethodPut, key, data, h)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch {
	// 409 is S3's answer when a conditional write races another one.
	case resp.StatusCode == http.StatusPreconditionFailed, resp.StatusCode == http.StatusConflict:
		return "", ErrConflict
	case resp.StatusCode/100 != 2:
		code, err := responseError(http.MethodPut, key, resp)
		if resp.StatusCode == http.StatusNotFound && code == "NoSuchKey" {
			return "", ErrConflict // If-Match on an object someone deleted
		}
		return "", err
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("s3 PUT %s: no ETag in the response", key)
	}
	return etag, nil
}

func (c *Client) do(ctx context.Context, method, key string, body []byte, h http.Header) (*http.Response, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("s3 %s %s: %w", method, key, err)
	}
	u.Path = "/" + c.Bucket + "/" + c.Prefix + key
	u.RawPath = uriEncode(u.Path, false)
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return nil, fmt.Errorf("s3 %s %s: %w", method, key, err)
	}
	for name, vals := range h {
		req.Header[name] = vals
	}
	sum := sha256.Sum256(body)
	sign(req, hex.EncodeToString(sum[:]), c.AccessKey, c.SecretKey, c.Region, time.Now())
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: requestTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("s3 %s %s: %w", method, key, err)
	}
	return resp, nil
}

// responseError returns the S3 error code and an error with the status and
// code. It never includes request headers, so credentials can't leak into logs.
func responseError(method, key string, resp *http.Response) (string, error) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Code string `xml:"Code"`
	}
	if xml.Unmarshal(body, &e) != nil || e.Code == "" {
		return "", fmt.Errorf("s3 %s %s: %s", method, key, resp.Status)
	}
	return e.Code, fmt.Errorf("s3 %s %s: %s: %s", method, key, resp.Status, e.Code)
}

// Object is one key in the store, used as a Backend.
type Object struct {
	c   *Client
	key string
}

func (c *Client) Object(key string) *Object { return &Object{c: c, key: key} }

func (o *Object) Load(ctx context.Context) ([]byte, string, error) { return o.c.Get(ctx, o.key) }

func (o *Object) Save(ctx context.Context, data []byte, version string) (string, error) {
	return o.c.Put(ctx, o.key, data, version)
}

func (o *Object) String() string { return o.c.String() + o.key }
