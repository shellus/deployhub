package ship

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepoFromRemoteURL(t *testing.T) {
	for url, want := range map[string][2]string{
		"https://github.com/example-org/Demo-API.git":            {"example-org/Demo-API", "demo-api"},
		"https://user@github.com/example-org/demo-api":           {"example-org/demo-api", "demo-api"},
		"git@github.com:example-org/demo-api.git":                {"example-org/demo-api", "demo-api"},
		"ssh://git@ssh.github.com:443/example-org/demo-api.git":  {"example-org/demo-api", "demo-api"},
		"https://git.example.com/example-org/demo-api.git":       {"", "demo-api"},
		"https://git.example.com/github.com/example-org/api.git": {"", "api"},
		"https://github.com.example.com/example-org/api.git":     {"", "api"},
	} {
		c := &Commit{URL: url}
		if got := [2]string{c.GitHubRepo(), c.RepoName()}; got != want {
			t.Errorf("%s: %v，期望 %v", url, got, want)
		}
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=octocat", "-c", "user.email=octocat@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestInspectAndPush(t *testing.T) {
	root := t.TempDir()
	remote, a, b := filepath.Join(root, "demo-api.git"), filepath.Join(root, "a"), filepath.Join(root, "b")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	runGit(t, root, "init", "-q", "-b", "main", a)
	runGit(t, a, "remote", "add", "origin", remote)
	runGit(t, a, "commit", "-q", "--allow-empty", "-m", "feat: first\n\nbody")
	runGit(t, a, "tag", "private-tag")
	ctx := context.Background()
	c, err := Inspect(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if c.Branch != "main" || c.Message != "feat: first" || c.Author != "octocat" || c.Dirty || c.RepoName() != "demo-api" {
		t.Fatalf("%+v", c)
	}
	var out bytes.Buffer
	if err := c.Push(ctx, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if runGit(t, remote, "rev-parse", "main") != c.SHA || runGit(t, remote, "tag") != "" {
		t.Fatal("应只推送当前提交且不带标签")
	}

	// 远端已有他人提交时必须失败，不得覆盖
	runGit(t, root, "clone", "-q", remote, b)
	runGit(t, b, "commit", "-q", "--allow-empty", "-m", "other")
	runGit(t, b, "push", "-q", "origin", "main")
	runGit(t, a, "commit", "-q", "--allow-empty", "-m", "mine")
	if err := os.WriteFile(filepath.Join(a, "new.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = Inspect(ctx, a); err != nil || !c.Dirty {
		t.Fatalf("err=%v dirty=%v", err, c.Dirty)
	}
	if err := c.Push(ctx, &out); err == nil {
		t.Fatal("落后于远端时应推送失败")
	}
	runGit(t, a, "checkout", "-q", "--detach")
	if _, err := Inspect(ctx, a); err == nil {
		t.Fatal("游离 HEAD 应报错")
	}
}

const ok = `{"id":7,"name":"ci","head_branch":"main","status":"completed","conclusion":"success"}`

// waitCI 依次返回 responses，最后一个重复使用；空字符串表示 502。
func waitCI(t *testing.T, responses ...string) (int64, error) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/example-org/demo-api/actions/runs" || r.URL.Query().Get("head_sha") != "abc" || r.Header.Get("Authorization") != "Bearer t" {
			w.WriteHeader(404)
			return
		}
		body := responses[min(calls, len(responses)-1)]
		calls++
		if body == "" {
			w.WriteHeader(502)
			return
		}
		fmt.Fprintf(w, `{"workflow_runs":[%s]}`, strings.TrimSpace(body))
	}))
	defer srv.Close()
	g := &GitHub{API: srv.URL, Token: "t", Poll: time.Millisecond, Appear: 50 * time.Millisecond, Outage: 50 * time.Millisecond}
	return g.WaitCI(context.Background(), "example-org/demo-api", "main", "abc", &bytes.Buffer{})
}

func TestWaitCI(t *testing.T) {
	running := `{"id":9,"name":"lint","head_branch":"main","status":"in_progress"}`
	id, err := waitCI(t, " ", "", ok+","+running, ok+","+strings.Replace(ok, `"id":7`, `"id":9`, 1))
	if err != nil || id != 9 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	for name, body := range map[string]string{
		"失败":   ok + "," + strings.Replace(ok, "success", "failure", 1),
		"取消":   strings.Replace(ok, "success", "cancelled", 1),
		"全部跳过": strings.Replace(ok, "success", "skipped", 1),
		"没有运行": " ",
		"只有标签": strings.Replace(ok, `"main"`, `"v1.0.0"`, 1),
		"持续故障": "",
	} {
		if _, err := waitCI(t, body); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
}
