package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// FuzzParseURL: any share link ParseURL accepts must survive the store round
// trip — EncodeProfileDoc → DecodeProfile → EncodeProfileDoc gives the same
// bytes, so a parsed node reads back exactly as it was saved.
func FuzzParseURL(f *testing.F) {
	vmess := `{"v":"2","ps":"Tokyo","add":"203.0.113.4","port":"443","id":"27848739-7e62-4138-9fd3-098a63964b6b","aid":"0","net":"ws","path":"/ws","host":"cdn.example.com","tls":"tls","sni":"cdn.example.com"}`
	for _, seed := range []string{
		"vless://88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.1:443?security=reality&sni=example.com&fp=chrome&pbk=PBK&sid=01ab&type=xhttp&mode=auto#node-a",
		"vless://88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.2:443?security=tls&type=grpc&serviceName=svc&flow=xtls-rprx-vision#b",
		"vmess://" + base64.StdEncoding.EncodeToString([]byte(vmess)),
		"trojan://pw@203.0.113.3:8443?security=tls&sni=cdn.example.com&type=ws&path=%2Fws&host=cdn.example.com#WS",
		"ss://YWVzLTI1Ni1nY206cGFzcw==@203.0.113.5:443#Tokyo%20Node",
		"ss://YWVzLTI1Ni1nY206cGFzcw==@203.0.113.5:443?plugin=obfs-local%3Bobfs%3Dhttp%3Bobfs-host%3Dexample.com#plugin",
		"hysteria2://pass@203.0.113.6:443?sni=example.com&obfs=salamander&obfs-password=xyz&insecure=1#hy2",
		"hysteria://203.0.113.7:443?auth=secret&peer=example.com&upmbps=50&downmbps=100&obfs=xplus&alpn=h3#hy",
		"tuic://88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a:s3cr3t@example.com:443?sni=example.com&congestion_control=bbr&alpn=h3#tuic",
		"anytls://p%40ss@203.0.113.8:8443?sni=example.com#any",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, link string) {
		p, err := ParseURL(link)
		if err != nil {
			return
		}
		first, err := EncodeProfileDoc(p)
		if err != nil {
			t.Fatalf("encode %q: %v", link, err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(first, &doc); err != nil || len(doc) != 1 {
			t.Fatalf("encoded doc %s is not a single-key object: %v", first, err)
		}
		for kind, body := range doc {
			back, err := DecodeProfile(Protocol(kind), body)
			if err != nil {
				t.Fatalf("decode %s: %v", first, err)
			}
			second, err := EncodeProfileDoc(back)
			if err != nil {
				t.Fatalf("re-encode %s: %v", first, err)
			}
			if !bytes.Equal(first, second) {
				t.Fatalf("round trip changed the node:\n first: %s\nsecond: %s", first, second)
			}
		}
	})
}
