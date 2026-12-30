package publisher

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/shellus/deployhub/internal/protocol"
)

const oidcAudience = "deployhub"

// FromGitHub 从 GitHub Actions 环境变量采集发布参数。
func FromGitHub(getenv func(string) string) protocol.PublishRequest {
	req := protocol.PublishRequest{
		App:      strings.ToLower(path.Base(getenv("GITHUB_REPOSITORY"))),
		Version:  getenv("GITHUB_SHA"),
		Author:   getenv("GITHUB_ACTOR"),
		Metadata: metadata(getenv, map[string]string{"run_id": "GITHUB_RUN_ID", "run_attempt": "GITHUB_RUN_ATTEMPT", "workflow": "GITHUB_WORKFLOW"}),
	}
	if getenv("GITHUB_REF_TYPE") == "branch" {
		req.Branch = getenv("GITHUB_REF_NAME")
	}
	if data, err := os.ReadFile(getenv("GITHUB_EVENT_PATH")); err == nil {
		var event struct {
			HeadCommit struct {
				Message string `json:"message"`
			} `json:"head_commit"`
		}
		if json.Unmarshal(data, &event) == nil {
			req.Message = firstLine(event.HeadCommit.Message)
		}
	}
	return req
}

// FromCNB 从 CNB 流水线环境变量采集发布参数。
func FromCNB(getenv func(string) string) protocol.PublishRequest {
	req := protocol.PublishRequest{
		App:      strings.ToLower(path.Base(getenv("CNB_REPO_SLUG"))),
		Version:  getenv("CNB_COMMIT"),
		Author:   getenv("CNB_BUILD_USER"),
		Message:  firstLine(getenv("CNB_COMMIT_MESSAGE")),
		Metadata: metadata(getenv, map[string]string{"build_id": "CNB_BUILD_ID"}),
	}
	// 标签构建时 CNB_BRANCH 是标签名，不能当作分支发布
	if getenv("CNB_IS_TAG") != "true" {
		req.Branch = getenv("CNB_BRANCH")
	}
	return req
}

func metadata(getenv func(string) string, keys map[string]string) map[string]any {
	m := map[string]any{}
	for k, name := range keys {
		if v := getenv(name); v != "" {
			m[k] = v
		}
	}
	return m
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return Truncate(strings.TrimSpace(line), 500)
}

// Truncate 按字符数截断。
func Truncate(s string, limit int) string {
	if r := []rune(s); len(r) > limit {
		return string(r[:limit])
	}
	return s
}

// GitHubOIDC 向 Actions 运行时申请短期 OIDC 令牌，临近过期时自动续取。
func GitHubOIDC(getenv func(string) string) (TokenSource, error) {
	endpoint, requestToken := getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if endpoint == "" || requestToken == "" {
		return nil, errors.New("未获得 OIDC 能力：请在 Workflow 声明 permissions: { id-token: write }，或设置 DEPLOYHUB_TOKEN")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("ACTIONS_ID_TOKEN_REQUEST_URL 无效: %w", err)
	}
	q := u.Query()
	q.Set("audience", oidcAudience)
	u.RawQuery = q.Encode()

	client := &http.Client{Timeout: requestTimeout}
	var mu sync.Mutex
	var token string
	var expires time.Time
	return func(ctx context.Context, refresh bool) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if !refresh && token != "" && time.Until(expires) > time.Minute {
			return token, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+requestToken)
		res, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("申请 OIDC 令牌: %w", err)
		}
		defer res.Body.Close()
		var body struct {
			Value string `json:"value"`
		}
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("申请 OIDC 令牌: HTTP %d", res.StatusCode)
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil || body.Value == "" {
			return "", errors.New("申请 OIDC 令牌: 响应无效")
		}
		token, expires = body.Value, jwtExpiry(body.Value)
		return token, nil
	}, nil
}

func jwtExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err != nil || json.Unmarshal(data, &claims) != nil {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}
