package node

// ModernizeOutbound rewrites an outbound written the old way into the form Xray now takes, so
// custom outbounds already saved on the panel or in a file keep working:
//   - "settings.servers" / "settings.vnext" (a list with one server) becomes flat "settings";
//   - "proxySettings.tag" becomes "streamSettings.sockopt.dialerProxy".
// Anything else, a list of several servers included, is left for Xray to judge.
func ModernizeOutbound(outbound map[string]any) {
	flattenServer(outbound)

	proxy, ok := outbound["proxySettings"].(map[string]any)
	if !ok {
		return
	}
	tag, ok := proxy["tag"].(string)
	if !ok || tag == "" {
		return
	}
	stream := child(outbound, "streamSettings")
	sockopt := child(stream, "sockopt")
	if _, set := sockopt["dialerProxy"]; !set {
		sockopt["dialerProxy"] = tag
	}
	delete(outbound, "proxySettings")
}

func flattenServer(outbound map[string]any) {
	protocol, _ := outbound["protocol"].(string)
	key := map[string]string{"socks": "servers", "http": "servers", "trojan": "servers", "shadowsocks": "servers", "vmess": "vnext", "vless": "vnext"}[protocol]
	settings, ok := outbound["settings"].(map[string]any)
	if key == "" || !ok {
		return
	}
	list, ok := settings[key].([]any)
	if !ok || len(list) != 1 {
		return
	}
	server, ok := list[0].(map[string]any)
	if !ok {
		return
	}
	flat := map[string]any{}
	for k, v := range settings {
		if k != key {
			flat[k] = v
		}
	}
	for k, v := range server {
		if k != "users" {
			flat[k] = v
		}
	}
	// the one user's fields sit beside the address
	if users, ok := server["users"].([]any); ok && len(users) > 0 {
		if user, ok := users[0].(map[string]any); ok {
			for k, v := range user {
				flat[k] = v
			}
		}
	}
	outbound["settings"] = flat
}

// child is the object under key, made when there is none.
func child(parent map[string]any, key string) map[string]any {
	m, ok := parent[key].(map[string]any)
	if !ok {
		m = map[string]any{}
		parent[key] = m
	}
	return m
}
