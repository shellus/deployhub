// Package subscriber 实现宿主机订阅守护端：保持出站 WebSocket 长连接，
// 按主题串行执行本机白名单命令，并可靠回传部署回执。
package subscriber

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shellus/deployhub/internal/config"
	"github.com/shellus/deployhub/internal/executor"
	"github.com/shellus/deployhub/internal/protocol"
	"github.com/shellus/deployhub/internal/state"
)

const (
	finallyTimeout = 60 * time.Second
	drainAckWait   = 10 * time.Second
	// 同一发布单连续被中断的最大启动次数，防止部署脚本重启守护端自身时无限重跑
	maxStarts = 3
)

type Options struct {
	AppVersion   string
	Logger       *slog.Logger
	PingInterval time.Duration // 默认 45 秒
	MinBackoff   time.Duration // 默认 1 秒
}

type Subscriber struct {
	cfg   *config.Config
	opts  Options
	log   *slog.Logger
	store *state.Store
	subs  map[string]config.Subscription
	slots chan struct{} // 跨主题并发上限

	abort context.Context
	jobs  sync.WaitGroup
	wake  chan struct{}

	mu        sync.Mutex
	queues    map[string]*queue
	outbox    []*attempt
	baselines map[string]string // 待上报的初始基线
	failed    map[string]string // 主题 -> 本进程内已失败的发布单，重连时不自动重试
	draining  bool
}

// queue 保证单主题串行；执行期间只保留最新一条待执行版本。
type queue struct {
	running *protocol.Release
	pending *protocol.Release
}

// attempt 缓存一次执行的全部回执帧，直到中继总台确认完成，以便断线后按 seq 补发。
type attempt struct {
	publicationID string
	id            string
	frames        []protocol.Receipt
	sent          int
}

func New(cfg *config.Config, store *state.Store, opts Options) *Subscriber {
	if opts.PingInterval == 0 {
		opts.PingInterval = 45 * time.Second
	}
	if opts.MinBackoff == 0 {
		opts.MinBackoff = time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Subscriber{
		cfg: cfg, opts: opts, log: opts.Logger, store: store,
		subs:      map[string]config.Subscription{},
		slots:     make(chan struct{}, cfg.MaxParallel),
		wake:      make(chan struct{}, 1),
		queues:    map[string]*queue{},
		baselines: map[string]string{},
		failed:    map[string]string{},
	}
	for _, sub := range cfg.Subscriptions {
		s.subs[sub.Topic()] = sub
	}
	return s
}

// Run 持续运行直至 stop 取消：届时不再开始新的执行，等待执行中的部署完成并送达回执。
// abort 取消时立即中止执行中的命令。
func (s *Subscriber) Run(stop, abort context.Context) {
	s.abort = abort
	connCtx, disconnect := context.WithCancel(context.Background())
	connected := make(chan struct{})
	go func() {
		defer close(connected)
		s.connectLoop(connCtx)
	}()

	<-stop.Done()
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()
	s.log.Info("正在退出，等待执行中的部署完成")
	s.jobs.Wait()
	deadline := time.Now().Add(drainAckWait)
	for s.outboxLen() > 0 && time.Now().Before(deadline) && abort.Err() == nil {
		time.Sleep(50 * time.Millisecond)
	}
	disconnect()
	<-connected
}

func (s *Subscriber) outboxLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.outbox)
}

// onRetained 处理重连时下发的保留版本：与本机基线比对，决定跳过、登记初始基线或追平。
func (s *Subscriber) onRetained(r protocol.Release) {
	sub, ok := s.accept(r)
	if !ok {
		return
	}
	if r.AwaitingReceipt {
		s.enqueue(r)
		return
	}
	t, known := s.store.Get(r.Topic)
	s.mu.Lock()
	alreadyFailed := s.failed[r.Topic] == r.PublicationID
	s.mu.Unlock()
	switch {
	case t.LastVersion == r.Version:
	case alreadyFailed:
		s.log.Warn("保留版本此前执行失败，等待重新发布或重启守护端后重试", "topic", r.Topic, "version", r.Version)
	case !known && sub.InitialSync == config.InitialSyncSkip:
		if err := s.store.SetDeployed(r.Topic, r.Version, r.PublicationID); err != nil {
			s.log.Error("写入初始基线失败", "topic", r.Topic, "err", err)
			return
		}
		s.log.Info("首次订阅，登记初始基线而不部署", "topic", r.Topic, "version", r.Version)
		s.mu.Lock()
		s.baselines[r.Topic] = r.Version
		s.mu.Unlock()
		s.signal()
	default:
		s.log.Info("发现遗漏的版本，开始追平", "topic", r.Topic, "from", t.LastVersion, "to", r.Version)
		s.enqueue(r)
	}
}

