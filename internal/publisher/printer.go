package publisher

import (
	"fmt"
	"io"
	"strings"

	"github.com/shellus/deployhub/internal/protocol"
)

// printer 逐行输出并附加主机前缀；前缀同时使日志无法在行首伪造 CI 工作流指令。
type printer struct {
	out      io.Writer
	partial  map[string]string
	order    []string
	statuses map[string]string
}

func newPrinter(out io.Writer) *printer {
	return &printer{out: out, partial: map[string]string{}, statuses: map[string]string{}}
}

func (p *printer) print(s *protocol.PublicationSnapshot, offset int64) {
	for _, r := range s.Receipts {
		if r.Status == protocol.StatusRunning && p.statuses[r.HostID] != r.Status {
			p.line(r.HostID, "开始部署")
		}
		p.statuses[r.HostID] = r.Status
	}
	for _, c := range s.Logs {
		if gap := c.Offset - offset; gap > 0 {
			p.line(c.HostID, fmt.Sprintf("[中继已省略 %d 字节日志]", gap))
		}
		offset = c.Offset + int64(len(c.Text))
		p.write(c.HostID, c.Text)
	}
}

func (p *printer) write(host, text string) {
	if _, ok := p.partial[host]; !ok {
		p.order = append(p.order, host)
	}
	lines := strings.Split(p.partial[host]+text, "\n")
	for _, l := range lines[:len(lines)-1] {
		p.line(host, l)
	}
	p.partial[host] = lines[len(lines)-1]
}

func (p *printer) line(host, text string) {
	// 进度条类输出只保留最后一次刷新，避免裸 \r 造成行首内容
	text = strings.TrimRight(text, "\r")
	text = text[strings.LastIndexByte(text, '\r')+1:]
	fmt.Fprintf(p.out, "[%s] %s\n", host, text)
}

func (p *printer) flush() {
	for _, h := range p.order {
		if p.partial[h] != "" {
			p.line(h, p.partial[h])
			p.partial[h] = ""
		}
	}
}
