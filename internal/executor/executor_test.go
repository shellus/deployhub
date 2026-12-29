//go:build unix

package executor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestChainStopsAtFirstFailure(t *testing.T) {
	var out bytes.Buffer
	res := Chain(context.Background(), t.TempDir(), []string{"echo one", "echo two >&2; exit 5", "echo three"}, nil, time.Minute, &out)
	if res.ExitCode != 5 || res.FailedIndex != 2 {
		t.Fatalf("%+v", res)
	}
	if s := out.String(); !strings.Contains(s, "one") || !strings.Contains(s, "two") || strings.Contains(s, "three") {
		t.Fatalf("输出 %q", s)
	}
}

func TestEnvIsolation(t *testing.T) {
	t.Setenv("DEPLOYHUB_TOKEN", "leak")
	var out bytes.Buffer
	res := Chain(context.Background(), "", []string{`echo "[$DEPLOYHUB_TOKEN][$DEPLOYHUB_MESSAGE]"`}, []string{`DEPLOYHUB_MESSAGE=$(touch x); "q"`}, time.Minute, &out)
	if !res.OK() || strings.TrimSpace(out.String()) != `[][$(touch x); "q"]` {
		t.Fatalf("%+v %q", res, out.String())
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	began := time.Now()
	res := Chain(context.Background(), dir, []string{"(sleep 2; touch survived) & wait"}, nil, 200*time.Millisecond, &bytes.Buffer{})
	if res.ExitCode != ExitTimeout || time.Since(began) > 2*time.Second {
		t.Fatalf("%+v 用时 %s", res, time.Since(began))
	}
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "survived")); err == nil {
		t.Fatal("超时后子进程仍在运行")
	}
}

func TestAbort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if res := Chain(ctx, "", []string{"sleep 5"}, nil, time.Minute, &bytes.Buffer{}); res.ExitCode != ExitAborted {
		t.Fatalf("%+v", res)
	}
}

func TestStreamKeepsUTF8Boundaries(t *testing.T) {
	var got []string
	s := NewStream(func(c string) { got = append(got, c) })
	text := strings.Repeat("部署完成✓", 3000)
	for i := 0; i < len(text); i += 7 {
		_, _ = s.Write([]byte(text[i:min(i+7, len(text))]))
	}
	s.Close()
	if strings.Join(got, "") != text {
		t.Fatal("内容不一致")
	}
	for _, c := range got {
		if !utf8.ValidString(c) || len(c) > chunkBytes {
			t.Fatalf("非法分片，长度 %d", len(c))
		}
	}
}

func TestStreamBoundsOutput(t *testing.T) {
	total, joined := 0, strings.Builder{}
	s := NewStream(func(c string) { total += len(c); joined.WriteString(c) })
	line := bytes.Repeat([]byte("x"), 1023)
	line = append(line, '\n')
	for range 5000 {
		_, _ = s.Write(line)
	}
	_, _ = s.Write([]byte("THE-END\xff"))
	if tail := s.Close(); !strings.HasSuffix(tail, "THE-END") {
		t.Fatalf("摘要 %q", tail[len(tail)-20:])
	}
	if total > liveBytes+tailBytes+1024 || !strings.Contains(joined.String(), "已省略") || !strings.HasSuffix(joined.String(), "THE-END\uFFFD") {
		t.Fatalf("总量 %d", total)
	}
}