func (s *Subscriber) onPublish(r protocol.Release) {
	if _, ok := s.accept(r); ok {
		s.enqueue(r)
	}
}

func (s *Subscriber) accept(r protocol.Release) (config.Subscription, bool) {
	sub, ok := s.subs[r.Topic]
	if !ok || !r.Valid() {
		s.log.Warn("忽略不合规或未订阅的发布", "publication_id", r.PublicationID)
		return sub, false
	}
	return sub, true
}

func (s *Subscriber) enqueue(r protocol.Release) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return // 中继总台会在下次 hello 时重新下发
	}
	q := s.queues[r.Topic]
	if q == nil {
		q = &queue{}
		s.queues[r.Topic] = q
	}
	if q.running == nil {
		q.running = &r
		s.jobs.Go(func() { s.work(q) })
		return
	}
	if q.running.PublicationID == r.PublicationID || (q.pending != nil && q.pending.PublicationID == r.PublicationID) {
		return
	}
	if old := q.pending; old != nil {
		s.newAttemptLocked(old.PublicationID).push(s, protocol.Receipt{
			Type: "receipt_done", Topic: old.Topic, Version: old.Version,
			Status: protocol.StatusSkipped, Detail: "排队期间已被更新的版本取代",
		})
	}
	q.pending = &r
}

func (s *Subscriber) work(q *queue) {
	for {
		s.mu.Lock()
		r := q.running
		s.mu.Unlock()

		s.slots <- struct{}{}
		s.mu.Lock()
		draining := s.draining
		s.mu.Unlock()
		if !draining {
			s.deploy(*r)
		}
		<-s.slots

		s.mu.Lock()
		q.running, q.pending = q.pending, nil
		finished := q.running == nil || s.draining
		if finished {
			q.running = nil
		}
		s.mu.Unlock()
		if finished {
			return
		}
	}
}

func (s *Subscriber) deploy(r protocol.Release) {
	sub := s.subs[r.Topic]
	log := s.log.With("topic", r.Topic, "version", r.Version, "publication_id", r.PublicationID)

	s.mu.Lock()
	a := s.newAttemptLocked(r.PublicationID)
	s.mu.Unlock()
	push := func(f protocol.Receipt) {
		s.mu.Lock()
		defer s.mu.Unlock()
		a.push(s, f)
	}
	finish := func(status string, code int, detail string) {
		push(protocol.Receipt{Type: "receipt_done", Topic: r.Topic, Version: r.Version, Status: status, ExitCode: code, Detail: detail})
	}
	markFailed := func() {
		s.mu.Lock()
		s.failed[r.Topic] = r.PublicationID
		s.mu.Unlock()
		if err := s.store.FailAttempt(r.Topic); err != nil {
			log.Error("写入状态失败", "err", err)
		}
	}

	if t, _ := s.store.Get(r.Topic); t.LastVersion == r.Version {
		log.Info("版本已部署，跳过")
		finish(protocol.StatusSkipped, 0, "该版本已部署")
		return
	}
	starts, err := s.store.BeginAttempt(r.Topic, r.Version, r.PublicationID)
	if err != nil {
		log.Error("无法写入状态文件，拒绝执行", "err", err)
		finish(protocol.StatusFailed, 1, "宿主机无法写入状态文件")
		return
	}
	if starts > maxStarts {
		log.Error("执行连续被守护端重启中断，不再重试", "starts", starts-1)
		markFailed()
		finish(protocol.StatusFailed, 1, fmt.Sprintf("执行连续 %d 次被守护端重启中断", maxStarts))
		return
	}

	log.Info("开始部署")
	push(protocol.Receipt{Type: "receipt_start"})
	env := s.releaseEnv(r)
	stream := executor.NewStream(func(chunk string) { push(protocol.Receipt{Type: "receipt_log", Chunk: chunk}) })
	res := executor.Chain(s.abort, sub.WorkingDir, sub.Exec, env, sub.Timeout(), stream)
	tail := stream.Close()

	status := protocol.StatusSucceeded
	if res.OK() {
		log.Info("部署成功")
		if err := s.store.SetDeployed(r.Topic, r.Version, r.PublicationID); err != nil {
			log.Error("部署已成功但基线写入失败，重连后可能重复执行", "err", err)
		}
	} else {
		status = protocol.StatusFailed
		log.Error("部署失败", "exit_code", res.ExitCode, "step", res.FailedIndex, "error", res.Error)
		markFailed()
	}
	s.runFinally(sub, env, status, res, tail, log)
	finish(status, res.ExitCode, res.Error)
}

