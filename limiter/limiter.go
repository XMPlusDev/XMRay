package limiter

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/core"
	"golang.org/x/time/rate"

	"github.com/xmplusdev/xmray/api"
)

type SubscriptionInfo struct {
	Id         int
	SpeedLimit uint64
	IPLimit    int
}

// ipKeyPrefix namespaces the per-subscription IP hashes.
//
// Shared verbatim with XMBox. ip_limit is a property of the subscription, not
// of whichever backend served the connection, so both must count into the same
// hash — otherwise a user reaches the limit separately on each and effectively
// gets twice the addresses. This relies on node tags being unique across both,
// which holds because each tag carries the panel's node ID.
//
// Also deliberately different from the key the previous format used: that one
// held a serialised map as a plain string, and a hash command against it would
// fail with WRONGTYPE. Old keys expire on their own TTL.
const ipKeyPrefix = "xmplus:ip:"

// ipKey returns the hash holding one subscription's connected addresses.
func ipKey(subscription string) string { return ipKeyPrefix + subscription }

// redisBatchSize is how many commands go into one pipelined round trip.
//
// The online-IP sweep touches every subscription on the node. Issued one at a
// time that is thousands of sequential round trips, which is what exhausted the
// deadline; pipelined, it is a handful.
const redisBatchSize = 256

// ipField identifies one address on one node. The tag is part of the field so a
// single address in use on two nodes stays distinguishable; "|" is a safe
// separator because neither IPv4 nor IPv6 literals contain it.
func ipField(ip, tag string) string { return ip + "|" + tag }

// ipLimitScript decides whether a connection is allowed and records it, in one
// atomic step.
//
// This replaces a read-modify-write of the whole address map: two connections
// for the same subscription would each read the map, add their own address and
// write the result back, so whichever finished last erased the other's entry.
// Running the check and the insert together inside Redis removes that window,
// and touching a single field rather than rewriting the map means concurrent
// connections no longer overwrite each other at all.
//
// KEYS[1] the subscription's hash. ARGV: 1 field, 2 UID, 3 IP limit (0 means
// unlimited), 4 field expiry in seconds, 5 the address on its own.
// Returns 1 when the connection must be rejected, 0 when it is allowed.
var ipLimitScript = redis.NewScript(`
local field = ARGV[1]
if redis.call('HEXISTS', KEYS[1], field) == 0 then
  local limit = tonumber(ARGV[3])
  if limit > 0 then
    local seen = {}
    local distinct = 0
    for _, f in ipairs(redis.call('HKEYS', KEYS[1])) do
      local addr = string.match(f, '^(.+)|[^|]*$')
      if addr and not seen[addr] then
        seen[addr] = true
        distinct = distinct + 1
      end
    end
    -- An address already counted under another node must not be turned away:
    -- the limit is on distinct addresses, not on connections.
    if distinct >= limit and not seen[ARGV[5]] then
      return 1
    end
  end
end
redis.call('HSET', KEYS[1], field, ARGV[2])
-- Only ever lengthen the hash's own expiry: other nodes' fields live in it too.
if redis.call('TTL', KEYS[1]) < tonumber(ARGV[4]) then
  redis.call('EXPIRE', KEYS[1], ARGV[4])
end
redis.call('HEXPIRE', KEYS[1], ARGV[4], 'FIELDS', 1, field)
return 0
`)

type InboundInfo struct {
	Tag              string
	NodeSpeedLimit   uint64
	IgnoreIPs        []string
	SubscriptionInfo *sync.Map // key: email → SubscriptionInfo
	BucketHub        *sync.Map // key: email → *rate.Limiter
	GlobalIPLimit    struct {
		config *RedisConfig
		client *redis.Client
		live   *presence
	}
}

type Limiter struct {
	server      *core.Instance
	InboundInfo *sync.Map
	stm         *stats.Instance
	redisConfig *RedisConfig
	redisClient *redis.Client
	live        *presence // nil without Redis
}

