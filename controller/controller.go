package controller

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/xtls/xray-core/core"

	"github.com/xmplusdev/xmray/api"
	"github.com/xmplusdev/xmray/helper/cert"
	"github.com/xmplusdev/xmray/core/dispatcher"
	"github.com/xmplusdev/xmray/helper/monitor"
	"github.com/xmplusdev/xmray/node"
	"github.com/xmplusdev/xmray/helper/scheduler"
	"github.com/xmplusdev/xmray/subscription"
)

const serverStatusReportInterval = 5 * time.Second

type Controller struct {
	server     *core.Instance
	config     *node.Config
	dispatcher *dispatcher.LimitingDispatcher
	clientInfo api.ClientInfo
	client     api.API
	nodeInfo   *api.NodeInfo
	pusher     func(event string, data any) error

	relaynodeInfo *api.RelayNodeInfo
	Tag           string
	LogPrefix     string
	RelayTag      string
	Relay         bool
	blockRules   []api.BlockingRule

	currentPollInterval time.Duration
	subscriptionList    *[]api.SubscriptionInfo
	taskManager         *scheduler.Manager
	nodeManager         *node.Manager
	subManager          *subscription.Manager

	ruleSyncTrigger chan struct{}
	nodeSyncTrigger         chan struct{}
	subscriptionSyncTrigger chan struct{}
	intervalChangeCh        chan time.Duration
	triggerCtx              context.Context
	triggerCancel           context.CancelFunc
	
	mu           sync.Mutex
	pendingRules []api.BlockingRule
	hasPending   bool
	relayGen     int
	relaySubs    *[]api.SubscriptionInfo 
}

func New(server *core.Instance, api api.API, config *node.Config, d *dispatcher.LimitingDispatcher, pusher func(string, any) error) *Controller {
	ctx, cancel := context.WithCancel(context.Background())
	return &Controller{
		server:                  server,
		config:                  config,
		client:                  api,
		dispatcher:              d,
		pusher:                  pusher,
		taskManager:             scheduler.NewManager(),
		nodeManager:             node.NewManager(server, d, api),
		subManager:              subscription.NewManager(server, api, d),
		ruleSyncTrigger: make(chan struct{}, 1),
		nodeSyncTrigger:         make(chan struct{}, 1),
		subscriptionSyncTrigger: make(chan struct{}, 1),
		intervalChangeCh:        make(chan time.Duration, 1),
		triggerCtx:              ctx,
		triggerCancel:           cancel,
	}
}

func (c *Controller) TriggerNodeSync() {
	select {
	case c.nodeSyncTrigger <- struct{}{}:
	default:
	}
}

// TriggerRuleSync reads the routing rules and custom outbounds again, after a change on the panel.
func (c *Controller) TriggerRuleSync() {
	select {
	case c.ruleSyncTrigger <- struct{}{}:
	default:
	}
}

func (c *Controller) TriggerSubscriptionSync() {
	select {
	case c.subscriptionSyncTrigger <- struct{}{}:
	default:
	}
}

func (c *Controller) GetNodeID() int {
	return c.clientInfo.NodeID
}

