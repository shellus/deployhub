package ship

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// GitHub 查询指定提交的 Actions 运行结果。
type GitHub struct {
	API   string
	Token string
	// Poll 为查询间隔，Appear 为等待运行出现的上限，Outage 为容忍连续查询失败的时长
	Poll, Appear, Outage time.Duration
}

func NewGitHub(token string) *GitHub {
	g := &GitHub{API: "https://api.github.com", Token: token, Poll: 5 * time.Second, Appear: 2 * time.Minute, Outage: 2 * time.Minute}
	if token == "" {
		g.Poll = 30 * time.Second // 匿名查询每小时限 60 次
	}
	return g
}

type run struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HeadBranch string `json:"head_branch"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
}

type httpError int

func (e httpError) Error() string { return fmt.Sprintf("GitHub API 返回 HTTP %d", int(e)) }

func (g *GitHub) runs(ctx context.Context, repo, branch, sha string) ([]run, error) {
	q := url.Values{"head_sha": {sha}, "event": {"push"}, "per_page": {"100"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.API+"/repos/"+repo+"/actions/runs?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "deployhub")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	client := http.Client{Timeout: 30 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, httpError(res.StatusCode)
	}
	var body struct {
		Runs []run `json:"workflow_runs"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&body); err != nil {
		return nil, err
	}
	// 标签推送的 event 同为 push，以 head_branch 区分
	matched := body.Runs[:0]
	for _, r := range body.Runs {
		if r.HeadBranch == branch {
			matched = append(matched, r)
		}
	}
	return matched, nil
}

// WaitCI 等待提交在该分支上的全部推送运行结束，全部通过时返回最大的 run_id。
func (g *GitHub) WaitCI(ctx context.Context, repo, branch, sha string, out io.Writer) (int64, error) {
	started, lastOK := time.Now(), time.Now()
	announced := map[int64]bool{}
	for {
		runs, err := g.runs(ctx, repo, branch, sha)
		if err != nil {
			if ctx.Err() != nil {
				return 0, context.Cause(ctx)
			}
			if code, ok := err.(httpError); ok && (code == 401 || code == 404) {
				return 0, fmt.Errorf("%w，请检查 GitHub 令牌对 %s 的 Actions 读取权限", err, repo)
			}
			if time.Since(lastOK) > g.Outage {
				return 0, err
			}
		} else {
			lastOK = time.Now()
			if len(runs) == 0 && time.Since(started) > g.Appear {
				return 0, errNoRuns
			}
			done, passed, latest := 0, 0, int64(0)
			for _, r := range runs {
				if !announced[r.ID] {
					announced[r.ID] = true
					fmt.Fprintf(out, "等待 CI: %s %s\n", r.Name, r.URL)
				}
				latest = max(latest, r.ID)
				if r.Status != "completed" {
					continue
				}
				done++
				switch r.Conclusion {
				case "success":
					passed++
				case "skipped", "neutral":
				default:
					return 0, fmt.Errorf("CI 未通过（%s）: %s", r.Conclusion, r.URL)
				}
			}
			if len(runs) > 0 && done == len(runs) {
				if passed == 0 {
					return 0, fmt.Errorf("CI 全部被跳过，没有可发布的构建")
				}
				return latest, nil
			}
		}
		select {
		case <-ctx.Done():
			return 0, context.Cause(ctx)
		case <-time.After(g.Poll):
		}
	}
}
