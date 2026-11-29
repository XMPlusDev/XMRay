package limiter

// An address stays in Redis only while this node has a connection open from it.
//
// Connections are counted in memory. The first one records the address and the
// last one to close removes it at once. Each field also carries a short expiry,
// renewed by a heartbeat, which only matters when removal cannot happen: a
// crash, power loss or a lost link to Redis.
//
// Keep this file in step with XMBox: both write the same hashes.

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/xmplusdev/xmray/api"
)

const (
	// presenceTTL is how long an address outlives its node if the node cannot
	// remove it.
	presenceTTL = 60 * time.Second

	// presenceHeartbeat leaves room for two missed renewals before a field of
	// a live connection expires.
	presenceHeartbeat = presenceTTL / 3
)

// presenceID is one address of one subscription on one node.
type presenceID struct{ key, field string }

type presenceEntry struct {
	tag, email, ip string

	// Guarded by presence.mu.
	uid  int
	refs int // connections open or being checked
	// admitted is set once a connection has passed the limit check. Until then
	// the entry must not be renewed or reported: renewing writes the field
	// without checking the limit.
	admitted bool

	// gate orders Redis writes for this field. Writers of the field share it;
	// removal takes it exclusively, so a late HDEL cannot erase the field of a
	// newer connection.
	gate sync.RWMutex
}

// presence tracks the addresses with open connections on this process.
type presence struct {
	client  *redis.Client
	timeout time.Duration

	mu      sync.Mutex
	entries map[presenceID]*presenceEntry
	closed  bool

	stop     chan struct{}
	stopOnce sync.Once
}

func newPresence(client *redis.Client, timeout time.Duration) *presence {
	return &presence{
		client:  client,
		timeout: timeout,
		entries: make(map[presenceID]*presenceEntry),
		stop:    make(chan struct{}),
	}
}

// connect applies the IP limit to a new connection and records its address.
// An allowed connection must call release when it closes.
func (p *presence) connect(key, tag, email, ip string, uid, ipLimit int) (release func(), rejected bool) {
	id := presenceID{key, ipField(ip, tag)}

	p.mu.Lock()
	e := p.entries[id]
	if e == nil {
		e = &presenceEntry{tag: tag, email: email, ip: ip}
		p.entries[id] = e
	}
	e.uid = uid
	e.refs++
	p.mu.Unlock()

	release = sync.OnceFunc(func() { p.release(id, e) })

	e.gate.RLock()
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	verdict, err := ipLimitScript.Run(ctx, p.client, []string{id.key},
		id.field, uid, ipLimit, int(presenceTTL/time.Second), ip).Int()
	cancel()
	rejected = err == nil && verdict == 1
	if !rejected {
		p.mu.Lock()
		e.admitted = true
		p.mu.Unlock()
	}
	e.gate.RUnlock()

	if err != nil {
		// Fail open. A Redis problem locking every user out of every node is a
		// far worse outcome than briefly not enforcing the address limit. The
		// heartbeat records the address once Redis is back.
		log.Printf("[Limiter] IP limit check failed for %s: %v", key, err)
	}
	if rejected {
		release()
		return nil, true
	}
	return release, false
}

// release drops one connection and removes the address after the last one.
func (p *presence) release(id presenceID, e *presenceEntry) {
	p.mu.Lock()
	e.refs--
	last := e.refs == 0
	p.mu.Unlock()
	if !last {
		return
	}

	e.gate.Lock()
	defer e.gate.Unlock()

	// A new connection may have arrived while waiting for the gate.
	p.mu.Lock()
	stale := e.refs > 0 || p.entries[id] != e || p.closed
	if !stale {
		e.admitted = false
	}
	p.mu.Unlock()
	if stale {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	if err := p.client.HDel(ctx, id.key, id.field).Err(); err != nil {
		log.Printf("[Limiter] failed to remove %s from %s, it will expire: %v", id.field, id.key, err)
	}

	// A connection that arrived during the HDEL is waiting on the gate and will
	// record the address again, so its entry has to stay.
	p.mu.Lock()
	if e.refs == 0 && p.entries[id] == e {
		delete(p.entries, id)
	}
	p.mu.Unlock()
}

// online lists the addresses with an open connection on the node tag.
func (p *presence) online(tag string) []api.OnlineIP {
	p.mu.Lock()
	defer p.mu.Unlock()

	var online []api.OnlineIP
	for _, e := range p.entries {
		if e.tag == tag && e.admitted && e.refs > 0 {
			online = append(online, api.OnlineIP{Id: e.uid, IP: e.ip})
		}
	}
	return online
}

// liveEmails is the set of subscriptions with an open connection on the node tag.
func (p *presence) liveEmails(tag string) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	live := make(map[string]bool)
	for _, e := range p.entries {
		if e.tag == tag && e.refs > 0 {
			live[e.email] = true
		}
	}
	return live
}

// run renews live addresses until close is called.
func (p *presence) run() {
	ticker := time.NewTicker(presenceHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.renew()
		}
	}
}

// renew rewrites every live address, which pushes back its expiry and restores
// any field Redis has lost.
func (p *presence) renew() {
	p.mu.Lock()
	ids := make([]presenceID, 0, len(p.entries))
	entries := make([]*presenceEntry, 0, len(p.entries))
	for id, e := range p.entries {
		ids = append(ids, id)
		entries = append(entries, e)
	}
	p.mu.Unlock()

	for start := 0; start < len(ids); start += redisBatchSize {
		end := min(start+redisBatchSize, len(ids))
		p.renewBatch(ids[start:end], entries[start:end])
	}
}

func (p *presence) renewBatch(ids []presenceID, entries []*presenceEntry) {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()

	var held []*presenceEntry
	defer func() {
		for _, e := range held {
			e.gate.RUnlock()
		}
	}()

	pipe := p.client.Pipeline()
	for i, e := range entries {
		if !e.gate.TryRLock() {
			continue // being removed
		}
		held = append(held, e)

		p.mu.Lock()
		live, uid := e.admitted && e.refs > 0, e.uid
		p.mu.Unlock()
		if live {
			// A limit of 0 skips the check: this address was already admitted.
			ipLimitScript.Eval(ctx, pipe, []string{ids[i].key},
				ids[i].field, uid, 0, int(presenceTTL/time.Second), e.ip)
		}
	}
	if pipe.Len() == 0 {
		return
	}
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("[Limiter] failed to renew online IPs: %v", err)
	}
}

// close stops the heartbeat and removes this process's addresses, so a clean
// shutdown does not leave them to expire.
func (p *presence) close() {
	p.stopOnce.Do(func() { close(p.stop) })

	p.mu.Lock()
	p.closed = true
	fields := make(map[string][]string)
	for id := range p.entries {
		fields[id.key] = append(fields[id.key], id.field)
	}
	p.entries = make(map[presenceID]*presenceEntry)
	p.mu.Unlock()

	if len(fields) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	if _, err := p.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for key, names := range fields {
			pipe.HDel(ctx, key, names...)
		}
		return nil
	}); err != nil {
		log.Printf("[Limiter] failed to remove online IPs on shutdown: %v", err)
	}
}

// checkRedisSupport warns when Redis cannot expire individual hash fields.
func checkRedisSupport(client *redis.Client, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := client.HExpire(ctx, ipKeyPrefix+"probe", time.Second, "probe").Err(); err != nil {
		log.Printf("[Limiter] WARNING: online IP tracking needs Redis 7.4 or newer (HEXPIRE failed: %v)", err)
	}
}