func (c *Controller) Start() error {
	c.clientInfo = c.client.Describe()

	newNodeInfo, err := c.client.GetNodeInfo()
	if err != nil {
		return err
	}
	c.nodeInfo = newNodeInfo
	c.Tag = c.buildNodeTag()

	subscriptionInfo, err := c.client.GetSubscriptionList()
	if err != nil {
		return err
	}
	c.subscriptionList = subscriptionInfo
	
	blockRules, err := c.client.GetBlockRules()
	if err != nil {
		return fmt.Errorf("GetBlockRules: %w", err)
	}
	c.blockRules = blockRules

	if err = c.nodeManager.AddTag(c.nodeInfo, c.blockRules, c.Tag, c.config, c.nodePusher()); err != nil {
		log.Panic(err)
		return err
	}

	if err = c.syncRelay(c.nodeInfo, c.subscriptionList, true); err != nil {
		return fmt.Errorf("relay: %w", err)
	}

	if err = c.subManager.AddNewSubscription(subscriptionInfo, newNodeInfo, c.Tag); err != nil {
		return err
	}
	log.Printf("%s Added %d subscriptions", c.logPrefix(), len(*subscriptionInfo))

	if err = c.nodeManager.AddInboundLimiter(
		c.Tag,
		c.nodeInfo.UpdateTime,
		newNodeInfo.SpeedLimit,
		newNodeInfo.IgnoreIPs,
		subscriptionInfo,
	); err != nil {
		log.Print(err)
	}

	c.LogPrefix = c.logPrefix()
	c.currentPollInterval = c.pollInterval()

	nodePusher := c.nodePusher()

	c.taskManager.Add(scheduler.NewWithDelay(c.LogPrefix, "node", c.currentPollInterval, c.apiMonitor))
	c.taskManager.Add(scheduler.NewWithDelay(c.LogPrefix, "subscriptions", c.currentPollInterval, func() error {
		return c.subManager.SubscriptionMonitor(c.Tag, c.LogPrefix, nodePusher)
	}))
	if !c.config.DisableServerMonitor {
		err := c.serverMonitor()
		if err != nil {
			log.Printf("%v", err)
		}

		c.taskManager.Add(scheduler.NewWithDelay(c.LogPrefix, "server_status", serverStatusReportInterval, c.serverMonitor))
	}
	c.taskManager.Add(scheduler.NewWithDelay(c.LogPrefix, "rules", c.currentPollInterval, c.ruleMonitor))

	c.addCertTasks()

	go c.webhookTriggerLoop(c.currentPollInterval)

	log.Printf("%s Starting %d task schedulers", c.logPrefix(), c.taskManager.Count())
	return c.taskManager.StartAll()
}

func (c *Controller) Close() error {
	log.Printf("%s Closing %d task schedulers", c.logPrefix(), c.taskManager.Count())
	c.triggerCancel()
	c.nodeManager.DeleteInboundLimiter(c.Tag)
	c.nodeManager.RemoveBlockingRules(c.Tag)
	if err := c.nodeManager.RemoveTag(c.Tag); err != nil {
		log.Printf("%s Close RemoveTag: %v", c.logPrefix(), err)
	}
	c.teardownRelay()
	return c.taskManager.CloseAll()
}

func (c *Controller) webhookTriggerLoop(fallbackInterval time.Duration) {
	const debounceDuration = 3 * time.Second

	ticker := time.NewTicker(fallbackInterval)
	defer ticker.Stop()

	var lastSync time.Time

	for {
		select {
		case <-c.triggerCtx.Done():
			return

		case newInterval := <-c.intervalChangeCh:
			ticker.Reset(newInterval)
			fallbackInterval = newInterval
			log.Printf("%s Webhook interval updated to %v", c.LogPrefix, newInterval)

		case <-c.ruleSyncTrigger:
			log.Printf("%s webhook rules trigger: syncing now", c.LogPrefix)
			if err := c.ruleMonitor(); err != nil {
				log.Printf("%s webhook rule sync error: %v", c.LogPrefix, err)
			}

		case <-c.nodeSyncTrigger:
			if time.Since(lastSync) < debounceDuration {
				log.Printf("%s Webhook node trigger debounced", c.LogPrefix)
				c.drainChannel(c.nodeSyncTrigger)
				continue
			}
			log.Printf("%s Webhook node trigger: syncing now", c.LogPrefix)
			if err := c.apiMonitor(); err != nil {
				log.Printf("%s Webhook node sync error: %v", c.LogPrefix, err)
			}
			// routing rules and custom outbounds may be what changed on the panel
			if err := c.ruleMonitor(); err != nil {
				log.Printf("%s webhook rule sync error: %v", c.LogPrefix, err)
			}
			lastSync = time.Now()
			c.drainChannel(c.nodeSyncTrigger)
			ticker.Reset(fallbackInterval)

		case <-c.subscriptionSyncTrigger:
			if time.Since(lastSync) < debounceDuration {
				log.Printf("%s Webhook subscription trigger debounced", c.LogPrefix)
				c.drainChannel(c.subscriptionSyncTrigger)
				continue
			}
			log.Printf("%s Webhook subscription trigger: syncing now", c.LogPrefix)
			if err := c.apiMonitor(); err != nil {
				log.Printf("%s Webhook subscription sync error: %v", c.LogPrefix, err)
			}
			lastSync = time.Now()
			c.drainChannel(c.subscriptionSyncTrigger)
			ticker.Reset(fallbackInterval)

		case <-ticker.C:
			lastSync = time.Now()
		}
	}
}

