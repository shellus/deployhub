// Package protocol 定义与中继总台通信的协议模型及标识符校验，契约见 docs/dev-spec/protocol.md。
package protocol

import (
	"regexp"
	"strings"
)

var (
	branchRE  = regexp.MustCompile(`^[a-zA-Z0-9._/-]{1,64}$`)
	appRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	versionRE = regexp.MustCompile(`^[a-zA-Z0-9._+-]{1,64}$`)
)

func ValidBranch(s string) bool {
	return branchRE.MatchString(s) && !strings.Contains(s, "..") && !strings.HasPrefix(s, "/") && !strings.HasSuffix(s, "/")
}
func ValidApp(s string) bool     { return appRE.MatchString(s) }
func ValidVersion(s string) bool { return versionRE.MatchString(s) }
func ValidHostID(s string) bool  { return appRE.MatchString(s) }

func Topic(branch, app string) string { return branch + "/" + app }

const (
	StatusPending       = "pending"
	StatusRunning       = "running"
	StatusSucceeded     = "succeeded"
	StatusFailed        = "failed"
	StatusSkipped       = "skipped"
	StatusNoSubscribers = "no_subscribers"
)

// CloseReplaced 表示同一 host_id 的新连接取代了当前连接。
const CloseReplaced = 4000

// Release 是 publish 帧与保留版本共有的版本更新宣告。
type Release struct {
	PublicationID   string         `json:"publication_id"`
	Topic           string         `json:"topic"`
	Branch          string         `json:"branch"`
	App             string         `json:"app"`
	Version         string         `json:"version"`
	Message         string         `json:"message"`
	Author          string         `json:"author"`
	Actor           string         `json:"actor,omitempty"`
	Metadata        map[string]any `json:"metadata"`
	AwaitingReceipt bool           `json:"awaiting_receipt,omitempty"`
}

// Valid 在宿主机侧重新校验标识符，不信任中继总台下发的内容。
func (r Release) Valid() bool {
	return r.PublicationID != "" && ValidBranch(r.Branch) && ValidApp(r.App) && ValidVersion(r.Version) &&
		r.Topic == Topic(r.Branch, r.App)
}

type Hello struct {
	Type               string            `json:"type"`
	AppVersion         string            `json:"app_version"`
	Subscriptions      []string          `json:"subscriptions"`
	Baselines          map[string]string `json:"baselines"`
	ActivePublications []string          `json:"active_publications"`
}

type Baselines struct {
	Type      string            `json:"type"`
	Baselines map[string]string `json:"baselines"`
}

// Receipt 覆盖 receipt_start / receipt_log / receipt_done 三种帧。
type Receipt struct {
	Type          string `json:"type"`
	PublicationID string `json:"publication_id"`
	AttemptID     string `json:"attempt_id"`
	Seq           int    `json:"seq"`
	Topic         string `json:"topic,omitempty"`
	Version       string `json:"version,omitempty"`
	Chunk         string `json:"chunk,omitempty"`
	Status        string `json:"status,omitempty"`
	ExitCode      int    `json:"exit_code"`
	Detail        string `json:"detail,omitempty"`
}

type ReceiptProgress struct {
	PublicationID string `json:"publication_id"`
	AttemptID     string `json:"attempt_id"`
	LastSeq       int    `json:"last_seq"`
}

// HubFrame 是中继总台下发帧的并集，按 Type 取用对应字段。
type HubFrame struct {
	Type string `json:"type"`
	Release
	AttemptID string            `json:"attempt_id"`
	Retained  []Release         `json:"retained"`
	Receipts  []ReceiptProgress `json:"receipts"`
}

type PublishRequest struct {
	Branch   string         `json:"branch"`
	App      string         `json:"app"`
	Version  string         `json:"version"`
	Message  string         `json:"message"`
	Author   string         `json:"author"`
	Metadata map[string]any `json:"metadata"`
	// RejectStale 要求服务端在已发布过 run_id 更大的构建时拒绝本次发布
	RejectStale bool `json:"reject_stale,omitempty"`
}

type Publication struct {
	ID          string   `json:"id"`
	Topic       string   `json:"topic"`
	Branch      string   `json:"branch"`
	App         string   `json:"app"`
	Version     string   `json:"version"`
	Actor       string   `json:"actor"`
	Status      string   `json:"status"`
	TargetHosts []string `json:"target_hosts"`
	CreatedAt   int64    `json:"created_at"`
	CompletedAt *int64   `json:"completed_at"`
}

type ReceiptView struct {
	HostID   string `json:"host_id"`
	Targeted bool   `json:"targeted"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	Detail   string `json:"detail"`
}

type LogChunk struct {
	HostID string `json:"host_id"`
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}

type PublicationSnapshot struct {
	Publication Publication   `json:"publication"`
	Receipts    []ReceiptView `json:"receipts"`
	Logs        []LogChunk    `json:"logs"`
	NextOffset  int64         `json:"next_offset"`
	LogBytes    int64         `json:"log_bytes"`
}

type HostStatus struct {
	HostID        string            `json:"host_id"`
	Online        bool              `json:"online"`
	LastSeenAt    int64             `json:"last_seen_at"`
	AppVersion    string            `json:"app_version"`
	Subscriptions []string          `json:"subscriptions"`
	Baselines     map[string]string `json:"baselines"`
}

type LastReceipt struct {
	PublicationID string `json:"publication_id"`
	Version       string `json:"version"`
	Status        string `json:"status"`
	ExitCode      *int   `json:"exit_code"`
}

type TopicHost struct {
	HostID          string       `json:"host_id"`
	Online          bool         `json:"online"`
	BaselineVersion *string      `json:"baseline_version"`
	InSync          bool         `json:"in_sync"`
	LastReceipt     *LastReceipt `json:"last_receipt"`
}

type TopicStatus struct {
	Topic     string      `json:"topic"`
	Version   string      `json:"version"`
	Message   string      `json:"message"`
	Author    string      `json:"author"`
	UpdatedAt int64       `json:"updated_at"`
	Hosts     []TopicHost `json:"hosts"`
}

type Status struct {
	ServerTime int64         `json:"server_time"`
	Hosts      []HostStatus  `json:"hosts"`
	Topics     []TopicStatus `json:"topics"`
}
