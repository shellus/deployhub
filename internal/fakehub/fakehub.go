// Package fakehub 是仅供测试使用的内存版中继总台，实现协议中端到端测试所需的子集。
package fakehub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/shellus/deployhub/internal/protocol"
)

type receipt struct {
	protocol.ReceiptView
	attemptID string
	lastSeq   int
}

type publication struct {
	protocol.Publication
	logs     []protocol.LogChunk
	logBytes int64
	receipts map[string]*receipt
}

type host struct {
	conn  *websocket.Conn
	hello protocol.Hello
}

type Hub struct {
	*httptest.Server
	PublishToken string
	HostTokens   map[string]string

	mu       sync.Mutex
	pubs     map[string]*publication
	retained map[string]protocol.Release
	hosts    map[string]*host
	known    map[string]protocol.Hello
}

func New(publishToken string, hostTokens map[string]string) *Hub {
	h := &Hub{
		PublishToken: publishToken, HostTokens: hostTokens,
		pubs: map[string]*publication{}, retained: map[string]protocol.Release{},
		hosts: map[string]*host{}, known: map[string]protocol.Hello{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", h.ws)
	mux.HandleFunc("POST /api/v1/publications", h.auth(h.create))
	mux.HandleFunc("GET /api/v1/publications/{id}", h.auth(h.read))
	mux.HandleFunc("GET /api/v1/status", h.auth(h.status))
	h.Server = httptest.NewServer(mux)
	return h
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Hub) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+h.PublishToken {
			reply(w, 401, map[string]any{"error": map[string]string{"code": "unauthorized", "message": "令牌无效"}})
			return
		}
		next(w, r)
	}
}

func (h *Hub) create(w http.ResponseWriter, r *http.Request) {
	var req protocol.PublishRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, 400, map[string]any{})
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	topic := protocol.Topic(req.Branch, req.App)
	id := fmt.Sprintf("pub_%d", len(h.pubs)+1)
	p := &publication{
		Publication: protocol.Publication{ID: id, Topic: topic, Branch: req.Branch, App: req.App, Version: req.Version, Status: protocol.StatusNoSubscribers, TargetHosts: []string{}},
		receipts:    map[string]*receipt{},
	}
	h.pubs[id] = p
	rel := protocol.Release{PublicationID: id, Topic: topic, Branch: req.Branch, App: req.App, Version: req.Version, Message: req.Message, Author: req.Author, Metadata: req.Metadata, Actor: "token:test"}
	h.retained[topic] = rel
	for hostID, c := range h.hosts {
		if !slices.Contains(c.hello.Subscriptions, topic) {
			continue
		}
		p.Status = protocol.StatusRunning
		p.TargetHosts = append(p.TargetHosts, hostID)
		p.receipts[hostID] = &receipt{ReceiptView: protocol.ReceiptView{HostID: hostID, Targeted: true, Status: protocol.StatusPending}}
		send(c.conn, struct {
			Type string `json:"type"`
			protocol.Release
		}{"publish", rel})
	}
	reply(w, 201, map[string]any{"publication": p.Publication})
}