func (c *Controller) drainChannel(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (c *Controller) pollInterval() time.Duration {
	return time.Duration(c.nodeInfo.UpdateTime) * time.Second
}

func nodeInfoChangedStructurally(old, new *api.NodeInfo) bool {
	if old == nil || new == nil {
		return true
	}
	o, n := *old, *new
	o.SpeedLimit, n.SpeedLimit = 0, 0
	o.IgnoreIPs, n.IgnoreIPs = nil, nil
	o.UpdateTime, n.UpdateTime = 0, 0
	return !reflect.DeepEqual(o, n)
}

func (c *Controller) ruleMonitor() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	rules, err := c.client.GetBlockRules()
	switch {
	case err == nil:
		c.pendingRules, c.hasPending = rules, true
	case err.Error() == api.RuleNotModified:
		if !c.hasPending {
			return nil
		}
	default:
		log.Printf("%s GetBlockRules error: %v", c.LogPrefix, err)
		return err
	}

	relayTag := ""
	if c.Relay {
		relayTag = c.RelayTag
	}
	if err := c.nodeManager.ReplaceBlockRules(c.Tag, c.pendingRules, relayTag); err != nil {
		log.Printf("%s ReplaceBlockRules error: %v", c.LogPrefix, err)
		return err
	}
	// appended again behind the new blocking rules; a node that relays takes none
	custom := c.client.CustomRouting()
	if c.Relay {
		custom = api.CustomRouting{}
	}
	if err := c.nodeManager.ApplyCustomRouting(c.Tag, custom); err != nil {
		log.Printf("%s ApplyCustomRouting error: %v", c.LogPrefix, err)
		return err
	}
	c.blockRules = c.pendingRules
	c.pendingRules, c.hasPending = nil, false
	log.Printf("%s updated %d block rules", c.LogPrefix, len(c.blockRules))
	return nil
}

