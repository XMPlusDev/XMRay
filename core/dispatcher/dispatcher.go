package dispatcher

import (
	"context"
	"log"
	logger "log"
	netModule "net"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"unsafe"

	"github.com/xtls/xray-core/app/proxyman/inbound"
	"github.com/xtls/xray-core/app/routing"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"golang.org/x/time/rate"

	"github.com/xmplusdev/xmray/api"
	"github.com/xmplusdev/xmray/limiter"
)

var masqueWarn sync.Once

func masqueWarnOnce(msg string) {
	masqueWarn.Do(func() { log.Printf("masque real-IP lookup disabled: %s", msg) })
}

func (ld *LimitingDispatcher) masqueOuterSource(ctx context.Context, in *session.Inbound) (dst net.Destination, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			masqueWarnOnce("unexpected layout, panic recovered")
			dst, ok = net.Destination{}, false
		}
	}()
	if ld.ibm == nil || in.Tag == "" {
		return
	}
	inner, ok2 := netip.AddrFromSlice(in.Source.Address.IP())
	if !ok2 {
		return
	}
	inner = inner.Unmap()

	h, err := ld.ibm.GetHandler(ctx, in.Tag)
	if err != nil {
		return
	}
	srv := reflect.ValueOf(h.Proxy)
	if srv.Kind() != reflect.Ptr || srv.Type().String() != "*masque.Server" {
		return
	}
	s := srv.Elem()
	muF, tunF := s.FieldByName("mu"), s.FieldByName("tunnels")
	if !muF.IsValid() || !tunF.IsValid() || tunF.Type().Key() != reflect.TypeOf(netip.Addr{}) {
		masqueWarnOnce("masque.Server fields changed")
		return
	}
	mu := (*sync.RWMutex)(unsafe.Pointer(muF.UnsafeAddr()))
	tunnels := reflect.NewAt(tunF.Type(), unsafe.Pointer(tunF.UnsafeAddr())).Elem()

	mu.RLock()
	defer mu.RUnlock()
	t := tunnels.MapIndex(reflect.ValueOf(inner))
	if !t.IsValid() || t.IsNil() {
		return // already the real address, or the tunnel is gone
	}
	cf := t.Elem().FieldByName("conn")
	if !cf.IsValid() {
		masqueWarnOnce("serverTunnel has no 'conn' field")
		return
	}
	conn, ok3 := reflect.NewAt(cf.Type(), unsafe.Pointer(cf.UnsafeAddr())).Elem().Interface().(netModule.Conn)
	if !ok3 {
		return
	}
	return net.DestinationFromAddr(conn.RemoteAddr()), true
}

func maskIP(ipStr string, keepSegments int) string {
	ip := netModule.ParseIP(ipStr)
	if ip == nil {
		return ipStr
	}
	if ip.To4() != nil {
		parts := strings.Split(ipStr, ".")
		if len(parts) != 4 {
			return ipStr
		}
		for i := keepSegments; i < 4; i++ {
			parts[i] = "*"
		}
		return strings.Join(parts, ".")
	}
	fullIP := ip.String()
	parts := strings.Split(fullIP, ":")
	for i := keepSegments; i < len(parts); i++ {
		parts[i] = "*"
	}
	return strings.Join(parts, ":")
}

type sessionInfo struct {
	tag   string
	email string 
	ip    string
}

func RegisterOn(server *core.Instance, lim *limiter.Limiter) (*LimitingDispatcher, error) {
	if server.Dispatcher == nil {
		return nil, errors.New("no dispatcher in instance")
	}

	ld := &LimitingDispatcher{
		inner:   server.Dispatcher,
		limiter: lim,
		ibm:     server.Inbound,
		stm:     server.Stats,
	}

	// Inbounds are given the instance's dispatcher as they are added, so this must run before any is.
	server.Dispatcher = ld

	return ld, nil
}

type LimitingDispatcher struct {
	inner   routing.Dispatcher
	limiter *limiter.Limiter
	ibm     *inbound.Manager
	stm     *stats.Instance

	connsMu sync.Mutex
	conns   map[string]map[netModule.Conn]struct{}
	
	linksMu sync.Mutex
	links map[string]map[*buf.Link]struct{}
}

func (ld *LimitingDispatcher) isUserValidInInbound(ctx context.Context, user *protocol.MemoryUser, inboundTag string) bool {
	if user == nil || len(user.Email) == 0 {
		return false
	}
	if ld.ibm == nil {
		return true
	}
	// A removed user's connections are closed by DeleteSubscriptionBuckets; here only the inbound
	// has to exist still. (The handler never offered user lookup, so none was done before either.)
	_, err := ld.ibm.GetHandler(ctx, inboundTag)
	return err == nil
}