func New(server *core.Instance, redisConfig *RedisConfig) *Limiter {
	l := &Limiter{
		server:      server,
		InboundInfo: new(sync.Map),
		stm:         server.Stats,
		redisConfig: redisConfig,
	}
	if redisConfig != nil && redisConfig.Enable {
		timeout := redisConfig.timeout()
		l.redisClient = redis.NewClient(&redis.Options{
			Network:   redisConfig.Network,
			Addr:      redisConfig.Addr,
			Username:  redisConfig.Username,
			Password:  redisConfig.Password,
			DB:        redisConfig.DB,
			TLSConfig: redisConfig.tlsConfig(),
			// The pool was fixed at 10 regardless of how many connections this
			// node accepts, so commands queued for a slot and that wait counted
			// against their deadline.
			PoolSize:    redisConfig.poolSize(),
			DialTimeout: timeout,
			// Fail a command that cannot get a pool slot in time instead of
			// letting it sit there until the caller's context expires.
			PoolTimeout:  timeout,
			ReadTimeout:  timeout,
			WriteTimeout: timeout,
		})
		log.Printf("[Limiter] Redis initialised at %s", redisConfig.Addr)
		checkRedisSupport(l.redisClient, timeout)
		l.live = newPresence(l.redisClient, timeout)
		go l.live.run()
	}
	return l
}

// Close shuts down the shared Redis client. Call this when the instance stops.
func (l *Limiter) Close() {
	if l.live != nil {
		l.live.close()
	}
	if l.redisClient != nil {
		if err := l.redisClient.Close(); err != nil {
			log.Printf("[Limiter] error closing Redis client: %v", err)
		}
	}
}

// The unused int was the IP expiry; presenceTTL replaces it.
func (l *Limiter) AddInboundLimiter(tag string, _ int, nodeSpeedLimit uint64, ignoreIPs []string, subscriptionList *[]api.SubscriptionInfo) error {
	inboundInfo := &InboundInfo{
		Tag:            tag,
		NodeSpeedLimit: nodeSpeedLimit,
		IgnoreIPs:      ignoreIPs,
		BucketHub:      new(sync.Map),
	}

	if l.redisClient != nil {
		// Nodes share one Redis connection and one set of live addresses.
		inboundInfo.GlobalIPLimit.config = l.redisConfig
		inboundInfo.GlobalIPLimit.client = l.redisClient
		inboundInfo.GlobalIPLimit.live = l.live
	} else {
		log.Printf("[Limiter] Redis disabled for tag %s — IP limiting unavailable", tag)
	}

	subscriptionMap := new(sync.Map)
	for _, u := range *subscriptionList {
		key := fmt.Sprintf("%s_%s", tag, u.Email)
		subscriptionMap.Store(key, SubscriptionInfo{
			Id:         u.Id,
			SpeedLimit: u.SpeedLimit,
			IPLimit:    u.IPLimit,
		})
	}
	inboundInfo.SubscriptionInfo = subscriptionMap
	l.InboundInfo.Store(tag, inboundInfo)
	return nil
}

func (l *Limiter) UpdateInboundLimiter(tag string, updatedServiceList *[]api.SubscriptionInfo) error {
	value, ok := l.InboundInfo.Load(tag)
	if !ok {
		return fmt.Errorf("no limiter found for tag %s", tag)
	}
	inboundInfo := value.(*InboundInfo)

	if inboundInfo.GlobalIPLimit.config == nil || !inboundInfo.GlobalIPLimit.config.Enable {
		log.Printf("[Limiter] Redis disabled for tag %s — IP limiting unavailable", tag)
	}

	for _, u := range *updatedServiceList {
		key := fmt.Sprintf("%s_%s", tag, u.Email)
		inboundInfo.SubscriptionInfo.Store(key, SubscriptionInfo{
			Id:         u.Id,
			SpeedLimit: u.SpeedLimit,
			IPLimit:    u.IPLimit,
		})

		limit := determineRate(inboundInfo.NodeSpeedLimit, u.SpeedLimit)
		if limit > 0 {
			if bucket, ok := inboundInfo.BucketHub.Load(key); ok {
				lim := bucket.(*rate.Limiter)
				lim.SetLimit(rate.Limit(limit))
				lim.SetBurst(int(limit))
			}
		} else {
			inboundInfo.BucketHub.Delete(key)
		}
	}
	return nil
}