func (c *Controller) apiMonitor() (err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	
	nodeInfoChanged := true
	newNodeInfo, err := c.client.GetNodeInfo()
	if err != nil {
		if err.Error() == api.NodeNotModified {
			nodeInfoChanged = false
			newNodeInfo = c.nodeInfo
		} else {
			log.Printf("%s Controller APIMonitor GetNodeInfo: %v", c.LogPrefix, err)
			return fmt.Errorf("%s Controller APIMonitor GetNodeInfo: %v", c.LogPrefix, err)
		}
	}

	subscriptionChanged := true
	newSubscriptionInfo, err := c.client.GetSubscriptionList()
	if err != nil {
		if err.Error() == api.SubscriptionNotModified {
			subscriptionChanged = false
			newSubscriptionInfo = c.subscriptionList
		} else {
			log.Printf("%s Controller APIMonitor GetSubscriptionList: %v", c.LogPrefix, err)
			return fmt.Errorf("%s Controller APIMonitor GetSubscriptionList: %v", c.LogPrefix, err)
		}
	}

	structural := nodeInfoChanged && nodeInfoChangedStructurally(c.nodeInfo, newNodeInfo)
	if structural {
		c.teardownRelay()
	}

	if structural {
		oldTag := c.Tag
		if err := c.nodeManager.RemoveBlockingRules(oldTag); err != nil {
			log.Printf("%s Controller APIMonitor RemoveBlockingRules: %v", c.LogPrefix, err)
		}
		if err := c.nodeManager.RemoveTag(oldTag); err != nil {
			log.Printf("%s Controller APIMonitor RemoveInboundTag: %v", c.LogPrefix, err)
			return fmt.Errorf("Controller APIMonitor RemoveInboundTag: %w", err)
		}

		c.nodeInfo = newNodeInfo
		c.Tag = c.buildNodeTag()
		c.LogPrefix = c.logPrefix()
		c.syncCertTasks()
		
		if err := c.nodeManager.AddTag(newNodeInfo, c.blockRules, c.Tag, c.config, c.nodePusher()); err != nil {
			log.Printf("%s Controller APIMonitor AddInboundTag: %v", c.LogPrefix, err)
			return fmt.Errorf("Controller APIMonitor AddInboundTag: %w", err)
		}

		if err := c.subManager.AddNewSubscription(newSubscriptionInfo, newNodeInfo, c.Tag); err != nil {
			log.Printf("%s Controller APIMonitor AddNewSubscription: %v", c.LogPrefix, err)
		}

		if oldTag != c.Tag {
			if err := c.nodeManager.DeleteInboundLimiter(oldTag); err != nil {
				log.Printf("%s Controller APIMonitor DeleteInboundLimiter: %v", c.LogPrefix, err)
				return nil
			}
			if err := c.nodeManager.AddInboundLimiter(c.Tag, newNodeInfo.UpdateTime, newNodeInfo.SpeedLimit, newNodeInfo.IgnoreIPs, newSubscriptionInfo); err != nil {
				log.Printf("%s Controller APIMonitor AddInboundLimiter: %v", c.LogPrefix, err)
			}
		} else {
			if err := c.nodeManager.UpdateNodeInfo(c.Tag, newNodeInfo.SpeedLimit, newNodeInfo.IgnoreIPs); err != nil {
				log.Printf("%s Controller APIMonitor UpdateNodeInfo: %v", c.LogPrefix, err)
			}

			deleted, added, modified := subscription.Compare(c.subscriptionList, newSubscriptionInfo)
			if len(deleted) > 0 {
				deletedEmail := subscription.FormatEmails(deleted, oldTag)
				c.nodeManager.DeleteSubscriptionBuckets(oldTag, deletedEmail)
			}
			if len(added) > 0 {
				if err := c.nodeManager.UpdateInboundLimiter(oldTag, &added); err != nil {
					log.Printf("%s Error updating limiter for new subscriptions: %v", c.LogPrefix, err)
				}
			}
			if len(modified) > 0 {
				deletedEmail := subscription.FormatEmails(modified, oldTag)
				c.nodeManager.DeleteSubscriptionBuckets(oldTag, deletedEmail)
				if err := c.nodeManager.UpdateInboundLimiter(oldTag, &modified); err != nil {
					log.Printf("%s Error updating limiter for modified subscriptions: %v", c.LogPrefix, err)
				}
			}
		}

		newInterval := c.pollInterval()
		if c.currentPollInterval != newInterval {
			for _, tag := range []string{"node", "subscriptions"} {
				if t := c.taskManager.GetTask(tag); t != nil {
					if err := t.RestartWithInterval(newInterval); err != nil {
						log.Printf("%s Failed to restart %s task: %v", c.LogPrefix, tag, err)
					} else {
						log.Printf("%s %s task restarted with interval %v", c.LogPrefix, tag, newInterval)
					}
				}
			}
			c.currentPollInterval = newInterval
			select {
			case c.intervalChangeCh <- newInterval:
			default:
			}
		}

	} else {
		if nodeInfoChanged {
			c.nodeInfo = newNodeInfo
			c.syncCertTasks()
			if err := c.nodeManager.UpdateNodeInfo(c.Tag, newNodeInfo.SpeedLimit, newNodeInfo.IgnoreIPs); err != nil {
				log.Printf("%s Controller APIMonitor UpdateNodeInfo: %v", c.LogPrefix, err)
			}

			newInterval := c.pollInterval()
			if c.currentPollInterval != newInterval {
				for _, tag := range []string{"node", "subscriptions"} {
					if t := c.taskManager.GetTask(tag); t != nil {
						if err := t.RestartWithInterval(newInterval); err != nil {
							log.Printf("%s Failed to restart %s task: %v", c.LogPrefix, tag, err)
						} else {
							log.Printf("%s %s task restarted with interval %v", c.LogPrefix, tag, newInterval)
						}
					}
				}
				c.currentPollInterval = newInterval
				select {
				case c.intervalChangeCh <- newInterval:
				default:
				}
			}
		}

		if subscriptionChanged {
			deleted, added, modified := subscription.Compare(c.subscriptionList, newSubscriptionInfo)

			if len(deleted) > 0 {
				deletedEmail := subscription.FormatEmails(deleted, c.Tag)
				if err := c.subManager.Remove(deletedEmail, c.Tag); err != nil {
					log.Printf("%s Error removing subscriptions: %v", c.LogPrefix, err)
				} else {
					log.Printf("%s Removed %d subscription(s)", c.LogPrefix, len(deleted))
					c.nodeManager.DeleteSubscriptionBuckets(c.Tag, deletedEmail)
				}
			}

			if len(added) > 0 {
				if err := c.subManager.AddNewSubscription(&added, c.nodeInfo, c.Tag); err != nil {
					log.Printf("%s Error adding subscriptions: %v", c.LogPrefix, err)
				} else {
					log.Printf("%s Added %d subscription(s)", c.LogPrefix, len(added))
					if err := c.nodeManager.UpdateInboundLimiter(c.Tag, &added); err != nil {
						log.Printf("%s Error updating limiter for new subscriptions: %v", c.LogPrefix, err)
					}
				}
			}

			if len(modified) > 0 {
				deletedEmail := subscription.FormatEmails(modified, c.Tag)
				if err := c.subManager.Remove(deletedEmail, c.Tag); err != nil {
					log.Printf("%s Error removing modified subscriptions: %v", c.LogPrefix, err)
				} else {
					c.nodeManager.DeleteSubscriptionBuckets(c.Tag, deletedEmail)
				}
				if err := c.subManager.AddNewSubscription(&modified, c.nodeInfo, c.Tag); err != nil {
					log.Printf("%s Error re-adding modified subscriptions: %v", c.LogPrefix, err)
				}
				if err := c.nodeManager.UpdateInboundLimiter(c.Tag, &modified); err != nil {
					log.Printf("%s Error updating limiter for modified subscriptions: %v", c.LogPrefix, err)
				}
				log.Printf("%s Modified %d subscription(s)", c.LogPrefix, len(modified))
			}
		}
	}

	relayErr := c.syncRelay(newNodeInfo, newSubscriptionInfo, nodeInfoChanged || subscriptionChanged)
	c.subscriptionList = newSubscriptionInfo
	if relayErr != nil {
		log.Printf("%s Controller APIMonitor syncRelay: %v", c.LogPrefix, relayErr)
		return relayErr
	}
	return nil
}