func (s *Subscriber) runFinally(sub config.Subscription, env []string, status string, res executor.Result, tail string, log *slog.Logger) {
	if strings.TrimSpace(sub.Finally) == "" {
		return
	}
	failedIndex, reason := "", ""
	if !res.OK() {
		failedIndex = strconv.Itoa(res.FailedIndex)
		reason = strings.TrimSpace(res.Error + "\n" + tail)
		if runes := []rune(reason); len(runes) > 2048 {
			reason = string(runes[:2048])
		}
	}
	env = append(env[:len(env):len(env)],
		"DEPLOYHUB_EXEC_STATUS="+status,
		"DEPLOYHUB_EXEC_EXIT_CODE="+strconv.Itoa(res.ExitCode),
		"DEPLOYHUB_EXEC_FAILED_INDEX="+failedIndex,
		"DEPLOYHUB_EXEC_TOTAL="+strconv.Itoa(len(sub.Exec)),
		"DEPLOYHUB_EXEC_ERROR="+envSafe(reason),
	)
	var out strings.Builder
	stream := executor.NewStream(func(chunk string) { out.WriteString(chunk) })
	hook := executor.Chain(s.abort, sub.WorkingDir, []string{sub.Finally}, env, finallyTimeout, stream)
	stream.Close()
	if hook.OK() {
		log.Info("收尾钩子完成", "output", out.String())
	} else {
		log.Warn("收尾钩子失败", "exit_code", hook.ExitCode, "error", hook.Error, "output", out.String())
	}
}

func (s *Subscriber) releaseEnv(r protocol.Release) []string {
	metadata, err := json.Marshal(r.Metadata)
	if err != nil || r.Metadata == nil {
		metadata = []byte("{}")
	}
	return []string{
		"DEPLOYHUB_PUBLICATION_ID=" + envSafe(r.PublicationID),
		"DEPLOYHUB_TOPIC=" + r.Topic,
		"DEPLOYHUB_BRANCH=" + r.Branch,
		"DEPLOYHUB_APP=" + r.App,
		"DEPLOYHUB_VERSION=" + r.Version,
		"DEPLOYHUB_MESSAGE=" + envSafe(r.Message),
		"DEPLOYHUB_AUTHOR=" + envSafe(r.Author),
		"DEPLOYHUB_ACTOR=" + envSafe(r.Actor),
		"DEPLOYHUB_METADATA_JSON=" + string(metadata),
		"DEPLOYHUB_HOST_ID=" + s.cfg.HostID,
	}
}

// envSafe 去除 NUL，否则子进程无法启动。
func envSafe(v string) string { return strings.ReplaceAll(v, "\x00", "") }

// ---- 回执发件箱 ----

func (s *Subscriber) newAttemptLocked(publicationID string) *attempt {
	a := &attempt{publicationID: publicationID, id: rand.Text()}
	s.outbox = append(s.outbox, a)
	return a
}

func (a *attempt) push(s *Subscriber, f protocol.Receipt) {
	f.PublicationID, f.AttemptID, f.Seq = a.publicationID, a.id, len(a.frames)+1
	a.frames = append(a.frames, f)
	s.signal()
}

func (s *Subscriber) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// nextFrame 取出下一条待发送帧；没有时返回 nil。
func (s *Subscriber) nextFrame() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.baselines) > 0 {
		f := protocol.Baselines{Type: "baselines", Baselines: s.baselines}
		s.baselines = map[string]string{}
		return f
	}
	for _, a := range s.outbox {
		if a.sent < len(a.frames) {
			a.sent++
			return a.frames[a.sent-1]
		}
	}
	return nil
}

func (s *Subscriber) onAck(attemptID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.outbox {
		if a.id == attemptID {
			s.outbox = append(s.outbox[:i:i], s.outbox[i+1:]...)
			return
		}
	}
}

func (s *Subscriber) hello() protocol.Hello {
	h := protocol.Hello{Type: "hello", AppVersion: s.opts.AppVersion, Baselines: map[string]string{}, ActivePublications: []string{}}
	for topic := range s.subs {
		h.Subscriptions = append(h.Subscriptions, topic)
		if t, _ := s.store.Get(topic); t.LastVersion != "" {
			h.Baselines[topic] = t.LastVersion
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			h.ActivePublications = append(h.ActivePublications, id)
		}
	}
	for _, a := range s.outbox {
		add(a.publicationID)
	}
	for _, q := range s.queues {
		for _, r := range []*protocol.Release{q.running, q.pending} {
			if r != nil {
				add(r.PublicationID)
			}
		}
	}
	return h
}

// resume 依据中继总台已收到的 seq 重置各执行的发送进度。
func (s *Subscriber) resume(progress []protocol.ReceiptProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.outbox {
		a.sent = 0
		for _, p := range progress {
			if p.AttemptID == a.id {
				a.sent = min(p.LastSeq, len(a.frames))
				// 完成帧必须重发一次才能取得确认
				if a.sent > 0 && a.frames[a.sent-1].Type == "receipt_done" {
					a.sent--
				}
			}
		}
	}
}
