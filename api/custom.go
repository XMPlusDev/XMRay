package api

import (
	"encoding/json"

	"github.com/bitly/go-simplejson"
)

// CustomRouting is what the panel adds to a node whose server has custom outbounds chosen: the outbounds, and the
// server's routing rules that lead to them (or out directly). Both are empty when none are chosen.
type CustomRouting struct {
	Outbounds []json.RawMessage // native outbound objects, each with its "tag"
	Rules     []json.RawMessage // native routing rules, each with its target tag
}

// parseCustomRouting reads "outbounds" and "routeRule" from a rules response. A panel without them gives nothing.
func parseCustomRouting(response *simplejson.Json) CustomRouting {
	values := func(key string) []json.RawMessage {
		list, ok := response.CheckGet(key)
		if !ok {
			return nil
		}
		arr, err := list.Array()
		if err != nil {
			return nil
		}
		var out []json.RawMessage
		for i := range arr {
			v, ok := list.GetIndex(i).CheckGet("value")
			if !ok {
				continue
			}
			if raw, err := v.MarshalJSON(); err == nil {
				out = append(out, raw)
			}
		}
		return out
	}
	return CustomRouting{Outbounds: values("outbounds"), Rules: values("routeRule")}
}

// CustomRouting is what came with the last rules answer.
func (c *Client) CustomRouting() CustomRouting {
	c.customMu.Lock()
	defer c.customMu.Unlock()
	return c.custom
}

func (c *Client) setCustomRouting(custom CustomRouting) {
	c.customMu.Lock()
	defer c.customMu.Unlock()
	c.custom = custom
}