// UpdateNodeInfo refreshes node-level limiter settings (speed limit and
// ignore-IP list) in-place, without recreating subscription state or Redis
// wiring. Used when the node info changes but the inbound tag stays the same.
func (l *Limiter) UpdateNodeInfo(tag string, nodeSpeedLimit uint64, ignoreIPs []string) error {
	value, ok := l.InboundInfo.Load(tag)
	if !ok {
		return fmt.Errorf("no limiter found for tag %s", tag)
	}
	inboundInfo := value.(*InboundInfo)
	inboundInfo.NodeSpeedLimit = nodeSpeedLimit
	inboundInfo.IgnoreIPs = ignoreIPs
	return nil
}

func (l *Limiter) DeleteInboundLimiter(tag string) error {
	l.InboundInfo.Delete(tag)
	return nil
}

func (l *Limiter) DeleteSubscriptionBuckets(tag string, emails []string) {
	if value, ok := l.InboundInfo.Load(tag); ok {
		inboundInfo := value.(*InboundInfo)
		for _, email := range emails {
			inboundInfo.BucketHub.Delete(email)
			inboundInfo.SubscriptionInfo.Delete(email)
		}
	}
}

func (l *Limiter) GetOnlineIPs(tag string) (*[]api.OnlineIP, error) {
	value, ok := l.InboundInfo.Load(tag)
	if !ok {
		return nil, fmt.Errorf("no such limiter: %s found", tag)
	}

	var onlineIP []api.OnlineIP
	info := value.(*InboundInfo)

	if live := info.GlobalIPLimit.live; live != nil {
		onlineIP = live.online(tag)

		// Drop rate buckets for subscriptions with no connection open here.
		active := live.liveEmails(tag)
		info.BucketHub.Range(func(key, _ interface{}) bool {
			email := key.(string)
			if _, ok := info.SubscriptionInfo.Load(email); ok && !active[email] {
				info.BucketHub.Delete(email)
			}
			return true
		})
	}

	return &onlineIP, nil
}

// GetLimiter applies the speed and IP limits to a new connection. When release
// is not nil the caller must call it as soon as the connection closes.
func (l *Limiter) GetLimiter(tag string, email string, ip string) (limiter *rate.Limiter, isSpeedLimited bool, Reject bool, release func()) {
	value, ok := l.InboundInfo.Load(tag)
	if !ok {
		log.Printf("[Limiter] no info for tag: %s", tag)
		return nil, false, false, nil
	}

	var SpeedLimit uint64
	var ipLimit, uid int

	inboundInfo := value.(*InboundInfo)

	if v, ok := inboundInfo.SubscriptionInfo.Load(email); ok {
		u := v.(SubscriptionInfo)
		uid = u.Id
		SpeedLimit = u.SpeedLimit
		ipLimit = u.IPLimit
	}

	ignored := false
	for _, ignoreip := range inboundInfo.IgnoreIPs {
		if ignoreip == ip {
			ignored = true
			break
		}
	}

	if !ignored && inboundInfo.GlobalIPLimit.config != nil && inboundInfo.GlobalIPLimit.config.Enable {
		var rejected bool
		if release, rejected = admit(inboundInfo, email, uid, ip, ipLimit, tag); rejected {
			return nil, false, true, nil
		}
	}

	limit := determineRate(inboundInfo.NodeSpeedLimit, SpeedLimit)
	if limit > 0 {
		lim := rate.NewLimiter(rate.Limit(limit), int(limit))
		if v, loaded := inboundInfo.BucketHub.LoadOrStore(email, lim); loaded {
			return v.(*rate.Limiter), true, false, release
		}
		return lim, true, false, release
	}
	return nil, false, false, release
}

type pendingCounter struct {
	up      stats.Counter
	down    stats.Counter
	upVal   int64
	downVal int64
}

type PendingTraffic struct {
	Result   []api.SubscriptionTraffic
	Counters []pendingCounter
}