func (h *Hub) read(w http.ResponseWriter, r *http.Request) {
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	deadline := time.Now().Add(time.Second)
	for {
		h.mu.Lock()
		p := h.pubs[r.PathValue("id")]
		if p != nil && p.Status == protocol.StatusRunning && p.logBytes <= offset && time.Now().Before(deadline) {
			h.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		defer h.mu.Unlock()
		if p == nil {
			reply(w, 404, map[string]any{})
			return
		}
		out := protocol.PublicationSnapshot{Publication: p.Publication, NextOffset: p.logBytes, LogBytes: p.logBytes}
		for _, c := range p.logs {
			if c.Offset >= offset {
				out.Logs = append(out.Logs, c)
			}
		}
		for _, rc := range p.receipts {
			out.Receipts = append(out.Receipts, rc.ReceiptView)
		}
		reply(w, 200, out)
		return
	}
}

func (h *Hub) status(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var st protocol.Status
	for id, k := range h.known {
		_, online := h.hosts[id]
		st.Hosts = append(st.Hosts, protocol.HostStatus{HostID: id, Online: online, AppVersion: k.AppVersion, Subscriptions: k.Subscriptions, Baselines: k.Baselines})
	}
	for topic, rel := range h.retained {
		st.Topics = append(st.Topics, protocol.TopicStatus{Topic: topic, Version: rel.Version})
	}
	reply(w, 200, st)
}

func (h *Hub) ws(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("X-Deployhub-Host")
	if want := h.HostTokens[id]; want == "" || r.Header.Get("Authorization") != "Bearer "+want {
		w.WriteHeader(401)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if c := h.hosts[id]; c != nil && c.conn == conn {
			delete(h.hosts, id)
		}
	}()
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		if string(data) == "ping" {
			_ = conn.Write(context.Background(), websocket.MessageText, []byte("pong"))
			continue
		}
		var kind struct{ Type string }
		_ = json.Unmarshal(data, &kind)
		h.mu.Lock()
		switch {
		case kind.Type == "hello":
			var hello protocol.Hello
			_ = json.Unmarshal(data, &hello)
			h.onHello(id, conn, hello)
		case kind.Type == "baselines":
			var b protocol.Baselines
			_ = json.Unmarshal(data, &b)
			for t, v := range b.Baselines {
				h.known[id].Baselines[t] = v
			}
		case strings.HasPrefix(kind.Type, "receipt_"):
			var f protocol.Receipt
			_ = json.Unmarshal(data, &f)
			h.onReceipt(id, conn, f)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) onHello(id string, conn *websocket.Conn, hello protocol.Hello) {
	if old := h.hosts[id]; old != nil {
		go old.conn.Close(protocol.CloseReplaced, "replaced")
	}
	h.hosts[id] = &host{conn, hello}
	h.known[id] = hello
	retained, progress := []protocol.Release{}, []protocol.ReceiptProgress{}
	for _, t := range hello.Subscriptions {
		rel, ok := h.retained[t]
		if !ok {
			continue
		}
		p := h.pubs[rel.PublicationID]
		rc := p.receipts[id]
		rel.AwaitingReceipt = p.Status == protocol.StatusRunning && rc != nil && !terminal(rc.Status) && !slices.Contains(hello.ActivePublications, p.ID)
		retained = append(retained, rel)
	}
	for _, pubID := range hello.ActivePublications {
		if p := h.pubs[pubID]; p != nil && p.receipts[id] != nil {
			rc := p.receipts[id]
			progress = append(progress, protocol.ReceiptProgress{PublicationID: pubID, AttemptID: rc.attemptID, LastSeq: rc.lastSeq})
		}
	}
	send(conn, map[string]any{"type": "welcome", "retained": retained, "receipts": progress})
}

func (h *Hub) onReceipt(id string, conn *websocket.Conn, f protocol.Receipt) {
	p := h.pubs[f.PublicationID]
	rc := p.receipts[id]
	if rc == nil {
		rc = &receipt{ReceiptView: protocol.ReceiptView{HostID: id}}
		p.receipts[id] = rc
	}
	if rc.attemptID != f.AttemptID {
		rc.attemptID, rc.lastSeq = f.AttemptID, 0
	}
	if f.Seq > rc.lastSeq {
		rc.lastSeq = f.Seq
		switch f.Type {
		case "receipt_start":
			rc.Status = protocol.StatusRunning
		case "receipt_log":
			p.logs = append(p.logs, protocol.LogChunk{HostID: id, Offset: p.logBytes, Text: f.Chunk})
			p.logBytes += int64(len(f.Chunk))
		case "receipt_done":
			rc.Status, rc.ExitCode, rc.Detail = f.Status, &f.ExitCode, f.Detail
			if f.Status == protocol.StatusSucceeded {
				h.known[id].Baselines[f.Topic] = f.Version
			}
			h.settle(p)
		}
	}
	if f.Type == "receipt_done" {
		send(conn, map[string]any{"type": "receipt_ack", "publication_id": f.PublicationID, "attempt_id": f.AttemptID})
	}
}

func (h *Hub) settle(p *publication) {
	if p.Status != protocol.StatusRunning {
		return
	}
	result := protocol.StatusSucceeded
	for _, rc := range p.receipts {
		if rc.Targeted && !terminal(rc.Status) {
			return
		}
		if rc.Targeted && rc.Status == protocol.StatusFailed {
			result = protocol.StatusFailed
		}
	}
	p.Status = result
}

func terminal(s string) bool {
	return s == protocol.StatusSucceeded || s == protocol.StatusFailed || s == protocol.StatusSkipped
}

func send(conn *websocket.Conn, v any) {
	data, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageText, data)
}