func resolveUserLimits(sessionInbound *session.Inbound) *sessionInfo {
	if sessionInbound == nil || sessionInbound.User == nil {
		return nil
	}
	user := sessionInbound.User
	if len(user.Email) == 0 {
		return nil
	}
	return &sessionInfo{
		tag:   sessionInbound.Tag,
		email: user.Email,
		ip:    sessionInbound.Source.Address.IP().String(),
	}
}

type sessionContext struct {
	inbound   *session.Inbound
	info      *sessionInfo
	user      *protocol.MemoryUser
	bucket    *rate.Limiter
	hasBucket bool
	link      *buf.Link
	// touch notes traffic on the connection for the online address list; nil when the
	// address is not tracked
	touch func() error
}

// watchLink makes the link tell the presence tracker whenever bytes move on it. Its reader
// keeps a timeout read when it had one, as the rate limiter's does.
func (ld *LimitingDispatcher) watchLink(sc *sessionContext) {
	if sc.touch == nil {
		return
	}
	sc.link.Writer = ld.limiter.ActivityWriter(sc.link.Writer, sc.touch)
	if tr, ok := sc.link.Reader.(buf.TimeoutReader); ok {
		sc.link.Reader = ld.limiter.ActivityTimeoutReader(tr, sc.touch)
	} else {
		sc.link.Reader = ld.limiter.ActivityReader(sc.link.Reader, sc.touch)
	}
}

func (ld *LimitingDispatcher) trackConn(key string, conn netModule.Conn) func() {
	if conn == nil || key == "" {
		return func() {}
	}

	ld.connsMu.Lock()
	if ld.conns == nil {
		ld.conns = make(map[string]map[netModule.Conn]struct{})
	}
	if ld.conns[key] == nil {
		ld.conns[key] = make(map[netModule.Conn]struct{})
	}
	ld.conns[key][conn] = struct{}{}
	ld.connsMu.Unlock()

	return func() {
		ld.connsMu.Lock()
		if set, ok := ld.conns[key]; ok {
			delete(set, conn)
			if len(set) == 0 {
				delete(ld.conns, key)
			}
		}
		ld.connsMu.Unlock()
	}
}

func (ld *LimitingDispatcher) trackLink(key string, link *buf.Link) func() {
	if link == nil || key == "" {
		return func() {}
	}
	ld.linksMu.Lock()
	if ld.links == nil {
		ld.links = make(map[string]map[*buf.Link]struct{})
	}
	if ld.links[key] == nil {
		ld.links[key] = make(map[*buf.Link]struct{})
	}
	ld.links[key][link] = struct{}{}
	ld.linksMu.Unlock()

	return func() {
		ld.linksMu.Lock()
		if set, ok := ld.links[key]; ok {
			delete(set, link)
			if len(set) == 0 {
				delete(ld.links, key)
			}
		}
		ld.linksMu.Unlock()
	}
}

func (ld *LimitingDispatcher) resolveSession(ctx context.Context, link *buf.Link) (*sessionContext, error) {
	sessionInbound := session.InboundFromContext(ctx)
	if sessionInbound == nil {
		return nil, nil
	}

	sessionInbound.CanSpliceCopy = 3
	
	if sessionInbound.Name == "masque" {
		if src, ok := ld.masqueOuterSource(ctx, sessionInbound); ok {
			sessionInbound.Source = src
		}
	}

	info := resolveUserLimits(sessionInbound)
	if info == nil {
		return nil, nil
	}

	user := sessionInbound.User

	if !ld.isUserValidInInbound(ctx, user, info.tag) {
		parts := strings.Split(info.email, "|")
		logger.Printf("Subscription (ID:%s) deleted. Closing connection", parts[len(parts)-1])
		if sessionInbound.Conn != nil {
			sessionInbound.Conn.Close()
		}
		common.Close(link.Writer)
		common.Interrupt(link.Reader)
		return nil, errors.New("closing connection for: ", info.email)
	}

	bucket, isSpeedLimited, reject, release := ld.limiter.GetLimiter(info.tag, info.email, info.ip)

	if reject {
		parts := strings.Split(info.email, "|")
		logger.Printf("Subscription (ID:%s) ip/traffic limit exceeded. Connection from %s aborted",
			parts[len(parts)-1], maskIP(info.ip, 2))
		common.Close(link.Writer)
		common.Interrupt(link.Reader)
		return nil, errors.New("subscription limit exceeded for: ", info.email)
	}

	if release != nil {
		context.AfterFunc(ctx, release)
	}

	if sessionInbound.Conn != nil {
		untrack := ld.trackConn(info.email, sessionInbound.Conn)
		context.AfterFunc(ctx, untrack)
	}
	
	untrackLink := ld.trackLink(info.email, link)
	context.AfterFunc(ctx, untrackLink)

	return &sessionContext{
		inbound:   sessionInbound,
		info:      info,
		user:      user,
		bucket:    bucket,
		hasBucket: isSpeedLimited && bucket != nil,
		link:      link,
		touch:     ld.limiter.Watch(info.tag, info.email, info.ip),
	}, nil
}