func (c *Controller) serverMonitor() error {
	s := monitor.Collect()
	status := &api.ServerStatus{
		CPU:         s.CPU,
		MemUsed:     s.MemUsed,
		MemTotal:    s.MemTotal,
		SwapUsed:    s.SwapUsed,
		SwapTotal:   s.SwapTotal,
		DiskUsed:    s.DiskUsed,
		DiskTotal:   s.DiskTotal,
		Load1:       s.Load1,
		Load5:       s.Load5,
		Load15:      s.Load15,
		NetInSpeed:  s.NetInSpeed,
		NetOutSpeed: s.NetOutSpeed,
		Uptime:      s.Uptime,
	}
	if c.pusher != nil {
		if err := c.nodePusher()("server_status", status); err != nil {
			log.Printf("%s serverMonitor push failed: %v", c.LogPrefix, err)
		} else {
			log.Printf("%s Pushed server status via Reverb", c.LogPrefix)
		}
	} else {
		if err := c.client.ReportServerStatus(status); err != nil {
			log.Printf("%s serverMonitor: %v", c.LogPrefix, err)
		}
	}
	return nil
}

func (c *Controller) certMonitor() error {
	if c.nodeInfo.TlsSettings == nil {
		return nil
	}
	switch c.nodeInfo.TlsSettings.CertMode {
	case "dns":
		pn := c.config.CertConfig.Provider
		if c.nodeInfo.TlsSettings.DnsProvider != "" {
			pn = c.nodeInfo.TlsSettings.DnsProvider
		}
		if pn == "" {
			return fmt.Errorf("cert dns provider name is required")
		}
		lego, err := cert.NewForNode(c.config.CertConfig, pn)
		if err != nil {
			return err
		}
		if _, _, _, err := lego.RenewCert(c.nodeInfo.TlsSettings.CertMode, c.nodeInfo.TlsSettings.ServerName, c.nodeInfo.TlsSettings.CertEmail); err != nil {
			log.Printf("%s cert renew failed: %v", c.LogPrefix, err)
		}
	case "http", "tls":
		lego, err := cert.New(c.config.CertConfig)
		if err != nil {
			return fmt.Errorf("cert init: %w", err)
		}
		if _, _, _, err := lego.RenewCert(c.nodeInfo.TlsSettings.CertMode, c.nodeInfo.TlsSettings.ServerName, c.nodeInfo.TlsSettings.CertEmail); err != nil {
			log.Printf("%s cert renew failed: %v", c.LogPrefix, err)
		}
	}
	return nil
}