// Chunk splits pending into batches of at most size records.
//
// Each batch keeps the counters belonging to its own records, so it can be
// reported and reset independently: one batch failing must neither discard
// counters another batch delivered nor retain ones it did not.
func (p *PendingTraffic) Chunk(size int) []*PendingTraffic {
	if p == nil || len(p.Result) == 0 {
		return nil
	}
	if size <= 0 || len(p.Result) <= size {
		return []*PendingTraffic{p}
	}
	chunks := make([]*PendingTraffic, 0, (len(p.Result)+size-1)/size)
	for start := 0; start < len(p.Result); start += size {
		end := min(start+size, len(p.Result))
		chunks = append(chunks, &PendingTraffic{
			Result:   p.Result[start:end],
			Counters: p.Counters[start:end],
		})
	}
	return chunks
}

func (l *Limiter) DrainDeltas(tag string) *PendingTraffic {
	value, ok := l.InboundInfo.Load(tag)
	if !ok {
		return nil
	}
	inboundInfo := value.(*InboundInfo)

	pending := &PendingTraffic{}

	inboundInfo.SubscriptionInfo.Range(func(k, v interface{}) bool {
		email := k.(string)
		sub := v.(SubscriptionInfo)

		upCounter := l.stm.GetCounter("user>>>" + email + ">>>traffic>>>uplink")
		downCounter := l.stm.GetCounter("user>>>" + email + ">>>traffic>>>downlink")

		var up, down int64
		if upCounter != nil {
			up = upCounter.Value()
		}
		if downCounter != nil {
			down = downCounter.Value()
		}
		if up == 0 && down == 0 {
			return true
		}

		pending.Result = append(pending.Result, api.SubscriptionTraffic{
			Id:       sub.Id,
			Upload:   up,
			Download: down,
		})

		pending.Counters = append(pending.Counters, pendingCounter{
			up: upCounter, down: downCounter, upVal: up, downVal: down,
		})
		return true
	})

	if len(pending.Result) == 0 {
		return nil
	}
	return pending
}

func (l *Limiter) ResetTraffic(pending *PendingTraffic) {
	if pending == nil {
		return
	}
	for _, pc := range pending.Counters {
		if pc.up != nil {
			pc.up.Add(-pc.upVal)
		}
		if pc.down != nil {
			pc.down.Add(-pc.downVal)
		}
	}
}

// admit applies the IP limit to a new connection. An allowed connection must
// call release, which may be nil, when it closes.
func admit(inboundInfo *InboundInfo, email string, uid int, ip string, ipLimit int, tag string) (release func(), rejected bool) {
	live := inboundInfo.GlobalIPLimit.live
	if live == nil {
		return nil, false
	}
	key := ipKey(strings.TrimPrefix(email, inboundInfo.Tag+"_"))
	return live.connect(key, tag, email, ip, uid, ipLimit)
}

// Watch returns the function a connection calls whenever bytes move on it, after it
// was admitted by GetLimiter, or nil when its address is not tracked (the limit is off,
// or the address is ignored). The address counts as online only while its connections
// move traffic: see presence.go. A non-nil error from the function means the address
// went idle, lost its place to another, and must not carry traffic again.
func (l *Limiter) Watch(tag, email, ip string) func() error {
	value, ok := l.InboundInfo.Load(tag)
	if !ok {
		return nil
	}
	inboundInfo := value.(*InboundInfo)
	live := inboundInfo.GlobalIPLimit.live
	if live == nil {
		return nil
	}
	return live.watch(ipKey(strings.TrimPrefix(email, inboundInfo.Tag+"_")), tag, ip)
}

func determineRate(nodeLimit, subscriptionLimit uint64) uint64 {
	switch {
	case nodeLimit == 0 && subscriptionLimit == 0:
		return 0
	case nodeLimit == 0:
		return subscriptionLimit
	case subscriptionLimit == 0:
		return nodeLimit
	default:
		if nodeLimit < subscriptionLimit {
			return nodeLimit
		}
		return subscriptionLimit
	}
}
