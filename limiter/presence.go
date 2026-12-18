package limiter

// An address stays in Redis only while this node has a connection open from it
// that is moving traffic.
//
// Connections are counted in memory. The first one records the address and the
// last one to close removes it at once. Each field also carries a short expiry,
// renewed by a heartbeat, which only matters when removal cannot happen: a
// crash, power loss or a lost link to Redis.
//
// An open connection is not proof of a device. A phone that moves from mobile
// data to wifi leaves its old connections behind without closing them, and the
// node keeps them open until the core's own idle timeout. So an address whose
// connections have moved no traffic for idleAfter is dropped from Redis and from
// the online list while they stay open. If traffic starts again, the address is
// checked against the limit once more, and turned away if its place was taken.
//
// Keep this file in step with XMBox: both write the same hashes.

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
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

var (
	// idleAfter is how long the connections of an address can move no traffic before
	// the address stops counting. Long enough for a page being read; short enough
	// that a device which has left is forgotten within about a minute.
	idleAfter = 60 * time.Second

	// sweepEvery is how often addresses are checked for having gone idle.
	sweepEvery = 10 * time.Second
)

// errTurnedAway ends a connection whose address went idle, lost its place to
// another address, and then tried to move traffic again.
var errTurnedAway = errors.New("subscription ip limit exceeded")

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
	// limit is the subscription's IP limit as the last connection saw it: what an
	// address that went idle is checked against when it comes back.
	limit int

	// lastActive is when traffic last moved on a connection of this address, in
	// unix nanoseconds. idle is set when the address was dropped for having none.
	lastActive atomic.Int64
	idle       atomic.Bool
	// resumeMu lets one connection at a time check an idle address back in.
	resumeMu sync.Mutex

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
	e.limit = ipLimit
	e.refs++
	e.lastActive.Store(time.Now().UnixNano())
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
		// the script wrote the field again, so an address that had gone idle counts once more
		e.idle.Store(false)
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

// online lists the addresses with an open connection on the node tag that has
// moved traffic lately.
func (p *presence) online(tag string) []api.OnlineIP {
	p.mu.Lock()
	defer p.mu.Unlock()

	var online []api.OnlineIP
	for _, e := range p.entries {
		if e.tag == tag && e.admitted && e.refs > 0 && !e.idle.Load() {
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

// run renews live addresses, and drops idle ones, until close is called.
func (p *presence) run() {
	heartbeat := time.NewTicker(presenceHeartbeat)
	defer heartbeat.Stop()
	sweep := time.NewTicker(sweepEvery)
	defer sweep.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-heartbeat.C:
			p.renew()
		case <-sweep.C:
			p.sweepIdle()
		}
	}
}

// watch returns the function a connection calls whenever bytes move on it, or nil
// when its address is not tracked. It notes the activity, and when the address had
// gone idle it checks it back in against the limit first: an error means the
// address lost its place meanwhile, and the connection must end.
func (p *presence) watch(key, tag, ip string) func() error {
	id := presenceID{key, ipField(ip, tag)}
	p.mu.Lock()
	e := p.entries[id]
	p.mu.Unlock()
	if e == nil {
		return nil
	}
	return func() error { return p.touch(id, e) }
}

func (p *presence) touch(id presenceID, e *presenceEntry) error {
	// stored before the idle flag is read, so a sweep that races with this sees the traffic
	// (not stored again within a sixtieth of idleAfter, which keeps a busy connection cheap)
	now := time.Now().UnixNano()
	if now-e.lastActive.Load() > int64(idleAfter/60) {
		e.lastActive.Store(now)
	}
	if !e.idle.Load() {
		return nil
	}
	return p.resume(id, e)
}

// resume checks an address that went idle back in. Connections that start
// together wait for the first one's answer.
func (p *presence) resume(id presenceID, e *presenceEntry) error {
	e.resumeMu.Lock()
	defer e.resumeMu.Unlock()
	if !e.idle.Load() {
		return nil
	}

	e.gate.RLock()
	defer e.gate.RUnlock()

	p.mu.Lock()
	uid, limit, closed := e.uid, e.limit, p.closed
	p.mu.Unlock()
	if closed {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	verdict, err := ipLimitScript.Run(ctx, p.client, []string{id.key},
		id.field, uid, limit, int(presenceTTL/time.Second), e.ip).Int()
	cancel()
	if err != nil {
		// Fail open, as connect does: the heartbeat records the address once Redis is back.
		log.Printf("[Limiter] IP limit check failed for %s: %v", id.key, err)
	}
	if err == nil && verdict == 1 {
		return errTurnedAway // stays idle: the next try is checked again
	}
	e.idle.Store(false)
	return nil
}

// sweepIdle drops the addresses whose connections have moved no traffic for
// idleAfter. Their connections stay open; only the record of the address goes.
func (p *presence) sweepIdle() {
	cutoff := time.Now().Add(-idleAfter).UnixNano()

	type stale struct {
		id presenceID
		e  *presenceEntry
	}
	p.mu.Lock()
	var found []stale
	for id, e := range p.entries {
		if e.admitted && e.refs > 0 && !e.idle.Load() && e.lastActive.Load() < cutoff {
			found = append(found, stale{id, e})
		}
	}
	p.mu.Unlock()

	for _, s := range found {
		p.dropIdle(s.id, s.e, cutoff)
	}
}

func (p *presence) dropIdle(id presenceID, e *presenceEntry, cutoff int64) {
	e.gate.Lock()
	defer e.gate.Unlock()

	// Checked again under the gate: traffic or a new connection may have come meanwhile.
	p.mu.Lock()
	still := e.admitted && e.refs > 0 && !p.closed && p.entries[id] == e && e.lastActive.Load() < cutoff
	if still {
		e.idle.Store(true)
	}
	p.mu.Unlock()
	if !still {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	if err := p.client.HDel(ctx, id.key, id.field).Err(); err != nil {
		log.Printf("[Limiter] failed to remove idle %s from %s, it will expire: %v", id.field, id.key, err)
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
		live, uid := e.admitted && e.refs > 0 && !e.idle.Load(), e.uid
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