func (ld *LimitingDispatcher) getLink(ctx context.Context, link *buf.Link) error {
	sc, err := ld.resolveSession(ctx, link)
	if err != nil || sc == nil {
		return err
	}

	if sc.hasBucket {
		link.Writer = ld.limiter.RateWriter(ctx, link.Writer, sc.bucket)
		if tr, ok := link.Reader.(buf.TimeoutReader); ok {
			link.Reader = ld.limiter.RateTimeoutReader(ctx, tr, sc.bucket)
		} else {
			link.Reader = ld.limiter.RateReader(ctx, link.Reader, sc.bucket)
		}
	}
	ld.watchLink(sc)
	return nil
}

func (ld *LimitingDispatcher) wrapLink(ctx context.Context, link *buf.Link) (*buf.Link, error) {
	twr := &buf.TimeoutWrapperReader{Reader: link.Reader}
	link.Reader = twr

	sc, err := ld.resolveSession(ctx, link)
	if err != nil || sc == nil {
		return link, err
	}

	if sc.hasBucket {
		link.Writer = ld.limiter.RateWriter(ctx, link.Writer, sc.bucket)
		link.Reader = ld.limiter.RateTimeoutReader(ctx, twr, sc.bucket)
	}
	ld.watchLink(sc)

	return link, nil
}

func (ld *LimitingDispatcher) Dispatch(ctx context.Context, dest net.Destination) (*buf.Link, error) {
	link, err := ld.inner.Dispatch(ctx, dest)
	if err != nil {
		return nil, err
	}
	if err := ld.getLink(ctx, link); err != nil {
		return nil, err
	}
	return link, nil
}

func (ld *LimitingDispatcher) DispatchLink(ctx context.Context, dest net.Destination, link *buf.Link) error {
	wrapped, err := ld.wrapLink(ctx, link)
	if err != nil {
		return err
	}
	return ld.inner.DispatchLink(ctx, dest, wrapped)
}

func (ld *LimitingDispatcher) AddInboundLimiter(tag string, expiry int, nodeSpeedLimit uint64, ignoreIPs []string, subscriptionList *[]api.SubscriptionInfo) error {
	return ld.limiter.AddInboundLimiter(tag, expiry, nodeSpeedLimit, ignoreIPs, subscriptionList)
}

func (ld *LimitingDispatcher) UpdateInboundLimiter(tag string, updatedSubscriptionList *[]api.SubscriptionInfo) error {
	return ld.limiter.UpdateInboundLimiter(tag, updatedSubscriptionList)
}

func (ld *LimitingDispatcher) UpdateNodeInfo(tag string, nodeSpeedLimit uint64, ignoreIPs []string) error {
	return ld.limiter.UpdateNodeInfo(tag, nodeSpeedLimit, ignoreIPs)
}

func (ld *LimitingDispatcher) DeleteInboundLimiter(tag string) error {
	return ld.limiter.DeleteInboundLimiter(tag)
}

func (ld *LimitingDispatcher) DeleteSubscriptionBuckets(tag string, emails []string) {
	ld.limiter.DeleteSubscriptionBuckets(tag, emails)

	ld.connsMu.Lock()
	var conns []netModule.Conn
	for _, key := range emails {
		if set, ok := ld.conns[key]; ok {
			for c := range set {
				conns = append(conns, c)
			}
			delete(ld.conns, key)
		}
	}
	ld.connsMu.Unlock()

	ld.linksMu.Lock()
	var links []*buf.Link
	for _, key := range emails {
		if set, ok := ld.links[key]; ok {
			for l := range set {
				links = append(links, l)
			}
			delete(ld.links, key)
		}
	}
	ld.linksMu.Unlock()

	for _, c := range conns {
		c.Close()
	}
	for _, l := range links {
		common.Close(l.Writer)
		common.Interrupt(l.Reader)
	}
}

func (ld *LimitingDispatcher) GetOnlineIPs(tag string) (*[]api.OnlineIP, error) {
	return ld.limiter.GetOnlineIPs(tag)
}

func (ld *LimitingDispatcher) DrainDeltas(tag string) *limiter.PendingTraffic {
	return ld.limiter.DrainDeltas(tag)
}

func (ld *LimitingDispatcher) ResetTraffic(pending *limiter.PendingTraffic) {
	if pending == nil {
		return
	}
	ld.limiter.ResetTraffic(pending)
}