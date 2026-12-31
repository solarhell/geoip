// Package cfr2client implements ossclient.Store using the Cloudflare v4 R2
// REST API (/accounts/{account_id}/r2/buckets/{bucket}/objects/...) with a
// standard CLOUDFLARE_API_TOKEN (Bearer auth), eliminating the need for
// separate S3 R2 credentials when deploying Workers + R2 from GitHub Actions.
package cfr2client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/solarhell/geoip/internal/ossclient"
)

const defaultBaseURL = "https://api.cloudflare.com/client/v4"

type Config struct {
	AccountID  string
	Bucket     string
	APIToken   string
	BaseURL    string // defaults to https://api.cloudflare.com/client/v4
	HTTPClient *http.Client
}

type Client struct {
	baseURL    string
	accountID  string
	bucket     string
	apiToken   string
	httpClient *http.Client
}

var _ ossclient.Store = (*Client)(nil)

func New(cfg Config) (*Client, error) {
	acct := strings.TrimSpace(cfg.AccountID)
	bucket := strings.TrimSpace(cfg.Bucket)
	token := strings.TrimSpace(cfg.APIToken)
	if acct == "" || bucket == "" || token == "" {
		return nil, fmt.Errorf("cfr2client: account_id, bucket, and api_token are required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		tr := &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
		hc = &http.Client{Transport: tr, Timeout: 60 * time.Second}
	}
	return &Client{
		baseURL:    baseURL,
		accountID:  acct,
		bucket:     bucket,
		apiToken:   token,
		httpClient: hc,
	}, nil
}

func validateKey(key string) error {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "..") {
		return fmt.Errorf("cfr2client: invalid object key %q", key)
	}
	return nil
}

func escapeKeyPath(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func (c *Client) objectURL(key string) string {
	return fmt.Sprintf("%s/accounts/%s/r2/buckets/%s/objects/%s",
		c.baseURL,
		url.PathEscape(c.accountID),
		url.PathEscape(c.bucket),
		escapeKeyPath(key),
	)
}

func (c *Client) PutBytes(ctx context.Context, key string, body []byte, contentType string, forbidOverwrite bool) error {
	if err := validateKey(key); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<uint(attempt-1)) * time.Second
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.objectURL(key), bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.ContentLength = int64(len(body))
		req.Header.Set("Authorization", "Bearer "+c.apiToken)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if forbidOverwrite {
			req.Header.Set("If-None-Match", "*")
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("cfr2client: put %s: %w", key, err)
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return nil
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		lastErr = fmt.Errorf("cfr2client: put %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			continue
		}
		return lastErr
	}
	return lastErr
}

func (c *Client) PutFile(ctx context.Context, key, filePath, contentType string, forbidOverwrite bool) error {
	b, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("cfr2client: read %s: %w", filePath, err)
	}
	return c.PutBytes(ctx, key, b, contentType, forbidOverwrite)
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.objectURL(key), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cfr2client: get %s: %w", key, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return nil, fmt.Errorf("cfr2client: get %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
}

type cfListResponse struct {
	Success bool `json:"success"`
	Result  []struct {
		Key          string `json:"key"`
		Size         int64  `json:"size"`
		LastModified string `json:"last_modified"`
	} `json:"result"`
	ResultInfo struct {
		Cursor      string `json:"cursor"`
		IsTruncated bool   `json:"is_truncated"`
	} `json:"result_info"`
}

func (c *Client) ListObjects(ctx context.Context, prefix string) ([]ossclient.ObjectInfo, error) {
	if prefix != "" {
		if err := validateKey(prefix); err != nil {
			return nil, err
		}
	}
	var out []ossclient.ObjectInfo
	cursor := ""
	base := fmt.Sprintf("%s/accounts/%s/r2/buckets/%s/objects",
		c.baseURL,
		url.PathEscape(c.accountID),
		url.PathEscape(c.bucket),
	)
	for {
		q := url.Values{}
		q.Set("per_page", "1000")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.apiToken)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("cfr2client: list %s: %w", prefix, err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("cfr2client: read list %s: %w", prefix, readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("cfr2client: list %s: status code: %d (%s)", prefix, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var page cfListResponse
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("cfr2client: decode list %s: %w", prefix, err)
		}
		for _, item := range page.Result {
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
		if !page.ResultInfo.IsTruncated || page.ResultInfo.Cursor == "" {
			break
		}
		cursor = page.ResultInfo.Cursor
	}
	return out, nil
}

func (c *Client) DeleteObject(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.objectURL(key), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cfr2client: delete %s: %w", key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("cfr2client: delete %s: status code: %d (%s)", key, resp.StatusCode, strings.TrimSpace(string(errBody)))
}
