// Package state 以原子 rename 持久化本机各主题的已部署基线。
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const schemaVersion = 1

// Attempt 记录尚未成功的最近一次执行，用于识别失败版本与进程中断。
type Attempt struct {
	PublicationID string `json:"publication_id"`
	Version       string `json:"version"`
	Status        string `json:"status"` // running 或 failed
	Starts        int    `json:"starts"`
}

type Topic struct {
	LastVersion   string   `json:"last_version,omitempty"`
	DeployedAt    int64    `json:"deployed_at,omitempty"`
	PublicationID string   `json:"publication_id,omitempty"`
	Attempt       *Attempt `json:"attempt,omitempty"`
}

type file struct {
	SchemaVersion int              `json:"schema_version"`
	Topics        map[string]Topic `json:"topics"`
}

type Store struct {
	mu     sync.Mutex
	path   string
	topics map[string]Topic
}

// Open 读取状态文件；文件损坏时报错而非重置，避免误触发重复部署。
func Open(path string) (*Store, error) {
	s := &Store{path: path, topics: map[string]Topic{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("状态文件 %s 已损坏: %w", path, err)
	}
	if f.SchemaVersion != schemaVersion {
		return nil, fmt.Errorf("状态文件 %s 的 schema_version=%d 不受支持", path, f.SchemaVersion)
	}
	if f.Topics != nil {
		s.topics = f.Topics
	}
	return s, nil
}

func (s *Store) Get(topic string) (Topic, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.topics[topic]
	return t, ok
}

// SetDeployed 写入已部署基线并清除执行记录。
func (s *Store) SetDeployed(topic, version, publicationID string) error {
	return s.update(topic, func(t *Topic) {
		*t = Topic{LastVersion: version, DeployedAt: time.Now().UnixMilli(), PublicationID: publicationID}
	})
}

// BeginAttempt 记录执行开始，返回同一发布单累计启动次数（大于 1 说明此前被中断）。
func (s *Store) BeginAttempt(topic, version, publicationID string) (int, error) {
	starts := 1
	err := s.update(topic, func(t *Topic) {
		if a := t.Attempt; a != nil && a.PublicationID == publicationID && a.Status == "running" {
			starts = a.Starts + 1
		}
		t.Attempt = &Attempt{PublicationID: publicationID, Version: version, Status: "running", Starts: starts}
	})
	return starts, err
}

func (s *Store) FailAttempt(topic string) error {
	return s.update(topic, func(t *Topic) {
		if t.Attempt != nil {
			a := *t.Attempt
			a.Status = "failed"
			t.Attempt = &a
		}
	})
}

func (s *Store) update(topic string, fn func(*Topic)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.topics)
	t := next[topic]
	fn(&t)
	next[topic] = t
	if err := s.write(next); err != nil {
		return err
	}
	s.topics = next
	return nil
}

func (s *Store) write(topics map[string]Topic) error {
	data, err := json.MarshalIndent(file{schemaVersion, topics}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp") // CreateTemp 固定使用 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
