package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Persistence 是会话日志持久化后端接口（backend 可换）。
// 数据库（SQLite / Postgres）等重后端由业务层实现并注入，SDK 不内置。
type Persistence interface {
	SaveHeader(id string, h Header) error
	Append(id string, ev Event) error
	Load(id string) ([]Event, error)
	Close() error
}

// Header 是日志文件首行的会话元信息。
//
// Title / Cwd 供宿主做会话索引（列表、按项目分组）用；ParentID / SeedSeq
// 为 fork（从某条消息分叉）预留。不适用时省略（omitempty）。
type Header struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Title     string    `json:"title,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	ParentID  string    `json:"parentId,omitempty"`
	SeedSeq   int64     `json:"seedSeq,omitempty"`
}

// JSONL 是轻量默认后端：每会话一个 .jsonl 文件，
// 首行 Header、逐行事件追加写；容忍尾部半行（崩溃时最后一条写一半）。
type JSONL struct {
	dir string
}

// NewJSONL 创建 JSONL 后端，dir 不存在时自动创建。
func NewJSONL(dir string) (*JSONL, error) {
	if dir == "" {
		return nil, fmt.Errorf("session: JSONL 目录为空")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("session: 创建日志目录: %w", err)
	}
	return &JSONL{dir: dir}, nil
}

func (j *JSONL) path(id string) string {
	return filepath.Join(j.dir, id+".jsonl")
}

// Exists 报告会话日志文件是否存在。
//
// 宿主用它区分「会话不存在」（该返回 404）和「空会话」——Restore 对不存在
// 的会话返回空会话而不报错，产品层需要自己先问一句。
func (j *JSONL) Exists(id string) bool {
	_, err := os.Stat(j.path(id))
	return err == nil
}

// LoadHeader 读取日志首行的会话元信息（与 Load 的跳首行规则对称）。
//
// 文件不存在 / 空文件 / 首行损坏都返回错误，语义由调用方决定
// （先 Exists 再 LoadHeader 是宿主的典型顺序）。
func (j *JSONL) LoadHeader(id string) (Header, error) {
	f, err := os.Open(j.path(id))
	if err != nil {
		return Header{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return Header{}, fmt.Errorf("session: 日志 %s 首行缺失（空文件或只有半行）", id)
	}
	var h Header
	if err := json.Unmarshal([]byte(sc.Text()), &h); err != nil {
		return Header{}, fmt.Errorf("session: 日志 %s 首行损坏: %w", id, err)
	}
	return h, nil
}

// SaveHeader 写入日志首行元信息；文件已存在时不重复写。
func (j *JSONL) SaveHeader(id string, h Header) error {
	p := j.path(id)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	b, err := encodeLine(h)
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

// Append 追加一行事件并落盘。写失败返回错误，由 Session.Append 落实 fail-fast。
func (j *JSONL) Append(id string, ev Event) error {
	b, err := encodeLine(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(j.path(id), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

// encodeLine 把一条记录编成一行 JSON（含换行）。
//
// **关掉 HTML 转义**：encoding/json 默认会把 & < > 写成 \u0026 之类。JSON 照样
// 合法、解码也正确，但日志是给人读的——模型的 shell 命令里全是 && 和 >，转义
// 之后全是噪声（"cd lab \u0026\u0026 go test"）。
func encodeLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Load 读取事件（跳过首行 Header）。
// 尾部半行（文件不以换行结尾的最后一段，崩溃残留）丢弃；
// 其余行损坏返回错误——日志中段损坏属于异常，不允许静默跳过。
func (j *JSONL) Load(id string) ([]Event, error) {
	data, err := os.ReadFile(j.path(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	lines := strings.Split(string(data), "\n")
	if last := lines[len(lines)-1]; last != "" {
		// 文件不以换行结尾：最后一段是崩溃残留的半行，丢弃
		lines = lines[:len(lines)-1]
	}

	var events []Event
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if i == 0 { // Header
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("session: 日志第 %d 行损坏 %s: %w", i+1, id, err)
		}
		events = append(events, ev)
	}
	return events, nil
}

// Close 释放资源（JSONL 无持有资源，恒为 nil）。
func (j *JSONL) Close() error { return nil }

// Restore 从后端重放事件重建会话，并修复孤儿 turn：
// 日志尾部的 turn/start 没有配对 turn/end 时（崩溃残留），在内存中合成
// turn/end{reason: interrupted} 平衡日志——只补事件，不回写已有日志。
// 会话不存在时返回空会话（不报错）；后续 Append 照常持久化。
func Restore(id string, p Persistence) (*Session, error) {
	events, err := p.Load(id)
	if err != nil {
		return nil, err
	}
	s := New(id, p)
	for _, ev := range events {
		s.seq = ev.Seq
		s.events = append(s.events, ev)
	}
	if s.repairOrphanTurn() {
		ev := Event{Seq: s.seq + 1, Kind: EventTurnEnd, Reason: ReasonInterrupted, Time: time.Now()}
		s.seq = ev.Seq
		s.events = append(s.events, ev)
	}
	return s, nil
}

// repairOrphanTurn 检查日志尾部是否有未配对的 turn/start：从尾部向前，
// 先遇到 turn/end 说明最后一轮完整；先遇到 turn/start 说明孤儿。
func (s *Session) repairOrphanTurn() bool {
	for _, v := range slices.Backward(s.events) {
		switch v.Kind {
		case EventTurnEnd:
			return false
		case EventTurnStart:
			return true
		}
	}
	return false
}

// Open 打开或恢复会话：落盘 dir/<id>.jsonl；文件不存在则新建（写首行
// header）。中断的 turn 由 Restore 合成收尾（孤儿 turn → interrupted）。
//
// 便利入口：宿主说"我要 dir 下 id 这个会话"，框架管建/恢复/收尾。
// 要别的落盘后端（数据库、远端）用 New + Restore 走底层接口。
func Open(dir, id string) (*Session, error) {
	if id == "" {
		return nil, fmt.Errorf("session: 会话 id 不能为空")
	}
	jl, err := NewJSONL(dir)
	if err != nil {
		return nil, err
	}
	// SaveHeader 在文件已存在时不重复写（保住原有的 createdAt）。
	if err := jl.SaveHeader(id, Header{ID: id, CreatedAt: time.Now()}); err != nil {
		return nil, err
	}
	return Restore(id, jl)
}
