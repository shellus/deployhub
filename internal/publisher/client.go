// Package publisher 实现发布端：创建发布单、跟随日志并按目标主机结论返回退出码。
package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shellus/deployhub/internal/protocol"
)

const (
	requestTimeout = 40 * time.Second
	pollWait       = 15 * time.Second
	// 轮询连续失败超过该时长即放弃，避免 CI 在中继不可达时空等
	maxOutage     = 2 * time.Minute
	createRetries = 4
)

// TokenSource 返回当前可用令牌；refresh 为 true 时必须重新获取。
type TokenSource func(ctx context.Context, refresh bool) (string, error)

func StaticToken(token string) TokenSource {
	return func(context.Context, bool) (string, error) { return token, nil }
}

type Client struct {
	base       string
	token      TokenSource
	http       *http.Client
	retryDelay time.Duration
}

func NewClient(rawURL string, token TokenSource) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("中继地址必须是 https:// 地址（--url 或 DEPLOYHUB_URL）")
	}
	if h := u.Hostname(); u.Scheme == "http" && h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return nil, errors.New("仅对本机地址允许明文 http://")
	}
	return &Client{
		base: strings.TrimRight(rawURL, "/"), token: token,
		http: &http.Client{Timeout: requestTimeout}, retryDelay: 2 * time.Second,
	}, nil
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.message) }

// retryable 区分瞬时故障与确定性拒绝。
func retryable(err error) bool {
	var e *apiError
	if errors.As(err, &e) {
		return e.status >= 500 || e.status == http.StatusTooManyRequests
	}
	return true
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	// GitHub OIDC 令牌有效期仅数分钟，长部署期间过期后刷新重试一次
	err := c.once(ctx, method, path, payload, out, false)
	var e *apiError
	if errors.As(err, &e) && e.status == http.StatusUnauthorized {
		return c.once(ctx, method, path, payload, out, true)
	}
	return err
}

func (c *Client) once(ctx context.Context, method, path string, payload []byte, out any, refresh bool) error {
	token, err := c.token(ctx, refresh)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "deployhub")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error.Message == "" {
			e.Error.Message = http.StatusText(res.StatusCode)
		}
		return &apiError{res.StatusCode, e.Error.Message}
	}
	return json.Unmarshal(data, out)
}

func (c *Client) Create(ctx context.Context, req protocol.PublishRequest) (*protocol.Publication, error) {
	var out struct {
		Publication protocol.Publication `json:"publication"`
	}
	for i := 1; ; i++ {
		// 重试可能产生重复发布单，但宿主机按已部署基线跳过相同版本，不会重复部署
		err := c.do(ctx, http.MethodPost, "/api/v1/publications", req, &out)
		if err == nil {
			return &out.Publication, nil
		}
		if i == createRetries || !retryable(err) || !sleep(ctx, c.retryDelay) {
			return nil, err
		}
	}
}

func (c *Client) Status(ctx context.Context) (*protocol.Status, error) {
	var out protocol.Status
	return &out, c.do(ctx, http.MethodGet, "/api/v1/status", nil, &out)
}

// Follow 持续读取日志与回执直至发布单得出结论且日志读尽。
func (c *Client) Follow(ctx context.Context, id string, out io.Writer) (*protocol.PublicationSnapshot, error) {
	p := newPrinter(out)
	defer p.flush()
	var offset int64
	var outageSince time.Time
	for {
		var snap protocol.PublicationSnapshot
		path := fmt.Sprintf("/api/v1/publications/%s?offset=%d&wait_ms=%d", url.PathEscape(id), offset, pollWait.Milliseconds())
		if err := c.do(ctx, http.MethodGet, path, nil, &snap); err != nil {
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
			if outageSince.IsZero() {
				outageSince = time.Now()
			}
			if !retryable(err) || time.Since(outageSince) > maxOutage || !sleep(ctx, c.retryDelay) {
				return nil, err
			}
			continue
		}
		outageSince = time.Time{}
		p.print(&snap, offset)
		offset = snap.NextOffset
		if snap.Publication.Status != protocol.StatusRunning && offset >= snap.LogBytes {
			return &snap, nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
