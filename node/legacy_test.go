package node

import (
	"encoding/json"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
)

// Every old form must end up as something Xray builds.
func TestModernizeOutboundBuilds(t *testing.T) {
	id := "11111111-1111-1111-1111-111111111111"
	for _, old := range []string{
		`{"protocol":"socks","settings":{"servers":[{"address":"127.0.0.1","port":1080,"users":[{"user":"u","pass":"p"}]}]}}`,
		`{"protocol":"http","settings":{"servers":[{"address":"127.0.0.1","port":8080}]}}`,
		`{"protocol":"trojan","settings":{"servers":[{"address":"127.0.0.1","port":443,"password":"p"}]}}`,
		`{"protocol":"shadowsocks","settings":{"servers":[{"address":"127.0.0.1","port":8388,"method":"aes-256-gcm","password":"p"}]}}`,
		`{"protocol":"vmess","settings":{"vnext":[{"address":"127.0.0.1","port":443,"users":[{"id":"` + id + `","security":"auto"}]}]}}`,
		`{"protocol":"vless","settings":{"vnext":[{"address":"127.0.0.1","port":443,"users":[{"id":"` + id + `","encryption":"none"}]}]},"streamSettings":{"network":"raw","security":"tls"}}`,
		`{"protocol":"freedom","proxySettings":{"tag":"other"}}`,
	} {
		var m map[string]any
		if err := json.Unmarshal([]byte(old), &m); err != nil {
			t.Fatal(err)
		}
		ModernizeOutbound(m)
		raw, _ := json.Marshal(m)
		detour := &conf.OutboundDetourConfig{}
		if err := json.Unmarshal(raw, detour); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if _, err := detour.Build(); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
