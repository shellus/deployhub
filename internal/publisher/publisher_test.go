package publisher

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shellus/deployhub/internal/protocol"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromGitHub(t *testing.T) {
	event := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(event, []byte(`{"head_commit":{"message":"fix: health check\n\nbody"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"GITHUB_REPOSITORY": "example-org/Demo-API", "GITHUB_SHA": "7e03646", "GITHUB_ACTOR": "octocat", "GITHUB_RUN_ID": "1024",
		"GITHUB_REF_TYPE": "branch", "GITHUB_REF_NAME": "main", "GITHUB_EVENT_PATH": event,
	}
	r := FromGitHub(env(m))
	if r.App != "demo-api" || r.Branch != "main" || r.Version != "7e03646" || r.Message != "fix: health check" || r.Metadata["run_id"] != "1024" {
		t.Fatalf("%+v", r)
	}
	m["GITHUB_REF_TYPE"] = "tag"
	if r := FromGitHub(env(m)); r.Branch != "" {
		t.Fatal("标签不应当作分支")
	}
}

func TestFromCNB(t *testing.T) {
	m := map[string]string{"CNB_REPO_SLUG": "example-org/group/demo-api", "CNB_BRANCH": "main", "CNB_COMMIT": "abc", "CNB_BUILD_USER": "octocat", "CNB_COMMIT_MESSAGE": "feat: x\n\ny"}
	if r := FromCNB(env(m)); r.App != "demo-api" || r.Branch != "main" || r.Version != "abc" || r.Message != "feat: x" {
		t.Fatalf("%+v", r)
	}
	m["CNB_IS_TAG"] = "true"
	if r := FromCNB(env(m)); r.Branch != "" {
		t.Fatal("标签不应当作分支")
	}
}

func fakeJWT(exp time.Time, n int) string {
	claims, _ := json.Marshal(map[string]any{"exp": exp.Unix(), "n": n})
	return "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s"
}

func TestOIDCTokenIsCachedAndRefreshed(t *testing.T) {
	issued, life := 0, 5*time.Minute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("audience") != "deployhub" || r.URL.Query().Get("api-version") != "2.0" || r.Header.Get("Authorization") != "Bearer req" {
			w.WriteHeader(400)
			return
		}
		issued++
		fmt.Fprintf(w, `{"value":%q}`, fakeJWT(time.Now().Add(life), issued))
	}))
	defer srv.Close()
	src, err := GitHubOIDC(env(map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": srv.URL + "?api-version=2.0", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "req"}))
	if err != nil {
		t.Fatal(err)
	}
	get := func(refresh bool) {
		if _, err := src(context.Background(), refresh); err != nil {
			t.Fatal(err)
		}
	}
	get(false)
	get(false)
	if issued != 1 {
		t.Fatalf("应缓存，实际签发 %d", issued)
	}
	life = 10 * time.Second // 临近过期的令牌下次必须续取
	get(true)
	get(false)
	if issued != 3 {
		t.Fatalf("签发 %d 次", issued)
	}
	if _, err := GitHubOIDC(env(nil)); err == nil {
		t.Fatal("缺少 id-token 权限时应报错")
	}
}

func TestFollowSurvivesTransientErrorsAndExpiredToken(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch {
		case calls == 1:
			w.WriteHeader(502)
		case r.Header.Get("Authorization") != "Bearer fresh":
			w.WriteHeader(401)
		default:
			_ = json.NewEncoder(w).Encode(protocol.PublicationSnapshot{
				Publication: protocol.Publication{Status: protocol.StatusSucceeded},
				Logs:        []protocol.LogChunk{{HostID: "n1", Offset: 0, Text: "done\n"}}, NextOffset: 5, LogBytes: 5,
			})
		}
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, func(_ context.Context, refresh bool) (string, error) {
		if refresh {
			return "fresh", nil
		}
		return "stale", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c.retryDelay = time.Millisecond
	var out bytes.Buffer
	if _, err := c.Follow(context.Background(), "pub_1", &out); err != nil || out.String() != "[n1] done\n" {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}

func TestDeterministicErrorsAreNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(403)
		fmt.Fprint(w, `{"error":{"message":"令牌无权发布该应用"}}`)
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL, StaticToken("t"))
	if _, err := c.Create(context.Background(), protocol.PublishRequest{}); err == nil || err.Error() != "HTTP 403: 令牌无权发布该应用" || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestRejectsPlainHTTPRemote(t *testing.T) {
	for _, u := range []string{"", "http://cd.example.com", "ftp://cd.example.com", "cd.example.com"} {
		if _, err := NewClient(u, StaticToken("t")); err == nil {
			t.Errorf("%q 应被拒绝", u)
		}
	}
}

func TestPrinterPrefixesEveryLine(t *testing.T) {
	var out bytes.Buffer
	p := newPrinter(&out)
	p.print(&protocol.PublicationSnapshot{Logs: []protocol.LogChunk{
		{HostID: "a", Offset: 0, Text: "::set-output x\nhal"}, {HostID: "b", Offset: 18, Text: "10%\r100%\n"}, {HostID: "a", Offset: 40, Text: "f\n"}, {HostID: "a", Offset: 42, Text: "end"},
	}}, 0)
	p.flush()
	want := "[a] ::set-output x\n[b] 100%\n[a] [中继已省略 13 字节日志]\n[a] half\n[a] end\n"
	if out.String() != want {
		t.Fatalf("%q", out.String())
	}
}
