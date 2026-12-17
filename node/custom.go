package node

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/xmplusdev/xmray/api"
	"github.com/xtls/xray-core/app/router"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf"
)

// customSet is what a node has added from the panel.
type customSet struct {
	outbounds map[string]string // tag in the core -> the JSON it was built from
	ruleTags  []string
}

type customOutbound struct {
	tag    string
	source string
	config *core.OutboundHandlerConfig
}

type customRule struct {
	tag    string
	config *router.Config
}

// Several nodes share one core, so each node's copy of an outbound carries the node's tag.
func customOutboundTag(nodeTag, tag string) string { return nodeTag + "_out_" + tag }

// buildCustomRouting turns the panel's outbounds and rules into the core's, for one node. Rules only match the
// node's own inbound. "direct" is the node's own outbound and "block" its blackhole. Anything the core will not
// take is left out and reported, so that one mistake does not stop the rest.
func buildCustomRouting(nodeTag string, custom api.CustomRouting, gen int) (outbounds []customOutbound, rules []customRule, problems []error) {
	tags := map[string]string{"direct": nodeTag, "block": nodeTag + "_blackhole"}
	parsed := make([]map[string]any, 0, len(custom.Outbounds))
	for _, raw := range custom.Outbounds {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			problems = append(problems, fmt.Errorf("outbound: %w", err))
			continue
		}
		tag, _ := m["tag"].(string)
		if tag == "" || tags[tag] != "" {
			problems = append(problems, fmt.Errorf("outbound with a missing, repeated or reserved tag %q", tag))
			continue
		}
		tags[tag] = customOutboundTag(nodeTag, tag)
		parsed = append(parsed, m)
	}

	// an outbound may dial through another of them
	rename := func(holder any, key string) {
		if m, ok := holder.(map[string]any); ok {
			if to, ok := m[key].(string); ok && tags[to] != "" {
				m[key] = tags[to]
			}
		}
	}
	built := map[string]bool{nodeTag: true, nodeTag + "_blackhole": true}
	for _, m := range parsed {
		name := m["tag"].(string)
		ModernizeOutbound(m)
		if stream, ok := m["streamSettings"].(map[string]any); ok {
			rename(stream["sockopt"], "dialerProxy")
		}
		m["tag"] = tags[name]
		raw, err := json.Marshal(m)
		if err == nil {
			detour := &conf.OutboundDetourConfig{}
			if err = json.Unmarshal(raw, detour); err == nil {
				var config *core.OutboundHandlerConfig
				if config, err = detour.Build(); err == nil {
					outbounds = append(outbounds, customOutbound{tags[name], string(raw), config})
					built[tags[name]] = true
					continue
				}
			}
		}
		problems = append(problems, fmt.Errorf("outbound %q: %w", name, err))
	}

	for i, raw := range custom.Rules {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			problems = append(problems, fmt.Errorf("route rule %d: %w", i+1, err))
			continue
		}
		target, _ := m["outboundTag"].(string)
		if !built[tags[target]] {
			problems = append(problems, fmt.Errorf("route rule %d: no outbound %q on this node", i+1, target))
			continue
		}
		ruleTag := fmt.Sprintf("%s_custom_%d_%d", nodeTag, gen, i)
		m["type"], m["ruleTag"], m["outboundTag"], m["inboundTag"] = "field", ruleTag, tags[target], []string{nodeTag}
		// the core reads ports as one "53,443-500" string
		if ports, ok := m["port"].([]any); ok {
			parts := make([]string, 0, len(ports))
			for _, p := range ports {
				parts = append(parts, fmt.Sprint(p))
			}
			m["port"] = strings.Join(parts, ",")
		}
		encoded, err := json.Marshal(m)
		if err == nil {
			var config *router.Config
			if config, err = (&conf.RouterConfig{RuleList: []json.RawMessage{encoded}}).Build(); err == nil {
				rules = append(rules, customRule{ruleTag, config})
				continue
			}
		}
		problems = append(problems, fmt.Errorf("route rule %d: %w", i+1, err))
	}
	return outbounds, rules, problems
}

// ApplyCustomRouting makes the node's custom outbounds and routes match the panel's. The rules are appended again
// every time, so that they stay behind the blocking rules; an outbound is only replaced when it changed.
func (m *Manager) ApplyCustomRouting(tag string, custom api.CustomRouting) error {
	m.customMu.Lock()
	defer m.customMu.Unlock()

	m.customGen++
	outbounds, rules, problems := buildCustomRouting(tag, custom, m.customGen)

	old := m.custom[tag]
	if old == nil {
		old = &customSet{outbounds: map[string]string{}}
	}
	next := &customSet{outbounds: map[string]string{}}
	m.custom[tag] = next

	wanted := map[string]string{}
	for _, o := range outbounds {
		wanted[o.tag] = o.source
	}
	// the old rules go first, so that none is left pointing at an outbound being replaced
	if err := m.removeRulesByTag(old.ruleTags); err != nil {
		problems = append(problems, fmt.Errorf("remove route rules: %w", err))
	}
	for t, source := range old.outbounds {
		if wanted[t] == source {
			next.outbounds[t] = source
			continue
		}
		if err := m.removeOutbound(t); err != nil {
			problems = append(problems, fmt.Errorf("remove outbound %s: %w", t, err))
		}
	}
	for _, o := range outbounds {
		if _, have := next.outbounds[o.tag]; have {
			continue
		}
		if err := m.addOutbound(o.config); err != nil {
			problems = append(problems, fmt.Errorf("add outbound %s: %w", o.tag, err))
			continue
		}
		next.outbounds[o.tag] = o.source
	}
	for _, r := range rules {
		if err := m.addRouterRule(r.config, true); err != nil {
			problems = append(problems, fmt.Errorf("add route rule: %w", err))
			continue
		}
		next.ruleTags = append(next.ruleTags, r.tag)
	}

	for _, p := range problems {
		log.Printf("%s custom routing: %v", tag, p)
	}
	if len(next.outbounds) > 0 || len(next.ruleTags) > 0 {
		log.Printf("%s custom routing: %d outbounds, %d rules", tag, len(next.outbounds), len(next.ruleTags))
	}
	return nil
}

// RemoveCustomRouting takes away everything ApplyCustomRouting added for a node.
func (m *Manager) RemoveCustomRouting(tag string) error {
	m.customMu.Lock()
	defer m.customMu.Unlock()
	set := m.custom[tag]
	if set == nil {
		return nil
	}
	delete(m.custom, tag)
	first := m.removeRulesByTag(set.ruleTags)
	for t := range set.outbounds {
		if err := m.obm.RemoveHandler(context.Background(), t); err != nil && first == nil {
			first = err
		}
	}
	return first
}
