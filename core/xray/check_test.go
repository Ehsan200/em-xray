package xray

import "testing"

func TestExitProxies(t *testing.T) {
	ob := `{"protocol":"socks","settings":{"servers":[{"address":"192.0.2.1","port":1}]}}`
	cfg, err := Generate([]XrayEntry{
		{Name: "nl", Enabled: true, Outbound: ob},
		{Name: "off", Outbound: ob},
	}, []Inbound{
		{Name: "covered", Protocol: "socks", Port: 1080, Target: "xray:nl", Enabled: true},
		{Name: "own-ip", Protocol: "socks", Port: 1081, Target: "direct", Enabled: true},
		{Name: "lan", Protocol: "socks", Port: 1082, Listen: "0.0.0.0", SocksUser: "u", Password: "p", Target: "iface:eth1", Enabled: true},
	}, nil, GenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ExitProxies(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("proxies = %+v, want the nl entry and the eth1 interface", got)
	}
	if got[0].Name != "nl" || got[0].User != "check-nl" || got[0].Pass == "" {
		t.Errorf("entry proxy = %+v", got[0])
	}
	if got[1].Addr != "127.0.0.1:1082" || got[1].User != "u" || got[1].Pass != "p" {
		t.Errorf("interface proxy = %+v", got[1])
	}
}
