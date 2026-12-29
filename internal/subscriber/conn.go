package subscriber

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"github.com/shellus/deployhub/internal/protocol"
)

const (
	maxBackoff     = 60 * time.Second
	stableSession  = 60 * time.Second
	ioTimeout      = 20 * time.Second
	proxyAfter     = 3 // 直连连续失败该次数后开始尝试回退代理
	readLimitBytes = 16 << 20
)

func (s *Subscriber) connectLoop(ctx context.Context) {
	backoff := s.opts.MinBackoff
	failures := 0
	for ctx.Err() == nil {
		// 达到阈值后直连与代理交替尝试，直连恢复时能自动切回
		proxy := ""
		if s.cfg.WSFallbackProxyURL != "" && failures >= proxyAfter && (failures-proxyAfter)%2 == 0 {
			proxy = s.cfg.WSFallbackProxyURL
		}
		began := time.Now()
		welcomed, err := s.session(ctx, proxy)
		if ctx.Err() != nil {
			return
		}
		if welcomed {
			failures = 0
			if time.Since(began) > stableSession {
				backoff = s.opts.MinBackoff
			}
		} else {
			failures++
		}
		delay := backoff
		if websocket.CloseStatus(err) == protocol.CloseReplaced {
			s.log.Warn("连接被使用相同 host_id 的另一实例取代，请检查是否重复部署守护端")
			delay = maxBackoff / 2
		}
		delay = time.Duration(float64(delay) * (0.8 + 0.4*rand.Float64()))
		s.log.Warn("与中继总台的连接断开", "err", err, "retry_in", delay.Round(time.Millisecond))
		backoff = min(backoff*2, maxBackoff)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func (s *Subscriber) session(parent context.Context, proxy string) (welcomed bool, err error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)

	conn, err := s.dial(ctx, proxy)
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(readLimitBytes)

	if err := writeJSON(ctx, conn, s.hello()); err != nil {
		return false, err
	}
	welcomeCtx, stopWait := context.WithTimeout(ctx, ioTimeout)
	welcome, err := readFrame(welcomeCtx, conn)
	stopWait()
	if err != nil {
		return false, fmt.Errorf("等待 welcome: %w", err)
	}
	if welcome == nil || welcome.Type != "welcome" {
		return false, errors.New("首帧不是 welcome")
	}
	s.log.Info("已连接中继总台", "via_proxy", proxy != "", "retained", len(welcome.Retained))
	s.resume(welcome.Receipts)
	for _, r := range welcome.Retained {
		s.onRetained(r)
	}

	pongs := make(chan struct{}, 1)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		s.writeLoop(ctx, cancel, conn, pongs)
	}()
	// 旧写循环必须先退出，否则可能取走新会话的待发帧
	defer func() {
		cancel(nil)
		<-writerDone
	}()
	for {
		frame, err := readFrame(ctx, conn)
		if err != nil {
			if parent.Err() != nil {
				conn.Close(websocket.StatusNormalClosure, "")
			} else if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
			return true, err
		}
		switch {
		case frame == nil:
			select {
			case pongs <- struct{}{}:
			default:
			}
		case frame.Type == "publish":
			s.onPublish(frame.Release)
		case frame.Type == "receipt_ack":
			s.onAck(frame.AttemptID)
		}
	}
}

func (s *Subscriber) writeLoop(ctx context.Context, cancel context.CancelCauseFunc, conn *websocket.Conn, pongs <-chan struct{}) {
	ping := time.NewTicker(s.opts.PingInterval)
	defer ping.Stop()
	var pongDeadline <-chan time.Time
	s.signal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pongs:
			pongDeadline = nil
		case <-pongDeadline:
			cancel(errors.New("保活超时"))
			return
		case <-ping.C:
			// 必须是文本帧 "ping"，由 Durable Object 边缘自动应答而不唤醒实例
			if err := write(ctx, conn, []byte("ping")); err != nil {
				cancel(err)
				return
			}
			if pongDeadline == nil {
				pongDeadline = time.After(ioTimeout)
			}
		case <-s.wake:
			if f := s.nextFrame(); f != nil {
				if err := writeJSON(ctx, conn, f); err != nil {
					cancel(err)
					return
				}
				s.signal() // 逐帧让出，保证大量日志期间仍能按时保活
			}
		}
	}
}

func (s *Subscriber) dial(ctx context.Context, proxy string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, err
		}
		transport.Proxy = http.ProxyURL(u)
	}
	ua := "deployhub"
	if s.opts.AppVersion != "" {
		ua = "deployhub/" + s.opts.AppVersion
	}
	conn, res, err := websocket.Dial(ctx, s.cfg.ServerURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
		HTTPHeader: http.Header{
			"X-Deployhub-Host": {s.cfg.HostID},
			"Authorization":    {"Bearer " + s.cfg.HostToken},
			"User-Agent":       {ua},
		},
	})
	if err != nil && res != nil && res.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("中继总台拒绝鉴权，请核对 host_id 与 host_token")
	}
	return conn, err
}

// readFrame 读取一帧；保活应答返回 nil。
func readFrame(ctx context.Context, conn *websocket.Conn) (*protocol.HubFrame, error) {
	_, data, err := conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if string(data) == "pong" {
		return nil, nil
	}
	var f protocol.HubFrame
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("无法解析下发帧: %w", err)
	}
	return &f, nil
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return write(ctx, conn, data)
}

func write(ctx context.Context, conn *websocket.Conn, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, data)
}
