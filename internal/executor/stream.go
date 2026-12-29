package executor

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	liveBytes     = 512 << 10
	tailBytes     = 448 << 10
	chunkBytes    = 8 << 10
	flushInterval = 300 * time.Millisecond
)

// Stream 把终端输出切成 UTF-8 分片实时上报。超过 512 KiB 后停止实时上报，
// 仅在内存中滚动保留末尾 448 KiB，结束时补发，避免失控输出占满内存与中继存储。
type Stream struct {
	mu      sync.Mutex
	emit    func(string)
	pending []byte
	tail    []byte
	live    int
	dropped int
	last    []byte // 末尾输出，用于错误摘要
	stop    chan struct{}
	done    chan struct{}
}

func NewStream(emit func(string)) *Stream {
	s := &Stream{emit: emit, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(flushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.mu.Lock()
				s.flush(false)
				s.mu.Unlock()
			case <-s.stop:
				return
			}
		}
	}()
	return s
}

func (s *Stream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p)
	s.last = keepTail(append(s.last, p...), 2048)
	if room := liveBytes - s.live; room > 0 {
		head := p[:min(room, len(p))]
		p = p[len(head):]
		s.live += len(head)
		s.pending = append(s.pending, head...)
		if len(s.pending) >= chunkBytes {
			s.flush(false)
		}
		if s.live == liveBytes {
			s.flush(false)
			s.emit("\n[输出超过 512 KiB，暂停实时回传，结束后补发末尾部分]\n")
		}
	}
	if len(p) > 0 {
		s.tail = append(s.tail, p...)
		if len(s.tail) > 2*tailBytes {
			s.trimTail()
		}
	}
	return n, nil
}

func (s *Stream) trimTail() {
	kept := keepTail(s.tail, tailBytes)
	s.dropped += len(s.tail) - len(kept)
	s.tail = kept
}

// Close 发送全部剩余输出，返回末尾输出摘要（不超过 2048 字节）。
func (s *Stream) Close() string {
	close(s.stop)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trimTail()
	if s.dropped > 0 {
		s.flush(true)
		s.emit(fmt.Sprintf("[已省略 %d 字节]\n", s.dropped))
	}
	s.pending = append(s.pending, s.tail...)
	s.tail = nil
	s.flush(true)
	return strings.TrimSpace(strings.ToValidUTF8(string(s.last), ""))
}

// flush 按 UTF-8 边界切片；final 为 false 时把末尾不完整字符留到下次。
func (s *Stream) flush(final bool) {
	for len(s.pending) > 0 {
		n := min(len(s.pending), chunkBytes)
		if n < len(s.pending) || !final {
			n = runeBoundary(s.pending[:n])
		}
		if n == 0 {
			return
		}
		s.emit(string(bytes.ToValidUTF8(s.pending[:n], []byte("\uFFFD"))))
		s.pending = s.pending[n:]
	}
	s.pending = nil
}

// runeBoundary 返回去除末尾不完整 UTF-8 序列后的长度。
func runeBoundary(b []byte) int {
	for i := 1; i <= utf8.UTFMax && i <= len(b); i++ {
		c := b[len(b)-i]
		if utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return len(b) - i
			}
			return len(b)
		}
	}
	return len(b)
}

func keepTail(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	b = b[len(b)-n:]
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return bytes.Clone(b)
}
