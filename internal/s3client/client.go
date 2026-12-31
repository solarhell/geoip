// Package s3client implements a zero-dependency AWS S3 / Cloudflare R2 SigV4
// object store satisfying ossclient.Store.
package s3client

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/solarhell/geoip/internal/ossclient"
)

const emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

type Config struct {
	Endpoint        string
	Region          string // defaults to "auto" for Cloudflare R2
	Bucket          string
	AccessKeyID     string
	AccessKeySecret string
	HTTPClient      *http.Client
	Now             func() time.Time
}

type Client struct {
	endpoint   *url.URL
	region     string
	bucket     string
	accessKey  string
	secretKey  string
	httpClient *http.Client
	now        func() time.Time
}

var _ ossclient.Store = (*Client)(nil)

func New(cfg Config) (*Client, error) {
	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	bucket := strings.TrimSpace(cfg.Bucket)
	ak := strings.TrimSpace(cfg.AccessKeyID)
	sk := strings.TrimSpace(cfg.AccessKeySecret)
	if rawEndpoint == "" || bucket == "" || ak == "" || sk == "" {
		return nil, fmt.Errorf("s3client: endpoint, bucket, access key id, and secret are required")
	}
	if !strings.Contains(rawEndpoint, "://") {
		rawEndpoint = "https://" + rawEndpoint
	}
	u, err := url.Parse(strings.TrimRight(rawEndpoint, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("s3client: invalid endpoint %q", cfg.Endpoint)
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "auto"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		tr := &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
		httpClient = &http.Client{
			Transport: tr,
			Timeout:   60 * time.Second,
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Client{
		endpoint:   u,
		region:     region,
		bucket:     bucket,
		accessKey:  ak,
		secretKey:  sk,
		httpClient: httpClient,
		now:        nowFn,
	}, nil
}

func validateKey(key string) error {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "..") {
		return fmt.Errorf("s3client: invalid object key %q", key)
	}
	return nil
}

func (c *Client) PutBytes(ctx context.Context, key string, body []byte, contentType string, forbidOverwrite bool) error {
	if err := validateKey(key); err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])

	extra := make(http.Header)
	if contentType != "" {
		extra.Set("Content-Type", contentType)
	}
	if forbidOverwrite {
		extra.Set("If-None-Match", "*")
	}

	req, err := c.newSignedRequest(ctx, http.MethodPut, key, nil, bytes.NewReader(body), int64(len(body)), payloadHash, extra)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("s3client: put %s: %w", key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("s3client: put %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
}

func (c *Client) PutFile(ctx context.Context, key, filePath, contentType string, forbidOverwrite bool) error {
	if err := validateKey(key); err != nil {
		return err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("s3client: open %s: %w", filePath, err)
	}
	defer f.Close()

	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("s3client: hash %s: %w", filePath, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("s3client: seek %s: %w", filePath, err)
	}
	payloadHash := hex.EncodeToString(h.Sum(nil))

	extra := make(http.Header)
	if contentType != "" {
		extra.Set("Content-Type", contentType)
	}
	if forbidOverwrite {
		extra.Set("If-None-Match", "*")
	}

	req, err := c.newSignedRequest(ctx, http.MethodPut, key, nil, f, size, payloadHash, extra)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("s3client: put %s: %w", key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("s3client: put %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
}

func (c *Client) GetBytes(ctx context.Context, key string) ([]byte, error) {
	rc, err := c.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	req, err := c.newSignedRequest(ctx, http.MethodGet, key, nil, nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("s3client: get %s: %w", key, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return nil, fmt.Errorf("s3client: get %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
}

type listBucketResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

func (c *Client) ListObjects(ctx context.Context, prefix string) ([]ossclient.ObjectInfo, error) {
	if prefix != "" {
		if err := validateKey(prefix); err != nil {
			return nil, err
		}
	}
	var out []ossclient.ObjectInfo
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := c.newSignedRequest(ctx, http.MethodGet, "", q, nil, 0, emptyPayloadSHA256, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("s3client: list %s: %w", prefix, err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("s3client: read list %s: %w", prefix, readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("s3client: list %s: status code: %d (%s)", prefix, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var page listBucketResult
		if err := xml.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("s3client: decode list %s: %w", prefix, err)
		}
		for _, item := range page.Contents {
			var lm time.Time
			if item.LastModified != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, item.LastModified); err == nil {
					lm = parsed
				}
			}
			out = append(out, ossclient.ObjectInfo{
				Key:          item.Key,
				Size:         item.Size,
				LastModified: lm,
			})
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		token = page.NextContinuationToken
	}
	return out, nil
}

func (c *Client) DeleteObject(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	req, err := c.newSignedRequest(ctx, http.MethodDelete, key, nil, nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("s3client: delete %s: %w", key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("s3client: delete %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
}

func (c *Client) newSignedRequest(
	ctx context.Context,
	method string,
	key string,
	query url.Values,
	body io.Reader,
	contentLength int64,
	payloadHash string,
	extraHeaders http.Header,
) (*http.Request, error) {
	basePath := strings.TrimRight(c.endpoint.Path, "/")
	canonURI := basePath + "/" + awsEscapePathSegment(c.bucket)
	if key != "" {
		canonURI += "/" + awsEscapeKey(key)
	}
	canonQuery := canonicalQueryString(query)

	fullURL := fmt.Sprintf("%s://%s%s", c.endpoint.Scheme, c.endpoint.Host, canonURI)
	if canonQuery != "" {
		fullURL += "?" + canonQuery
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	if contentLength > 0 {
		req.ContentLength = contentLength
	}

	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("Host", c.endpoint.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	for k, vals := range extraHeaders {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	// Build canonical headers (sorted lowercase).
	type kv struct{ k, v string }
	hdrs := make([]kv, 0, len(req.Header)+1)
	seenHost := false
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" {
			seenHost = true
		}
		trimmed := make([]string, len(vals))
		for i, v := range vals {
			trimmed[i] = strings.TrimSpace(v)
		}
		hdrs = append(hdrs, kv{k: lk, v: strings.Join(trimmed, ",")})
	}
	if !seenHost {
		hdrs = append(hdrs, kv{k: "host", v: c.endpoint.Host})
	}
	sort.Slice(hdrs, func(i, j int) bool { return hdrs[i].k < hdrs[j].k })

	var canonHeadersBuf strings.Builder
	signedNames := make([]string, 0, len(hdrs))
	for _, h := range hdrs {
		canonHeadersBuf.WriteString(h.k)
		canonHeadersBuf.WriteByte(':')
		canonHeadersBuf.WriteString(h.v)
		canonHeadersBuf.WriteByte('\n')
		signedNames = append(signedNames, h.k)
	}
	signedHeaders := strings.Join(signedNames, ";")

	canonicalRequest := strings.Join([]string{
		method,
		canonURI,
		canonQuery,
		canonHeadersBuf.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey,
		credentialScope,
		signedHeaders,
		signature,
	)
	req.Header.Set("Authorization", authHeader)
	return req, nil
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type pair struct{ k, v string }
	pairs := make([]pair, 0, len(q))
	for k, vals := range q {
		ek := awsEscape(k)
		if len(vals) == 0 {
			pairs = append(pairs, pair{k: ek, v: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, pair{k: ek, v: awsEscape(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func awsEscapeKey(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = awsEscapePathSegment(s)
	}
	return strings.Join(segs, "/")
}

func awsEscapePathSegment(s string) string {
	return awsEscape(s)
}

func awsEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'A' && ch <= 'Z') ||
			(ch >= 'a' && ch <= 'z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '~' {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}
