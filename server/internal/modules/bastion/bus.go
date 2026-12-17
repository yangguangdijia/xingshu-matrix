package bastion

// bus.go：多实例之间的会话消息总线。
//
// 用途：强制断开立即通知会话所在实例（数据库 kill_requested_at + 租约心跳仍是兜底，最长约 2 秒）；
// 实时旁观把会话输出从所在实例广播给旁观者所在实例。
// 配置了 Redis（d.Redis）时用 Redis pub/sub，否则用 PostgreSQL LISTEN/NOTIFY。
// 消息只在两个固定频道上传递：控制（kill / watch / end）与输出。

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	busCtl = "matrix_bastion_ctl"
	busOut = "matrix_bastion_out"
	// PostgreSQL NOTIFY 负载上限 8000 字节；输出按 4 KiB 原文分片（base64 后约 5.5 KiB）。
	busChunk = 4 << 10
)

type busMsg struct {
	Kind    string `json:"k"`           // kill | watch | end | out | replay
	Session int64  `json:"s"`           // 会话 ID
	Origin  string `json:"o,omitempty"` // 发送实例
	Data    []byte `json:"d,omitempty"`
}

type sessionBus interface {
	publish(ctx context.Context, channel string, m busMsg) error
	// run 阻塞地接收消息直到 ctx 结束，每条消息调用 handle。
	run(ctx context.Context, handle func(channel string, m busMsg)) error
	name() string
}

// ---------- Redis ----------

type redisBus struct{ c *redis.Client }

func (b *redisBus) name() string { return "redis" }

func (b *redisBus) publish(ctx context.Context, ch string, m busMsg) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return b.c.Publish(ctx, ch, raw).Err()
}

func (b *redisBus) run(ctx context.Context, handle func(string, busMsg)) error {
	ps := b.c.Subscribe(ctx, busCtl, busOut)
	defer ps.Close()
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-ch:
			if !ok {
				return errors.New("redis subscription closed")
			}
			var m busMsg
			if json.Unmarshal([]byte(msg.Payload), &m) == nil {
				handle(msg.Channel, m)
			}
		}
	}
}

// ---------- PostgreSQL LISTEN/NOTIFY ----------

type pgBus struct{ db *pgxpool.Pool }

func (b *pgBus) name() string { return "postgres" }

func (b *pgBus) publish(ctx context.Context, ch string, m busMsg) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = b.db.Exec(ctx, `SELECT pg_notify($1,$2)`, ch, string(raw))
	return err
}

func (b *pgBus) run(ctx context.Context, handle func(string, busMsg)) error {
	conn, err := b.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	for _, ch := range []string{busCtl, busOut} {
		if _, err := conn.Exec(ctx, "LISTEN "+ch); err != nil {
			return err
		}
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _ = conn.Exec(c, "UNLISTEN *")
		cancel()
	}()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		var m busMsg
		if json.Unmarshal([]byte(n.Payload), &m) == nil {
			handle(n.Channel, m)
		}
	}
}

// ---------- module wiring ----------

type remoteWatch struct {
	mu   sync.Mutex
	subs map[int64]map[chan wsMsg]struct{}
}

func (m *Module) startBus(ctx context.Context) {
	if m.d == nil {
		return
	}
	switch {
	case m.d.Redis != nil:
		m.bus = &redisBus{c: m.d.Redis}
	case m.d.DB != nil:
		m.bus = &pgBus{db: m.d.DB}
	default:
		return
	}
	m.workers.Add(1)
	go func() {
		defer m.workers.Done()
		for ctx.Err() == nil {
			err := m.bus.run(ctx, m.onBus)
			if ctx.Err() != nil {
				return
			}
			if err != nil && m.d.Logger != nil {
				m.d.Logger.Warn("bastion: session bus disconnected, retrying", "bus", m.bus.name(), "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
	}()
}

func (m *Module) publish(ch string, msg busMsg) {
	if m.bus == nil {
		return
	}
	msg.Origin = m.owner
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	_ = m.bus.publish(ctx, ch, msg)
}

// publishOutput 分片发布会话输出。
func (m *Module) publishOutput(id int64, kind string, data []byte) {
	for len(data) > 0 {
		n := len(data)
		if n > busChunk {
			n = busChunk
		}
		m.publish(busOut, busMsg{Kind: kind, Session: id, Data: data[:n]})
		data = data[n:]
	}
}

func (m *Module) onBus(ch string, msg busMsg) {
	if msg.Origin == m.owner && msg.Kind != "kill" {
		return
	}
	switch ch {
	case busCtl:
		switch msg.Kind {
		case "kill":
			m.cancelSession(msg.Session, "killed")
		case "watch":
			// 其他实例有人旁观本实例的会话：开启输出广播 30 秒，并回放最近输出
			if tail := m.markRemoteWatched(msg.Session); tail != nil {
				m.publishOutput(msg.Session, "replay", tail)
			}
		case "end":
			m.remote.deliver(msg.Session, wsMsg{Type: "closed", Data: "session ended"}, true)
		}
	case busOut:
		m.remote.deliver(msg.Session, wsMsg{Type: "output", Data: string(msg.Data)}, false)
	}
}

func (r *remoteWatch) add(id int64, ch chan wsMsg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.subs == nil {
		r.subs = map[int64]map[chan wsMsg]struct{}{}
	}
	if r.subs[id] == nil {
		r.subs[id] = map[chan wsMsg]struct{}{}
	}
	r.subs[id][ch] = struct{}{}
}

func (r *remoteWatch) remove(id int64, ch chan wsMsg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.subs[id], ch)
	if len(r.subs[id]) == 0 {
		delete(r.subs, id)
	}
}

func (r *remoteWatch) deliver(id int64, msg wsMsg, closing bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for ch := range r.subs[id] {
		select {
		case ch <- msg:
		default: // 旁观者过慢：丢弃，不影响会话本身
		}
	}
	_ = closing
}
