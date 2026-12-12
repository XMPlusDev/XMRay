package node

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/xmplusdev/xmray/api"
)

func TestBuildCustomRouting(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	custom := api.CustomRouting{
		Outbounds: []json.RawMessage{
			raw(`{"tag":"warp","protocol":"socks","settings":{"servers":[{"address":"127.0.0.1","port":40000}]}}`),
			raw(`{"tag":"chain","protocol":"freedom","streamSettings":{"sockopt":{"dialerProxy":"warp"}}}`),
			raw(`{"tag":"broken","protocol":"nonsense"}`),
			raw(`{"tag":"direct","protocol":"freedom"}`),
		},
		Rules: []json.RawMessage{
			raw(`{"type":"field","domain":["domain:example.com"],"outboundTag":"warp","inboundTag":["someone_else"]}`),
			raw(`{"type":"field","port":["53","443-500"],"outboundTag":"direct"}`),
			raw(`{"type":"field","domain":["domain:x.com"],"outboundTag":"broken"}`),
		},
	}
	outbounds, rules, problems := buildCustomRouting("node1", custom, 1)
	if len(outbounds) != 2 || outbounds[0].tag != "node1_out_warp" || !strings.Contains(outbounds[1].source, `"node1_out_warp"`) {
		t.Fatal(outbounds, problems)
	}
	if len(rules) != 2 || len(problems) != 3 {
		t.Fatal(len(rules), problems)
	}
	first := rules[0].config.Rule[0]
	if first.GetTag() != "node1_out_warp" || len(first.InboundTag) != 1 || first.InboundTag[0] != "node1" {
		t.Fatal(first)
	}
	if rules[1].config.Rule[0].GetTag() != "node1" {
		t.Fatal("direct is the node's own outbound")
	}
}