func (c *Controller) logPrefix() string {
	return fmt.Sprintf("[%s] %s(XMRay NodeID=%d)", c.clientInfo.APIHost, c.nodeInfo.NodeType, c.nodeInfo.NodeID)
}

func sanitizePortForTag(port string) string {
	parts := strings.Split(port, ",")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return strings.Join(parts, "_")
}

func (c *Controller) buildNodeTag() string {
	return fmt.Sprintf("%s_%s_%d", c.nodeInfo.NodeType, sanitizePortForTag(c.nodeInfo.ListeningPort), c.nodeInfo.NodeID)
}

func (c *Controller) nodePusher() func(string, any) error {
	if c.pusher == nil {
		return nil
	}
	nodeID := c.clientInfo.NodeID
	push := c.pusher
	return func(event string, data any) error {
		return push(event, map[string]any{
			"node_id": nodeID,
			"server_id": c.config.ApiConfig.ServerID,
			"data":    data,
		})
	}
}

func (c *Controller) buildRNodeTag() string {
	return fmt.Sprintf("Relay_%s_%d_%d_v%d", c.relaynodeInfo.NodeType, c.relaynodeInfo.ListeningPort, c.relaynodeInfo.NodeID, c.relayGen)
}

func (c *Controller) selfSignedCertMonitor() error {
    info := c.nodeInfo
    if info == nil || info.TlsSettings == nil || info.TlsSettings.CertMode != "self-signed" {
        return nil
    }
    if _, _, err := node.SelfSignedCertFile(info.TlsSettings, c.nodePusher(), c.client); err != nil {
        log.Printf("%s self-signed cert renewal failed: %v", c.LogPrefix, err)
    }
    return nil
}

func (c *Controller) teardownRelay() {
	if !c.Relay {
		return
	}
	if err := c.nodeManager.RemoveRelayRules(c.RelayTag, c.relaySubs); err != nil {
		log.Printf("%s RemoveRelayRules: %v", c.LogPrefix, err)
	}
	if err := c.nodeManager.RemoveRelayTag(c.RelayTag, c.relaySubs); err != nil {
		log.Printf("%s RemoveRelayTag: %v", c.LogPrefix, err)
	}
	c.Relay, c.relaynodeInfo, c.relaySubs = false, nil, nil
}

func (c *Controller) syncRelay(info *api.NodeInfo, subs *[]api.SubscriptionInfo, rebuild bool) error {
	if info.RelayType != 1 || info.RelayNodeID <= 0 {
		c.teardownRelay()
		return nil
	}
	if c.Relay && !rebuild {
		return nil
	}

	fresh, err := c.client.GetTransitNode()
	if err != nil {
		return fmt.Errorf("GetTransitNode: %w", err)
	}

	oldOn, oldTag, oldSubs, oldInfo := c.Relay, c.RelayTag, c.relaySubs, c.relaynodeInfo

	c.relayGen++
	c.relaynodeInfo = fresh
	newTag := c.buildRNodeTag()

	if err := c.nodeManager.AddRelayTag(fresh, newTag, c.Tag, subs); err != nil {
		_ = c.nodeManager.RemoveRelayRules(newTag, subs)
		_ = c.nodeManager.RemoveRelayTag(newTag, subs)
		c.relaynodeInfo = oldInfo 
		return fmt.Errorf("AddRelayTag: %w", err)
	}
	c.RelayTag, c.relaySubs, c.Relay = newTag, subs, true

	if oldOn {
		if err := c.nodeManager.RemoveRelayRules(oldTag, oldSubs); err != nil {
			log.Printf("%s RemoveRelayRules (old): %v", c.LogPrefix, err)
		}
		if err := c.nodeManager.RemoveRelayTag(oldTag, oldSubs); err != nil {
			log.Printf("%s RemoveRelayTag (old): %v", c.LogPrefix, err)
		}
	}
	return nil
}