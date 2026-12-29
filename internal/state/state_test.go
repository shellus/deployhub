package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPersistsBaselinesAndAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 2; want++ {
		if got, err := s.BeginAttempt("main/demo-api", "v1", "pub_1"); err != nil || got != want {
			t.Fatalf("starts=%d err=%v", got, err)
		}
	}
	if err := s.FailAttempt("main/demo-api"); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	got, known := s.Get("main/demo-api")
	if !known || got.LastVersion != "" || got.Attempt.Status != "failed" {
		t.Fatalf("%+v", got)
	}
	// 明确失败后的重试重新计数
	if n, _ := s.BeginAttempt("main/demo-api", "v1", "pub_1"); n != 1 {
		t.Fatalf("starts=%d", n)
	}
	if err := s.SetDeployed("main/demo-api", "v1", "pub_1"); err != nil {
		t.Fatal(err)
	}
	s, _ = Open(path)
	if got, _ := s.Get("main/demo-api"); got.LastVersion != "v1" || got.Attempt != nil || got.DeployedAt == 0 {
		t.Fatalf("%+v", got)
	}
	if files, _ := os.ReadDir(filepath.Dir(path)); len(files) != 1 {
		t.Fatalf("遗留临时文件: %v", files)
	}
}

func TestCorruptFileIsNotReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, body := range []string{"{", `{"schema_version":9}`} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path); err == nil {
			t.Fatalf("%q 应报错", body)
		}
	}
}

func TestFailedWriteKeepsMemoryUnchanged(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Store{path: filepath.Join(blocker, "state.json"), topics: map[string]Topic{}}
	if err := s.SetDeployed("main/demo-api", "v1", "pub_1"); err == nil {
		t.Fatal("应报错")
	}
	if _, known := s.Get("main/demo-api"); known {
		t.Fatal("写入失败后内存状态不应变化")
	}
}
